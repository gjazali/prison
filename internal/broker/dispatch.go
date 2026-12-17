package broker

import (
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"prison/internal/broker/brokerlog"
	"prison/internal/broker/protocol"
	"prison/internal/broker/relay"
	"prison/internal/policy"
)

const (
	outcomeAllowed          = "allowed"
	outcomeDeniedHost       = "denied-host"
	outcomeDeniedPort       = "denied-port"
	outcomeDeniedProtocol   = "denied-protocol"
	outcomeDeniedRestricted = "denied-restricted"
	outcomeUpstreamFailed   = "upstream-failed"
	outcomeUnauthenticated  = "unauthenticated"
	outcomeMalformed        = "malformed"
	outcomeRefused          = "refused"
	outcomeForwarded        = "forwarded"
	outcomeClientGone       = "client-gone"
)

func (broker *Broker) serveTCP(w http.ResponseWriter, r *http.Request) {
	started := broker.now()
	client := clientAddress(r.RemoteAddr)
	host, port := requestTarget(r)
	snapshot := broker.authenticate(r)
	if snapshot == nil {
		w.Header().Set("Proxy-Authenticate", `Basic realm="prison"`)
		relay.WriteError(w, http.StatusProxyAuthRequired,
			"the Proxy-Authorization password must be the project token")
		broker.record(brokerlog.Entry{
			Kind: brokerlog.KindEgress, Client: client, Method: r.Method,
			Host: host, Port: port, Outcome: outcomeUnauthenticated,
			Status:     http.StatusProxyAuthRequired,
			DurationMS: broker.elapsedMilliseconds(started),
		})
		return
	}
	switch {
	case r.Method == http.MethodConnect:
		broker.serveConnect(w, r, snapshot, client, started)
	case r.URL.Host != "" && strings.EqualFold(r.URL.Scheme, "http"):
		broker.serveAbsoluteURI(w, r, snapshot, client, started)
	default:
		relay.WriteError(w, http.StatusBadRequest,
			"only CONNECT and absolute http URIs are proxied")
		broker.record(brokerlog.Entry{
			Kind: brokerlog.KindEgress, Project: snapshot.id, Client: client,
			Method: r.Method, Host: host, Port: port, Outcome: outcomeMalformed,
			Status: http.StatusBadRequest, DurationMS: broker.elapsedMilliseconds(started),
		})
	}
}

func (broker *Broker) authenticate(r *http.Request) *projectSnapshot {
	token, ok := protocol.TokenFromProxyAuthorization(r.Header.Get("Proxy-Authorization"))
	if !ok {
		return nil
	}
	return broker.projects.Load().lookupToken(token)
}

