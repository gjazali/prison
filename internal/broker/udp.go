package broker

import (
	"fmt"
	"net/http"
	"sync"
	"time"

	"prison/internal/broker/brokerlog"
	"prison/internal/broker/protocol"
	"prison/internal/broker/relay"
	"prison/internal/policy"
	"prison/internal/splice"
)

const (
	udpIdleTimeout           = 60 * time.Second
	maxUDPSessionsPerProject = 128
)

type udpSessionTracker struct {
	mutex  sync.Mutex
	counts map[string]int
}

func newUDPSessionTracker() *udpSessionTracker {
	return &udpSessionTracker{counts: map[string]int{}}
}

func (tracker *udpSessionTracker) acquire(projectID string) bool {
	tracker.mutex.Lock()
	defer tracker.mutex.Unlock()
	if tracker.counts[projectID] >= maxUDPSessionsPerProject {
		return false
	}
	tracker.counts[projectID]++
	return true
}

func (tracker *udpSessionTracker) release(projectID string) {
	tracker.mutex.Lock()
	defer tracker.mutex.Unlock()
	count := tracker.counts[projectID]
	if count <= 1 {
		delete(tracker.counts, projectID)
		return
	}
	tracker.counts[projectID] = count - 1
}

func (broker *Broker) serveUDPConnect(w http.ResponseWriter, r *http.Request,
	snapshot *projectSnapshot, client, host string, port int, started time.Time) {
	record := func(outcome string, status int, moved int64, errText string) {
		broker.record(brokerlog.Entry{
			Kind: brokerlog.KindEgress, Project: snapshot.id, Client: client,
			Method: r.Method, Protocol: protocol.ProtocolUDP, Host: host, Port: port,
			Outcome: outcome, Status: status, Bytes: moved,
			DurationMS: broker.elapsedMilliseconds(started), Error: errText,
		})
	}

	if _, _, ok := protocol.ParseZoneName(host); ok {
		relay.WriteError(w, http.StatusForbidden,
			fmt.Sprintf("internal host %s does not accept UDP", host))
		record(outcomeRefused, http.StatusForbidden, 0, "")
		return
	}
	// Block UDP on intercepted TLS destinations so QUIC cannot bypass credential injection.
	if broker.isInterceptedTarget(snapshot, host, port) {
		relay.WriteError(w, http.StatusForbidden,
			fmt.Sprintf("UDP is not allowed on intercepted host %s:%d", host, port))
		record(outcomeRefused, http.StatusForbidden, 0, "")
		return
	}
	decision := broker.allowListFor(snapshot).AllowsProtocol(host, port, policy.ProtocolUDP)
	if !decision.Allowed {
		broker.refuseDestination(w, snapshot, client, r.Method, policy.ProtocolUDP,
			host, port, decision, started)
		return
	}
	if err := broker.checkLiteralAddress(host); err != nil {
		broker.refuseRestricted(w, snapshot, client, r.Method, protocol.ProtocolUDP,
			host, port, err, started)
		return
	}
	if !broker.udpSessions.acquire(snapshot.id) {
		relay.WriteError(w, http.StatusTooManyRequests,
			fmt.Sprintf("project %s reached the limit of %d active UDP sessions",
				snapshot.id, maxUDPSessionsPerProject))
		record(outcomeRefused, http.StatusTooManyRequests, 0, "")
		return
	}
	defer broker.udpSessions.release(snapshot.id)

	upstream, err := broker.dialUpstream(r.Context(), "udp", host, port)
	if err != nil {
		if isRestrictedAddressError(err) {
			broker.refuseRestricted(w, snapshot, client, r.Method, protocol.ProtocolUDP,
				host, port, err, started)
			return
		}
		relay.WriteError(w, http.StatusBadGateway,
			fmt.Sprintf("cannot reach %s over UDP: %v", host, err))
		record(outcomeUpstreamFailed, http.StatusBadGateway, 0, err.Error())
		return
	}
	conn, err := acknowledgeTunnel(w)
	if err != nil {
		upstream.Close()
		return
	}
	moved := splice.Datagrams(conn, upstream, udpIdleTimeout)
	record(outcomeAllowed, http.StatusOK, moved, "")
}

func (broker *Broker) isInterceptedTarget(
	snapshot *projectSnapshot, host string, port int,
) bool {
	if _, ok := broker.vaults.interceptRouteFor(snapshot, host, port); ok {
		return true
	}
	if _, _, ok := snapshot.interceptInmateFor(host, port); ok {
		return true
	}
	if _, _, ok := snapshot.placeholderTokenInmateFor(host, port); ok {
		return true
	}
	return false
}
