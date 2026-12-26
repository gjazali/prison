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
	"syscall"
	"time"

	"golang.org/x/net/netutil"

	"prison/internal/broker/brokerlog"
	"prison/internal/broker/limits"
	"prison/internal/broker/relay"
	"prison/internal/broker/signing"
	"prison/internal/state"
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

	projects *projectStore
	vaults   *vaultStore

	listeners     listenerManager
	probeListener func(address string, port int) error
	forwards      forwardTable

	limiter     *limits.RateLimiter
	agent       *signing.Agent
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
	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	broker := newBroker(runCtx, options)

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

	socketListener, err := listenUnixSocket(broker.root.BrokerSocket(), true)
	if err != nil {
		return err
	}
	proxySocketListener, err := listenUnixSocket(
		broker.root.BrokerProxySocket(), false)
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

	broker.projects.reloadFloor()
	if err := broker.projects.reloadAll(); err != nil {
		broker.logger.Print(err)
	}
	broker.restoreListeners()

	controlServer := &http.Server{
		Handler:           broker.controlHandler(),
		ReadHeaderTimeout: controlReadHeaderTimeout,
		ErrorLog:          broker.quietLog,
	}
	proxyServer := newProxyHTTPServer(
		broker.runContext, http.HandlerFunc(broker.serveTCP), broker.quietLog)
	serveFailure := make(chan error, 2)
	go func() {
		err := controlServer.Serve(socketListener)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveFailure <- err
		}
	}()
	go func() {
		err := proxyServer.Serve(
			netutil.LimitListener(proxySocketListener, maxBoxConnections))
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveFailure <- err
		}
	}()
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		broker.poll(runCtx)
	}()

	var failure error
	select {
	case <-runCtx.Done():
	case <-broker.shutdownRequested:
	case err := <-serveFailure:
		failure = fmt.Errorf("the broker socket stopped serving: %w", err)
	}
	cancelRun()

	// Remove the socket first so that a replacement broker can bind
	// without a race.
	unlinkSocket()
	graceContext, cancelGrace := context.WithTimeout(
		context.Background(), shutdownGrace)
	defer cancelGrace()
	if err := controlServer.Shutdown(graceContext); err != nil {
		controlServer.Close()
	}
	_ = proxyServer.Close()
	<-pollDone
	broker.closeListeners()
	broker.forwards.closeAll()
	broker.projects.close()
	broker.vaults.lock()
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
		limiter:           limits.NewRateLimiter(now),
		agent:             signing.NewAgent(options.SSHAuthSocket),
		udpSessions:       newUDPSessionTracker(),
		probeListener:     defaultProbeListener,
		shutdownRequested: make(chan struct{}),
	}
	broker.projects = newProjectStore(options.Root, logger, now)
	broker.vaults = newVaultStore(
		options.Root.VaultFile(),
		options.UpstreamTLSConfig,
		broker.dialContext,
		now,
		logger,
		broker.projects.notifyAll,
	)
	broker.inmateTransport = relay.NewTransportWithDialer(
		inmateResponseHeaderTimeout, options.UpstreamTLSConfig, broker.dialContext)
	broker.routeTransport = relay.NewTransportWithDialer(
		routeResponseHeaderTimeout, options.UpstreamTLSConfig, broker.dialContext)
	broker.listeners.byAddress = map[string]*tcpListener{}
	broker.forwards.logger = broker.logger
	broker.forwards.dialForward = options.DialForward
	return broker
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

func (broker *Broker) pollOnce() {
	broker.projects.poll()
	broker.probeListeners()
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
