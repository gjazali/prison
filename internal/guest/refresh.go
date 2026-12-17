package guest

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"prison/internal/broker/protocol"
	"prison/internal/policy"
)

const (
	brokerWaitTimeout   = 180 * time.Second
	brokerRetryInterval = 2 * time.Second
	refreshInterval     = 30 * time.Second
	longPollWait        = 25 * time.Second
	fetchTimeout        = 20 * time.Second
	maximumAnswerBytes  = 4 * 1024 * 1024
)

type brokerRefresher struct {
	client            *http.Client
	baseURL           string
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

func (r *brokerRefresher) fetch(ctx context.Context,
	path string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		r.baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	response, err := r.client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", path, response.Status)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maximumAnswerBytes))
	if err != nil {
		return nil, fmt.Errorf("GET %s: %w", path, err)
	}
	return body, nil
}

type hostsRefreshResult struct {
	answered    bool
	changed     bool
	notModified bool
}

func (r *brokerRefresher) refreshHosts(ctx context.Context,
	wait time.Duration) hostsRefreshResult {
	path := protocol.PathHosts
	timeout := fetchTimeout
	if r.hostsVersion != "" && wait > 0 {
		path = fmt.Sprintf("%s?since=%s&wait=%s",
			protocol.PathHosts, url.QueryEscape(r.hostsVersion), wait.String())
		timeout = wait + fetchTimeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(reqCtx, http.MethodGet,
		r.baseURL+path, nil)
	if err != nil {
		r.noteHostsError(err.Error())
		return hostsRefreshResult{}
	}
	response, err := r.client.Do(request)
	if err != nil {
		r.noteHostsError(err.Error())
		return hostsRefreshResult{}
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotModified {
		_, _ = io.Copy(io.Discard, response.Body)
		r.noteHostsError("")
		if version := strings.TrimSpace(response.Header.Get(protocol.HeaderHostsVersion)); version != "" {
			r.hostsVersion = version
		}
		return hostsRefreshResult{answered: true, notModified: true}
	}
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, response.Body)
		r.noteHostsError(fmt.Sprintf("GET %s: %s", protocol.PathHosts, response.Status))
		return hostsRefreshResult{}
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maximumAnswerBytes))
	if err != nil {
		r.noteHostsError(fmt.Sprintf("GET %s: %v", protocol.PathHosts, err))
		return hostsRefreshResult{}
	}
	r.noteHostsError("")
	list, count, err := parseHostsAnswer(string(body))
	if err != nil {
		r.logger.Printf("hosts: cannot parse the broker list: %v", err)
		return hostsRefreshResult{answered: true}
	}
	oldVersion := r.hostsVersion
	version := strings.TrimSpace(response.Header.Get(protocol.HeaderHostsVersion))
	if count == 0 {
		r.hostsVersion = version
		return hostsRefreshResult{answered: true}
	}
	r.allowList.Replace(list)
	changed := !r.haveHosts || count != r.lastHostCount || (version != "" && version != oldVersion)
	if changed {
		r.logger.Printf("hosts: the broker allows %d pattern%s", count,
			plural(count))
		if r.onAllowListChange != nil {
			r.onAllowListChange(list)
		}
	}
	r.haveHosts, r.lastHostCount, r.hostsVersion = true, count, version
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
	body, err := r.fetch(ctx, protocol.PathCertificates)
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

// run closes `firstAnswer` after the first successful broker request or
// after the wait times out.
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
			// Guard against a broker that ignores `since` and returns 200 immediately.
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
