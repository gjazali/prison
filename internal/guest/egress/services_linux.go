//go:build linux

package egress

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"strconv"
	"sync"
	"time"

	"prison/internal/broker/protocol"
	"prison/internal/guest/boxapi"
	"prison/internal/guest/procrun"
)

const (
	tunnelIdleTimeout    = 300 * time.Second
	certificateDirectory = "/usr/local/share/ca-certificates"
)

type SetupOptions struct {
	Token           string
	BrokerPort      int
	GatewayPorts    []int
	BrokerVsockPort int
	DialVsock       func(ctx context.Context, port int, timeout time.Duration) (net.Conn, error)
	Runner          *procrun.Runner
	Logger          *log.Logger
}

type Controller struct {
	firewall *firewallManager
	dialer   *brokerDialer
	runner   *procrun.Runner
	logger   *log.Logger
}

type RunningServices struct {
	Fatal          <-chan error
	BrokerAnswered <-chan struct{}
	Close          func()
}

func Setup(options SetupOptions) (*Controller, error) {
	var firewall *firewallManager
	var dialer *brokerDialer
	var summary string

	if options.BrokerVsockPort > 0 {
		if options.DialVsock == nil {
			return nil, errors.New("vsock dialer is required")
		}
		firewall = newFirewallManager(options.Runner, options.Logger, true,
			netip.Addr{}, 0, nil)
		vsockPort := options.BrokerVsockPort
		dialVsock := options.DialVsock
		dialer = &brokerDialer{
			brokerAddress: fmt.Sprintf("vsock:%d", vsockPort),
			token:         options.Token,
			timeout:       brokerDialTimeout,
			dial: func(ctx context.Context) (net.Conn, error) {
				return dialVsock(ctx, vsockPort, brokerDialTimeout)
			},
		}
		summary = fmt.Sprintf("egress restricted to vsock port %d", vsockPort)
	} else {
		gateway, err := defaultGateway(options.Runner)
		if err != nil {
			return nil, fmt.Errorf("cannot find the default route: %w", err)
		}
		firewall = newFirewallManager(options.Runner, options.Logger, false,
			gateway, options.BrokerPort, options.GatewayPorts)
		dialer = &brokerDialer{
			brokerAddress: net.JoinHostPort(gateway.String(),
				strconv.Itoa(options.BrokerPort)),
			token:         options.Token,
			timeout:       brokerDialTimeout,
			socketControl: bypassMarkControl,
		}
		summary = fmt.Sprintf("egress restricted to %s port %d", gateway,
			options.BrokerPort)
	}

	if err := firewall.installInitial(); err != nil {
		return nil, fmt.Errorf("cannot install the firewall: %w", err)
	}
	if err := proveEgressClosed(); err != nil {
		return nil, err
	}
	options.Logger.Print(summary)
	return &Controller{
		firewall: firewall,
		dialer:   dialer,
		runner:   options.Runner,
		logger:   options.Logger,
	}, nil
}

func (c *Controller) Start(ctx context.Context) (RunningServices, error) {
	sentinels := newSentinelAllocator()
	allowList := newAllowListHolder()

	var closers []io.Closer
	closeAll := func() {
		for _, closer := range closers {
			_ = closer.Close()
		}
	}
	started := false
	defer func() {
		if !started {
			closeAll()
		}
	}()

	resolverConn, err := net.ListenPacket("udp4",
		net.JoinHostPort(resolverAddress, strconv.Itoa(resolverPort)))
	if err != nil {
		return RunningServices{}, fmt.Errorf("resolver: %w", err)
	}
	closers = append(closers, resolverConn)

	tunnelListenerV4, err := net.Listen("tcp4",
		net.JoinHostPort("127.0.0.1", strconv.Itoa(tunnelPort)))
	if err != nil {
		return RunningServices{}, fmt.Errorf("tunnel: %w", err)
	}
	closers = append(closers, tunnelListenerV4)

	tunnelListenerV6, err := net.Listen("tcp6",
		net.JoinHostPort("::1", strconv.Itoa(tunnelPort)))
	if err == nil {
		closers = append(closers, tunnelListenerV6)
	} else {
		c.logger.Printf("tunnel (ipv6): %v", err)
	}

	var udpListenerV4, udpListenerV6 *net.UDPConn
	tproxyV4, tproxyV6 := c.firewall.tproxyEnabled()
	if tproxyV4 {
		udpListenerV4, err = listenTProxyUDP("udp4",
			net.JoinHostPort("127.0.0.1", strconv.Itoa(udpTunnelPort)))
		if err != nil {
			return RunningServices{}, fmt.Errorf("udp-tunnel: %w", err)
		}
		closers = append(closers, udpListenerV4)
	}
	if tproxyV6 {
		udpListenerV6, err = listenTProxyUDP("udp6",
			net.JoinHostPort("::1", strconv.Itoa(udpTunnelPort)))
		if err == nil {
			closers = append(closers, udpListenerV6)
		} else {
			c.logger.Printf("udp-tunnel (ipv6): %v", err)
			if disableErr := c.firewall.disableTProxyV6(); disableErr != nil {
				c.logger.Printf("firewall: cannot disable IPv6 TPROXY: %v",
					disableErr)
			}
		}
	}

	if err := os.WriteFile(resolvConfPath, []byte(resolvConfContent()),
		0o644); err != nil {
		return RunningServices{}, fmt.Errorf("resolv.conf: %w", err)
	}

	fatal := make(chan error, 5)
	nameServer := &resolver{
		sentinels: sentinels,
		allowList: allowList,
		logger:    c.logger,
	}
	go func() { fatal <- nameServer.serve(resolverConn) }()

	tunnelServer := &tunnel{
		sentinels:     sentinels,
		allowList:     allowList,
		dialer:        c.dialer,
		idleTimeout:   tunnelIdleTimeout,
		destinationOf: originalDestination,
		logger:        c.logger,
	}
	go func() { fatal <- tunnelServer.serve(tunnelListenerV4) }()
	if tunnelListenerV6 != nil {
		go func() { fatal <- tunnelServer.serve(tunnelListenerV6) }()
	}

	if udpListenerV4 != nil || udpListenerV6 != nil {
		udpServer := &udpTunnel{
			sentinels:   sentinels,
			allowList:   allowList,
			dialer:      c.dialer,
			idleTimeout: udpTunnelIdleTimeout,
			openReply:   openTransparentReply,
			logger:      c.logger,
		}
		if udpListenerV4 != nil {
			go func() { fatal <- udpServer.serveUDP(udpListenerV4) }()
		}
		if udpListenerV6 != nil {
			go func() { fatal <- udpServer.serveUDP(udpListenerV6) }()
		}
	}

	refresher := &brokerRefresher{
		client: boxapi.NewWithHTTPClient("http://"+protocol.BrokerHost,
			c.dialer.httpClient(0)),
		allowList:         allowList,
		onAllowListChange: c.firewall.syncAllowList,
		certificates: &certificateInstaller{
			directory: certificateDirectory,
			runner:    c.runner,
			logger:    c.logger,
		},
		logger: c.logger,
	}
	brokerAnswered := make(chan struct{})
	go refresher.run(ctx, brokerAnswered)

	started = true
	var closeOnce sync.Once
	return RunningServices{
		Fatal:          fatal,
		BrokerAnswered: brokerAnswered,
		Close: func() {
			closeOnce.Do(closeAll)
		},
	}, nil
}
