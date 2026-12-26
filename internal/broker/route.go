package broker

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"

	"prison/internal/broker/brokerlog"
	"prison/internal/broker/relay"
	"prison/internal/vault"
)

func (broker *Broker) routeHandler(projectID, secretName, logKind, successOutcome string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started := broker.now()
		var upstreamHost string
		refuse := func(status int, message string) {
			relay.WriteError(w, status, message)
			broker.record(brokerlog.Entry{
				Kind: logKind, Project: projectID, Secret: secretName,
				Method: r.Method, Path: r.URL.Path, Host: upstreamHost,
				Status: status, Outcome: outcomeRefused,
				DurationMS: broker.elapsedMilliseconds(started),
			})
		}
		snapshot := broker.projects.snapshot(projectID)
		if snapshot == nil {
			refuse(http.StatusNotFound, errNoProject.Error())
			return
		}
		secret := broker.vaults.grantedSecret(snapshot, secretName)
		if secret == nil || secret.Mode != vault.ModeRoute || secret.Route == nil {
			refuse(http.StatusNotFound, fmt.Sprintf(
				"no route %q for this project. Run `prison secret grant %s`",
				secretName, secretName))
			return
		}
		spec := secret.Route
		upstreamHost, _ = vault.SplitUpstream(spec.Upstream)
		if !isCanonicalPath(r.URL) {
			refuse(http.StatusBadRequest, errPathNotCanonical.Error())
			return
		}
		if !hasPathPrefix(r.URL.Path, spec.PathPrefix) {
			refuse(http.StatusNotFound, fmt.Sprintf(
				"the %s route only forwards %s", secretName, spec.PathPrefix))
			return
		}
		if len(spec.Methods) > 0 && !containsString(spec.Methods, r.Method) {
			w.Header().Set("Allow", strings.Join(spec.Methods, ", "))
			refuse(http.StatusMethodNotAllowed, fmt.Sprintf(
				"the %s route allows %s", secretName, strings.Join(spec.Methods, ", ")))
			return
		}
		if !broker.limiter.Allow(rateKey(projectID, secretName), spec.RateLimit) {
			refuse(http.StatusTooManyRequests, fmt.Sprintf(
				"the %s route allows %d requests a minute", secretName, spec.RateLimit))
			return
		}
		if secret.Value == "" {
			refuse(http.StatusServiceUnavailable, fmt.Sprintf(
				"the %s secret has no value", secretName))
			return
		}
		upstream := relay.Upstream{
			Scheme:          "https",
			Host:            upstreamAddress(spec.Upstream),
			Header:          spec.Header,
			Value:           spec.Prefix + secret.Value,
			DropCredentials: true,
		}
		proxy := relay.NewUpstreamProxy(broker.routeTransport, upstream,
			func(result relay.Result) {
				broker.record(brokerlog.Entry{
					Kind: logKind, Project: projectID, Secret: secretName,
					Method: r.Method, Path: r.URL.Path, Host: upstreamHost,
					Status: result.Status, Bytes: result.Bytes,
					Outcome:    proxyOutcome(result, successOutcome),
					DurationMS: broker.elapsedMilliseconds(started), Error: result.Error,
				})
			})
		proxy.ServeHTTP(w, r)
	})
}

var errPathNotCanonical = errors.New("the request path is not canonical")

// isCanonicalPath is false for a path that an upstream can normalize to a
// path outside the prefix.
func isCanonicalPath(requestURL *url.URL) bool {
	requestPath := requestURL.Path
	if requestPath == "" {
		requestPath = "/"
	}
	cleaned := path.Clean(requestPath)
	if strings.HasSuffix(requestPath, "/") && cleaned != "/" {
		cleaned += "/"
	}
	escaped := strings.ToLower(requestURL.EscapedPath())
	return cleaned == requestPath &&
		!strings.Contains(requestPath, `\`) &&
		!strings.Contains(escaped, "%2e") &&
		!strings.Contains(escaped, "%2f") &&
		!strings.Contains(escaped, "%5c")
}

// hasPathPrefix checks prefix on a path segment boundary so "/v1" matches
// "/v1" and "/v1/..." without matching "/v10".
func hasPathPrefix(requestPath, prefix string) bool {
	if prefix == "" || prefix == "/" {
		return strings.HasPrefix(requestPath, "/")
	}
	if strings.HasSuffix(prefix, "/") {
		return strings.HasPrefix(requestPath, prefix)
	}
	return requestPath == prefix || strings.HasPrefix(requestPath, prefix+"/")
}

func containsString(values []string, wanted string) bool {
	for _, value := range values {
		if value == wanted {
			return true
		}
	}
	return false
}