func (broker *Broker) serveConnect(w http.ResponseWriter, r *http.Request,
	snapshot *projectSnapshot, client string, started time.Time) {
	target := r.URL.Host
	if target == "" {
		target = r.Host
	}
	transport := strings.ToLower(strings.TrimSpace(r.Header.Get(protocol.HeaderProtocol)))
	defaultPort := 443
	switch transport {
	case "", protocol.ProtocolTCP:
	case protocol.ProtocolUDP:
		defaultPort = 0
	default:
		host, port, _ := splitConnectTarget(target, 443)
		relay.WriteError(w, http.StatusBadRequest,
			fmt.Sprintf("unsupported %s value %q", protocol.HeaderProtocol, transport))
		broker.record(brokerlog.Entry{
			Kind: brokerlog.KindEgress, Project: snapshot.id, Client: client,
			Method: r.Method, Protocol: transport, Host: host, Port: port,
			Outcome: outcomeMalformed, Status: http.StatusBadRequest,
			DurationMS: broker.elapsedMilliseconds(started),
		})
		return
	}
	host, port, ok := splitConnectTarget(target, defaultPort)
	if !ok {
		relay.WriteError(w, http.StatusBadRequest,
			fmt.Sprintf("%q is not a valid host:port", target))
		broker.record(brokerlog.Entry{
			Kind: brokerlog.KindEgress, Project: snapshot.id, Client: client,
			Method: r.Method, Protocol: transport, Host: target,
			Outcome: outcomeMalformed, Status: http.StatusBadRequest,
			DurationMS: broker.elapsedMilliseconds(started),
		})
		return
	}
	if transport == protocol.ProtocolUDP {
		broker.serveUDPConnect(w, r, snapshot, client, host, port, started)
		return
	}
	if kind, name, ok := protocol.ParseZoneName(host); ok {
		conn, err := acknowledgeTunnel(w)
		if err != nil {
			return
		}
		broker.serveTunnel(conn, broker.zoneHandler(snapshot.id, kind, name))
		return
	}
	if route := broker.interceptRouteFor(snapshot, host, port); route != nil {
		broker.serveIntercept(w, snapshot, route.Name, host, port, started)
		return
	}
	if inmate, authorityHost, ok := broker.interceptInmateFor(snapshot, host, port); ok {
		broker.serveInmateIntercept(w, snapshot, inmate, authorityHost, host, port, started)
		return
	}
	if inmate, tokenPath, ok := broker.placeholderTokenInmateFor(snapshot, host, port); ok {
		broker.servePlaceholderToken(w, snapshot, inmate, tokenPath, host, port, started)
		return
	}
	decision := broker.allowListFor(snapshot).AllowsProtocol(host, port, policy.ProtocolTCP)
	if !decision.Allowed {
		broker.refuseDestination(w, snapshot, client, r.Method, policy.ProtocolTCP,
			host, port, decision, started)
		return
	}
	if err := broker.checkLiteralAddress(host); err != nil {
		broker.refuseRestricted(w, snapshot, client, r.Method, protocol.ProtocolTCP,
			host, port, err, started)
		return
	}
	upstream, err := broker.dialUpstream(r.Context(), "tcp", host, port)
	if err != nil {
		if isRestrictedAddressError(err) {
			broker.refuseRestricted(w, snapshot, client, r.Method, protocol.ProtocolTCP,
				host, port, err, started)
			return
		}
		relay.WriteError(w, http.StatusBadGateway,
			fmt.Sprintf("cannot reach %s: %v", host, err))
		broker.record(brokerlog.Entry{
			Kind: brokerlog.KindEgress, Project: snapshot.id, Client: client,
			Method: r.Method, Protocol: protocol.ProtocolTCP, Host: host, Port: port,
			Outcome: outcomeUpstreamFailed, Status: http.StatusBadGateway,
			DurationMS: broker.elapsedMilliseconds(started), Error: err.Error(),
		})
		return
	}
	conn, err := acknowledgeTunnel(w)
	if err != nil {
		upstream.Close()
		return
	}
	moved := relay.Splice(conn, upstream, tunnelIdleTimeout)
	broker.record(brokerlog.Entry{
		Kind: brokerlog.KindEgress, Project: snapshot.id, Client: client,
		Method: r.Method, Protocol: protocol.ProtocolTCP, Host: host, Port: port,
		Outcome: outcomeAllowed, Status: http.StatusOK, Bytes: moved,
		DurationMS: broker.elapsedMilliseconds(started),
	})
}

func (broker *Broker) serveIntercept(w http.ResponseWriter, snapshot *projectSnapshot,
	secretName, host string, port int, started time.Time) {
	refuse := func(message string) {
		relay.WriteError(w, http.StatusBadGateway, message)
		broker.record(brokerlog.Entry{
			Kind: brokerlog.KindRoute, Project: snapshot.id, Secret: secretName,
			Method: http.MethodConnect, Host: host, Port: port,
			Outcome: outcomeRefused, Status: http.StatusBadGateway,
			DurationMS: broker.elapsedMilliseconds(started),
		})
	}
	authorities := broker.currentAuthorities()
	if authorities == nil {
		refuse(fmt.Sprintf("no certificate authority to terminate TLS for %s "+
			"on the %s route", host, secretName))
		return
	}
	tlsConfig, err := authorities.TLSConfig(host)
	if err != nil {
		refuse(fmt.Sprintf("cannot make a certificate for %s: %v", host, err))
		return
	}
	conn, err := acknowledgeTunnel(w)
	if err != nil {
		return
	}
	broker.serveTLSTunnel(conn, tlsConfig,
		broker.routeHandler(snapshot.id, secretName, brokerlog.KindRoute, "intercepted"))
}

func (broker *Broker) serveInmateIntercept(w http.ResponseWriter, snapshot *projectSnapshot,
	inmate, authorityHost, host string, port int, started time.Time) {
	refuse := func(message string) {
		relay.WriteError(w, http.StatusBadGateway, message)
		broker.record(brokerlog.Entry{
			Kind: brokerlog.KindInmate, Project: snapshot.id, Inmate: inmate,
			Method: http.MethodConnect, Host: host, Port: port,
			Outcome: outcomeRefused, Status: http.StatusBadGateway,
			DurationMS: broker.elapsedMilliseconds(started),
		})
	}
	authorities := broker.currentAuthorities()
	if authorities == nil {
		refuse(fmt.Sprintf("no certificate authority to terminate TLS for %s "+
			"on the %s inmate. Unlock the vault", host, inmate))
		return
	}
	tlsConfig, err := authorities.TLSConfigFor(authorityHost, host)
	if err != nil {
		refuse(fmt.Sprintf("cannot make a certificate for %s: %v", host, err))
		return
	}
	conn, err := acknowledgeTunnel(w)
	if err != nil {
		return
	}
	broker.serveTLSTunnel(conn, tlsConfig,
		broker.inmateHandler(snapshot.id, inmate, host, port, "intercepted"))
}

