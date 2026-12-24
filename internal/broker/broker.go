// Package broker runs the host-side daemon. It controls box egress,
// injects credentials, and serves CLI requests over a Unix socket.
package broker

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/net/netutil"

	"prison/internal/broker/brokerlog"
	"prison/internal/broker/ca"
	"prison/internal/broker/limits"
	"prison/internal/broker/relay"
	"prison/internal/broker/signing"
	"prison/internal/state"
	"prison/internal/vault"
)

const (
	pollInterval                = 2 * time.Second
	tunnelIdleTimeout           = 300 * time.Second
	connectDialTimeout          = 15 * time.Second
	inmateResponseHeaderTimeout = 900 * time.Second
	routeResponseHeaderTimeout  = 300 * time.Second
	readHeaderTimeout           = 30 * time.Second
	controlReadHeaderTimeout    = 10 * time.Second
	shutdownGrace               = 5 * time.Second
	bindRetryInterval           = time.Second
	bindAttempts                = 30
)

type Options struct {
	Root                *state.Root
	Version             string
	BrokerPort          int
	SSHAuthSocket       string
	AllowLoopbackEgress bool
	Now                 func() time.Time
	UpstreamTLSConfig   *tls.Config
	DialForward         func(ctx context.Context, socketPath string, guestPort int) (net.Conn, error)
	Logger              *log.Logger
}

type Broker struct {
	options    Options
	root       *state.Root
	logger     *log.Logger
	quietLog   *log.Logger
	now        func() time.Time
	runContext context.Context

	requestLog *brokerlog.Writer

	projects       atomic.Pointer[projectTable]
	floor          atomic.Pointer[floorState]
	reloadMutex    sync.Mutex
	lastLoadErrors map[string]string

	hostsNotifyMutex sync.Mutex
	hostsChanged     chan struct{}
	tempEgress       *tempEgressTable

	vaultMutex      sync.Mutex
	vault           *vault.Vault
	authorities     *ca.Authorities
	vaultGeneration uint64

	listeners     listenerManager
	probeListener func(address string, port int) error
	forwards      forwardTable

	limiter     *limits.RateLimiter
	agent       *signing.Agent
	oauth       *oauthCache
	udpSessions *udpSessionTracker

	inmateTransport *relay.Transport
	routeTransport  *relay.Transport

	shutdownOnce      sync.Once
	shutdownRequested chan struct{}
}

func Run(ctx context.Context, options Options) error {
	if options.Root == nil {
		return errors.New("no state root")
	}
	ctx, stopSignals := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer stopSignals()
	broker := newBroker(ctx, options)

	if err := broker.root.SaveBrokerPID(os.Getpid()); err != nil {
		return err
	}
	defer broker.removePIDFile()

	requestLog, err := brokerlog.OpenWriter(broker.root.BrokerLog(), 0, 0)
	if err != nil {
		return err
	}
	broker.requestLog = requestLog
	defer requestLog.Close()

	socketListener, err := broker.listenControlSocket()
	if err != nil {
		return err
	}
	proxySocketListener, err := broker.listenProxySocket()
	if err != nil {
		socketListener.Close()
		os.Remove(broker.root.BrokerSocket())
		return err
	}
	var removeSocket sync.Once
	unlinkSocket := func() {
		removeSocket.Do(func() {
			os.Remove(broker.root.BrokerSocket())
			os.Remove(broker.root.BrokerProxySocket())
		})
	}
	defer unlinkSocket()

	broker.reloadFloor()
	if err := broker.reloadAll(); err != nil {
		broker.logger.Print(err)
	}
	broker.restoreListeners()

	controlServer := &http.Server{
		Handler:           broker.controlHandler(),
		ReadHeaderTimeout: controlReadHeaderTimeout,
		ErrorLog:          broker.quietLog,
	}
	proxyServer := &http.Server{
		Handler:           http.HandlerFunc(broker.serveTCP),
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       tunnelIdleTimeout,
		ErrorLog:          broker.quietLog,
		BaseContext: func(net.Listener) context.Context {
			return broker.runContext
		},
	}
	serveFailure := make(chan error, 2)
	go func() {
		err := controlServer.Serve(socketListener)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveFailure <- err
		}
	}()
	go func() {
		err := proxyServer.Serve(netutil.LimitListener(proxySocketListener, maxBoxConnections))
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveFailure <- err
		}
	}()
	go broker.poll(ctx)

	var failure error
	select {
	case <-ctx.Done():
	case <-broker.shutdownRequested:
	case err := <-serveFailure:
		failure = fmt.Errorf("the broker socket stopped serving: %w", err)
	}

	// Remove the socket first so that a replacement broker can bind
	// without a race.
	unlinkSocket()
	graceContext, cancelGrace := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancelGrace()
	if err := controlServer.Shutdown(graceContext); err != nil {
		controlServer.Close()
	}
	_ = proxyServer.Close()
	broker.closeListeners()
	broker.forwards.closeAll()
	broker.tempEgress.closeAll()
	broker.lockVault()
	broker.inmateTransport.CloseIdleConnections()
	broker.routeTransport.CloseIdleConnections()
	return failure
}

