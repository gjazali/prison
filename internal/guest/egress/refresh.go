package egress

import (
	"context"
	"log"
	"time"

	"prison/internal/broker/protocol"
	"prison/internal/guest/boxapi"
	"prison/internal/policy"
)

const (
	brokerWaitTimeout   = 180 * time.Second
	brokerRetryInterval = 2 * time.Second
	refreshInterval     = 30 * time.Second
	longPollWait        = 25 * time.Second
	fetchTimeout        = 20 * time.Second
)

type brokerRefresher struct {
	client            *boxapi.Client
	allowList         *allowListHolder
	onAllowListChange func(*policy.AllowList)
	certificates      *certificateInstaller
	logger            *log.Logger

	pollWaitDuration time.Duration
	refreshPeriod    time.Duration
	retryPeriod      time.Duration

	lastHostsError        string
	lastHostCount         int
	hostsVersion          string
	haveHosts             bool
	lastCertificatesError string
	lastCertRefresh       time.Time
}

func (r *brokerRefresher) pollWait() time.Duration {
	if r.pollWaitDuration > 0 {
		return r.pollWaitDuration
	}
	return longPollWait
}

func (r *brokerRefresher) certRefreshPeriod() time.Duration {
	if r.refreshPeriod > 0 {
		return r.refreshPeriod
	}
	return refreshInterval
}

func (r *brokerRefresher) retryDelay() time.Duration {
	if r.retryPeriod > 0 {
		return r.retryPeriod
	}
	return brokerRetryInterval
}

type hostsRefreshResult struct {
	answered    bool
	changed     bool
	notModified bool
}

func (r *brokerRefresher) refreshHosts(ctx context.Context,
	wait time.Duration) hostsRefreshResult {
	timeout := fetchTimeout
	if r.hostsVersion != "" && wait > 0 {
		timeout = wait + fetchTimeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	response, err := r.client.FetchHosts(reqCtx, r.hostsVersion, wait)
	if err != nil {
		r.noteHostsError(err.Error())
		return hostsRefreshResult{}
	}
	r.noteHostsError("")
	if response.NotModified {
		if response.Version != "" {
			r.hostsVersion = response.Version
		}
		return hostsRefreshResult{answered: true, notModified: true}
	}
	list, count, err := parseHostsAnswer(string(response.Body))
	if err != nil {
		r.logger.Printf("hosts: cannot parse the broker list: %v", err)
		return hostsRefreshResult{answered: true}
	}
	oldVersion := r.hostsVersion
	if count == 0 {
		r.hostsVersion = response.Version
		return hostsRefreshResult{answered: true}
	}
	r.allowList.replace(list)
	changed := !r.haveHosts || count != r.lastHostCount ||
		(response.Version != "" && response.Version != oldVersion)
	if changed {
		r.logger.Printf("hosts: the broker allows %d pattern%s", count,
			plural(count))
		if r.onAllowListChange != nil {
			r.onAllowListChange(list)
		}
	}
	r.haveHosts, r.lastHostCount, r.hostsVersion = true, count, response.Version
	return hostsRefreshResult{answered: true, changed: changed}
}

func (r *brokerRefresher) noteHostsError(message string) {
	if message == r.lastHostsError {
		return
	}
	switch {
	case message == "":
		r.logger.Printf("hosts: the broker is reachable")
	case r.haveHosts:
		r.logger.Printf("hosts: the broker is unreachable: %s", message)
	default:
		r.logger.Printf("hosts: the broker is not ready: %s", message)
	}
	r.lastHostsError = message
}

func (r *brokerRefresher) refreshCertificates(ctx context.Context) {
	if r.certificates == nil {
		return
	}
	reqCtx, cancel := context.WithTimeout(ctx, fetchTimeout)
	body, err := r.client.FetchBody(reqCtx, protocol.PathCertificates,
		boxapi.MaxAnswerBytes)
	cancel()
	if err != nil {
		if err.Error() != r.lastCertificatesError {
			r.lastCertificatesError = err.Error()
			if r.haveHosts {
				r.logger.Printf("certificates: %v", err)
			}
		}
		return
	}
	r.lastCertificatesError = ""
	changed, err := r.certificates.install(body)
	if err != nil {
		r.logger.Printf("certificates: %v", err)
		return
	}
	if changed {
		count := len(splitCertificateBundle(body))
		noun := "authorities"
		if count == 1 {
			noun = "authority"
		}
		r.logger.Printf("certificates: trusting %d route %s", count, noun)
	}
}

// run closes `firstAnswer` after the first successful broker request or after
// the wait times out.
func (r *brokerRefresher) run(ctx context.Context,
	firstAnswer chan<- struct{}) {
	deadline := time.Now().Add(brokerWaitTimeout)
	for {
		result := r.refreshHosts(ctx, 0)
		if result.answered {
			r.refreshCertificates(ctx)
			r.lastCertRefresh = time.Now()
			break
		}
		if time.Now().After(deadline) {
			r.logger.Printf("cannot reach the broker after %s. The box has no"+
				" egress until the broker is reachable", brokerWaitTimeout)
			break
		}
		if !sleepContext(ctx, r.retryDelay()) {
			close(firstAnswer)
			return
		}
	}
	close(firstAnswer)
	for ctx.Err() == nil {
		if r.hostsVersion != "" {
			result := r.refreshHosts(ctx, r.pollWait())
			if !result.answered {
				if !sleepContext(ctx, r.retryDelay()) {
					return
				}
				continue
			}
			if result.changed || time.Since(r.lastCertRefresh) >= r.certRefreshPeriod() {
				r.refreshCertificates(ctx)
				r.lastCertRefresh = time.Now()
			}
			// A broker that ignores `since` returns 200 immediately, so wait
			// before polling again.
			if !result.changed && !result.notModified {
				if !sleepContext(ctx, r.certRefreshPeriod()) {
					return
				}
			}
			continue
		}
		if !sleepContext(ctx, r.certRefreshPeriod()) {
			return
		}
		r.refreshHosts(ctx, 0)
		r.refreshCertificates(ctx)
		r.lastCertRefresh = time.Now()
	}
}

func sleepContext(ctx context.Context, duration time.Duration) bool {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func plural(count int) string {
	if count == 1 {
		return ""
	}
	return "s"
}