func (broker *Broker) servePlaceholderToken(w http.ResponseWriter, snapshot *projectSnapshot,
	inmate, tokenPath, host string, port int, started time.Time) {
	refuse := func(message string) {
		relay.WriteError(w, http.StatusBadGateway, message)
		broker.record(brokerlog.Entry{
			Kind: brokerlog.KindInmate, Project: snapshot.id, Inmate: inmate,
			Method: http.MethodConnect, Host: host, Port: port,
			Outcome: outcomeRefused, Status: http.StatusBadGateway,
			DurationMS: broker.elapsedMilliseconds(started),
		})
	}
	authorities := broker.currentAuthorities()
	if authorities == nil {
		refuse(fmt.Sprintf("no certificate authority to terminate TLS for %s "+
			"on the %s inmate. Unlock the vault", host, inmate))
		return
	}
	tlsConfig, err := authorities.TLSConfig(host)
	if err != nil {
		refuse(fmt.Sprintf("cannot make a certificate for %s: %v", host, err))
		return
	}
	conn, err := acknowledgeTunnel(w)
	if err != nil {
		return
	}
	broker.serveTLSTunnel(conn, tlsConfig,
		broker.placeholderTokenHandler(snapshot.id, inmate, host, tokenPath))
}

func (broker *Broker) serveAbsoluteURI(w http.ResponseWriter, r *http.Request,
	snapshot *projectSnapshot, client string, started time.Time) {
	host := normalizeHost(r.URL.Hostname())
	port := 80
	if portText := r.URL.Port(); portText != "" {
		parsed, err := strconv.Atoi(portText)
		if err != nil || parsed < 1 || parsed > 65535 {
			relay.WriteError(w, http.StatusBadRequest,
				fmt.Sprintf("%q is not a valid port", portText))
			return
		}
		port = parsed
	}
	if kind, name, ok := protocol.ParseZoneName(host); ok {
		broker.zoneHandler(snapshot.id, kind, name).ServeHTTP(w, r)
		return
	}
	decision := broker.allowListFor(snapshot).AllowsProtocol(host, port, policy.ProtocolTCP)
	if !decision.Allowed {
		broker.refuseDestination(w, snapshot, client, r.Method, policy.ProtocolTCP,
			host, port, decision, started)
		return
	}
	if err := broker.checkLiteralAddress(host); err != nil {
		broker.refuseRestricted(w, snapshot, client, r.Method, protocol.ProtocolTCP,
			host, port, err, started)
		return
	}
	upstream := relay.Upstream{Scheme: "http", Host: r.URL.Host}
	proxy := relay.NewUpstreamProxy(broker.routeTransport, upstream,
		func(result relay.Result) {
			outcome := outcomeAllowed
			if result.ClientGone {
				outcome = outcomeClientGone
			} else if result.Status == http.StatusForbidden {
				outcome = outcomeDeniedRestricted
			} else if result.Error != "" {
				outcome = outcomeUpstreamFailed
			}
			broker.record(brokerlog.Entry{
				Kind: brokerlog.KindEgress, Project: snapshot.id, Client: client,
				Method: r.Method, Protocol: protocol.ProtocolTCP, Host: host, Port: port,
				Outcome: outcome, Status: result.Status, Bytes: result.Bytes,
				DurationMS: broker.elapsedMilliseconds(started), Error: result.Error,
			})
		})
	proxy.ServeHTTP(w, r)
}

func (broker *Broker) refuseDestination(w http.ResponseWriter, snapshot *projectSnapshot,
	client, method string, proto policy.Protocol, host string, port int,
	decision policy.Decision, started time.Time) {
	message := fmt.Sprintf("egress policy does not allow %s", host)
	outcome := outcomeDeniedHost
	switch {
	case decision.ProtocolMismatch:
		message = fmt.Sprintf("%s is not allowed over %s. Add %q",
			host, proto, decision.Suggested)
		outcome = outcomeDeniedProtocol
	case decision.HostKnown:
		if proto == policy.ProtocolUDP {
			message = fmt.Sprintf("%s is not allowed on UDP port %d. Add %q",
				host, port, decision.Suggested)
		} else {
			message = fmt.Sprintf("%s is not allowed on port %d. Add %q",
				host, port, decision.Suggested)
		}
		outcome = outcomeDeniedPort
	}
	relay.WriteError(w, http.StatusForbidden, message)
	broker.record(brokerlog.Entry{
		Kind: brokerlog.KindEgress, Project: snapshot.id, Client: client,
		Method: method, Protocol: string(proto), Host: host, Port: port,
		Outcome: outcome, Status: http.StatusForbidden,
		DurationMS: broker.elapsedMilliseconds(started),
	})
}