func newBroker(ctx context.Context, options Options) *Broker {
	logger := options.Logger
	if logger == nil {
		logger = log.New(os.Stderr, "prison-broker: ", log.LstdFlags)
	}
	now := options.Now
	if now == nil {
		now = time.Now
	}
	broker := &Broker{
		options:           options,
		root:              options.Root,
		logger:            logger,
		quietLog:          log.New(io.Discard, "", 0),
		now:               now,
		runContext:        ctx,
		lastLoadErrors:    map[string]string{},
		limiter:           limits.NewRateLimiter(now),
		agent:             signing.NewAgent(options.SSHAuthSocket),
		udpSessions:       newUDPSessionTracker(),
		probeListener:     defaultProbeListener,
		hostsChanged:      make(chan struct{}),
		shutdownRequested: make(chan struct{}),
	}
	broker.oauth = newOAuthCache(options.UpstreamTLSConfig, broker.dialContext, now)
	broker.inmateTransport = relay.NewTransportWithDialer(
		inmateResponseHeaderTimeout, options.UpstreamTLSConfig, broker.dialContext)
	broker.routeTransport = relay.NewTransportWithDialer(
		routeResponseHeaderTimeout, options.UpstreamTLSConfig, broker.dialContext)
	broker.tempEgress = newTempEgressTable(now, broker.notifyHostsChanged)
	broker.listeners.byAddress = map[string]*tcpListener{}
	broker.forwards.logger = broker.logger
	broker.forwards.dialForward = options.DialForward
	broker.projects.Store(&projectTable{byID: map[string]*projectSnapshot{}})
	broker.floor.Store(&floorState{})
	return broker
}

func (broker *Broker) listenControlSocket() (net.Listener, error) {
	socketPath := broker.root.BrokerSocket()
	if _, err := os.Lstat(socketPath); err == nil {
		if probe, err := net.DialTimeout("unix", socketPath, time.Second); err == nil {
			probe.Close()
			return nil, fmt.Errorf("another broker is listening on %s. "+
				"Run `prison broker stop`", socketPath)
		}
		if err := os.Remove(socketPath); err != nil {
			return nil, fmt.Errorf("cannot remove the stale socket %s: %w",
				socketPath, err)
		}
	}
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, fmt.Errorf("cannot listen on %s: %w", socketPath, err)
	}
	if err := os.Chmod(socketPath, 0o600); err != nil {
		listener.Close()
		return nil, fmt.Errorf("cannot set the mode of %s: %w", socketPath, err)
	}
	return listener, nil
}

func (broker *Broker) listenProxySocket() (net.Listener, error) {
	socketPath := broker.root.BrokerProxySocket()
	if err := os.Remove(socketPath); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("cannot remove the stale socket %s: %w",
			socketPath, err)
	}
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		return nil, fmt.Errorf("cannot listen on %s: %w", socketPath, err)
	}
	if err := os.Chmod(socketPath, 0o600); err != nil {
		listener.Close()
		return nil, fmt.Errorf("cannot set the mode of %s: %w", socketPath, err)
	}
	return listener, nil
}

func (broker *Broker) removePIDFile() {
	if pid, ok := broker.root.BrokerPID(); ok && pid == os.Getpid() {
		os.Remove(broker.root.BrokerPIDFile())
	}
}

func (broker *Broker) requestShutdown() {
	broker.shutdownOnce.Do(func() { close(broker.shutdownRequested) })
}

func (broker *Broker) poll(ctx context.Context) {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			broker.pollOnce()
		}
	}
}

func (broker *Broker) record(entry brokerlog.Entry) {
	if entry.Time.IsZero() {
		entry.Time = broker.now()
	}
	if err := broker.requestLog.Write(entry); err != nil {
		broker.logger.Print(err)
	}
}

func (broker *Broker) elapsedMilliseconds(started time.Time) int64 {
	return broker.now().Sub(started).Milliseconds()
}