func (broker *Broker) refuseRestricted(w http.ResponseWriter, snapshot *projectSnapshot,
	client, method, proto, host string, port int, err error, started time.Time) {
	relay.WriteError(w, http.StatusForbidden,
		fmt.Sprintf("egress to restricted host address %s is not allowed", host))
	broker.record(brokerlog.Entry{
		Kind: brokerlog.KindEgress, Project: snapshot.id, Client: client,
		Method: method, Protocol: proto, Host: host, Port: port,
		Outcome: outcomeDeniedRestricted, Status: http.StatusForbidden,
		DurationMS: broker.elapsedMilliseconds(started), Error: err.Error(),
	})
}

func acknowledgeTunnel(w http.ResponseWriter) (net.Conn, error) {
	conn, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		relay.WriteError(w, http.StatusInternalServerError,
			"cannot hijack the connection: "+err.Error())
		return nil, err
	}
	if _, err := buffered.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		conn.Close()
		return nil, err
	}
	if err := buffered.Flush(); err != nil {
		conn.Close()
		return nil, err
	}
	return relay.NewBufferedConn(conn, buffered.Reader), nil
}

func (broker *Broker) serveTunnel(conn net.Conn, handler http.Handler) {
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{
		Handler:           tunnelHandler(handler),
		Protocols:         &protocols,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       tunnelIdleTimeout,
		ErrorLog:          broker.quietLog,
	}
	relay.ServeConnection(server, conn)
}

func (broker *Broker) serveTLSTunnel(conn net.Conn, tlsConfig *tls.Config,
	handler http.Handler) {
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetHTTP2(true)
	server := &http.Server{
		Handler:           tunnelHandler(handler),
		Protocols:         &protocols,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       tunnelIdleTimeout,
		ErrorLog:          broker.quietLog,
	}
	relay.ServeTLSConnection(server, conn, tlsConfig)
}

func tunnelHandler(inner http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			relay.WriteError(w, http.StatusMethodNotAllowed,
				"CONNECT is not allowed inside a tunnel")
			return
		}
		inner.ServeHTTP(w, r)
	})
}

func (broker *Broker) zoneHandler(projectID, kind, name string) http.Handler {
	switch kind {
	case protocol.KindInmate:
		return broker.inmateHandler(projectID, name, "", 0, outcomeForwarded)
	case protocol.KindRoute:
		return broker.routeHandler(projectID, name, brokerlog.KindRoute, "named")
	default:
		return broker.brokerAPIHandler(projectID)
	}
}

func splitConnectTarget(target string, defaultPort int) (host string, port int, ok bool) {
	host, portText, err := net.SplitHostPort(target)
	if err != nil {
		if defaultPort == 0 {
			return "", 0, false
		}
		if strings.HasPrefix(target, "[") && strings.HasSuffix(target, "]") {
			host, portText = target[1:len(target)-1], strconv.Itoa(defaultPort)
		} else if strings.Contains(target, ":") {
			return "", 0, false
		} else {
			host, portText = target, strconv.Itoa(defaultPort)
		}
	}
	port, err = strconv.Atoi(portText)
	if err != nil || port < 1 || port > 65535 {
		return "", 0, false
	}
	if addr, isIP := policy.ParseHostAddr(host); isIP {
		return addr.String(), port, true
	}
	host = normalizeHost(host)
	if host == "" {
		return "", 0, false
	}
	return host, port, true
}

func normalizeHost(host string) string {
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

func requestTarget(r *http.Request) (string, int) {
	if r.Method == http.MethodConnect {
		target := r.URL.Host
		if target == "" {
			target = r.Host
		}
		host, port, ok := splitConnectTarget(target, 443)
		if !ok {
			return target, 0
		}
		return host, port
	}
	if r.URL.Host == "" {
		return "", 0
	}
	port := 80
	if parsed, err := strconv.Atoi(r.URL.Port()); err == nil {
		port = parsed
	}
	return normalizeHost(r.URL.Hostname()), port
}

func clientAddress(remoteAddress string) string {
	host, _, err := net.SplitHostPort(remoteAddress)
	if err != nil {
		return remoteAddress
	}
	return host
}
