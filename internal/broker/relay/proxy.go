package relay

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	dialTimeout         = 15 * time.Second
	tlsHandshakeTimeout = 15 * time.Second
	idleConnTimeout     = 90 * time.Second
	maxIdleConnsPerHost = 8
)

// StatusClientGone is a nonstandard status. It marks a caller that left
// before the upstream answered.
const StatusClientGone = 499

// ErrForbidden marks dial failures that must return 403 Forbidden.
var ErrForbidden = errors.New("forbidden upstream destination")

var hopByHopHeaders = []string{
	"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
	"Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade",
}

var upgradeHeaders = map[string]bool{"Connection": true, "Upgrade": true}

// credentialHeaders are removed so that a box cannot send its own
// credentials upstream.
var credentialHeaders = []string{
	"Authorization", "X-Api-Key", "Api-Key", "X-Goog-Api-Key",
	"Proxy-Authorization",
}

// forwardedHeaders are removed to hide the box network from upstreams.
var forwardedHeaders = []string{
	"Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto",
	"X-Real-Ip",
}

type Upstream struct {
	Scheme          string
	Host            string
	Header          string
	Value           string
	DropCredentials bool
	ScanUsage       bool
}

func (upstream Upstream) HostHeader() string {
	host, port, err := net.SplitHostPort(upstream.Host)
	if err != nil {
		return upstream.Host
	}
	if (upstream.Scheme == "https" && port == "443") ||
		(upstream.Scheme == "http" && port == "80") {
		if strings.Contains(host, ":") {
			return "[" + host + "]"
		}
		return host
	}
	return upstream.Host
}

type Result struct {
	Status       int
	Model        string
	InputTokens  *int
	OutputTokens *int
	Bytes        int64
	Error        string
	ClientGone   bool
	Forbidden    bool
}

type Transport struct {
	primary *http.Transport
	upgrade *http.Transport
}

type DialContextFunc func(ctx context.Context, network, address string) (net.Conn, error)

func NewTransportWithDialer(responseHeaderTimeout time.Duration,
	tlsConfig *tls.Config, dialContext DialContextFunc) *Transport {
	var primaryProtocols http.Protocols
	primaryProtocols.SetHTTP1(true)
	primaryProtocols.SetHTTP2(true)

	var upgradeProtocols http.Protocols
	upgradeProtocols.SetHTTP1(true)

	return &Transport{
		primary: newHTTPTransport(responseHeaderTimeout, tlsConfig, &primaryProtocols, dialContext),
		upgrade: newHTTPTransport(responseHeaderTimeout, tlsConfig, &upgradeProtocols, dialContext),
	}
}

func newHTTPTransport(responseHeaderTimeout time.Duration,
	tlsConfig *tls.Config, protocols *http.Protocols, dialContext DialContextFunc) *http.Transport {
	if dialContext == nil {
		dialer := &net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}
		dialContext = dialer.DialContext
	}
	return &http.Transport{
		Proxy:                 nil,
		DialContext:           dialContext,
		TLSClientConfig:       tlsConfig,
		TLSHandshakeTimeout:   tlsHandshakeTimeout,
		ResponseHeaderTimeout: responseHeaderTimeout,
		MaxIdleConnsPerHost:   maxIdleConnsPerHost,
		IdleConnTimeout:       idleConnTimeout,
		Protocols:             protocols,
	}
}

func (transport *Transport) RoundTrip(r *http.Request) (*http.Response, error) {
	if IsUpgradeRequest(r.Header) {
		return transport.upgrade.RoundTrip(r)
	}
	return transport.primary.RoundTrip(r)
}

func (transport *Transport) CloseIdleConnections() {
	transport.primary.CloseIdleConnections()
	transport.upgrade.CloseIdleConnections()
}

func IsUpgradeRequest(header http.Header) bool {
	if strings.TrimSpace(header.Get("Upgrade")) == "" {
		return false
	}
	for _, value := range header.Values("Connection") {
		for _, token := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "upgrade") {
				return true
			}
		}
	}
	return false
}

func DropHopByHopHeaders(header http.Header, keepUpgrade bool) {
	keepTrailers := headerHasToken(header.Values("Te"), "trailers")
	for _, value := range header.Values("Connection") {
		for _, token := range strings.Split(value, ",") {
			name := http.CanonicalHeaderKey(strings.TrimSpace(token))
			if name != "" && (!keepUpgrade || !upgradeHeaders[name]) {
				header.Del(name)
			}
		}
	}
	for _, name := range hopByHopHeaders {
		if keepUpgrade && upgradeHeaders[name] {
			continue
		}
		header.Del(name)
	}
	if keepTrailers {
		header.Set("Te", "trailers")
	}
}

func headerHasToken(values []string, wanted string) bool {
	for _, value := range values {
		for _, token := range strings.Split(value, ",") {
			if strings.EqualFold(strings.TrimSpace(token), wanted) {
				return true
			}
		}
	}
	return false
}

func DropCredentialHeaders(header http.Header) {
	for _, name := range credentialHeaders {
		header.Del(name)
	}
}

type upstreamProxy struct {
	transport http.RoundTripper
	upstream  Upstream
	onDone    func(Result)
	errorLog  *log.Logger
}

func NewUpstreamProxy(transport http.RoundTripper, upstream Upstream,
	onDone func(Result)) http.Handler {
	if onDone == nil {
		onDone = func(Result) {}
	}
	return &upstreamProxy{
		transport: transport,
		upstream:  upstream,
		onDone:    onDone,
		errorLog:  log.New(io.Discard, "", 0),
	}
}

func (proxy *upstreamProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	exchange := &exchange{
		ctx:       r.Context(),
		scanUsage: proxy.upstream.ScanUsage,
		onDone:    proxy.onDone,
	}
	if proxy.upstream.ScanUsage {
		exchange.preview.limit = ModelPreviewBytes
	}
	reverse := &httputil.ReverseProxy{
		Transport:     proxy.transport,
		FlushInterval: -1,
		ErrorLog:      proxy.errorLog,
		Rewrite: func(request *httputil.ProxyRequest) {
			proxy.rewrite(request, exchange)
		},
		ModifyResponse: exchange.observeResponse,
		ErrorHandler:   exchange.fail,
	}
	reverse.ServeHTTP(w, r)
}

func (proxy *upstreamProxy) rewrite(request *httputil.ProxyRequest,
	exchange *exchange) {
	request.SetURL(&url.URL{
		Scheme: proxy.upstream.Scheme,
		Host:   proxy.upstream.Host,
	})
	request.Out.Host = proxy.upstream.HostHeader()
	header := request.Out.Header
	DropHopByHopHeaders(header, IsUpgradeRequest(request.In.Header))
	if proxy.upstream.DropCredentials {
		DropCredentialHeaders(header)
	} else {
		header.Del("Proxy-Authorization")
	}
	for _, name := range forwardedHeaders {
		header.Del(name)
	}
	if proxy.upstream.Header != "" {
		header.Set(proxy.upstream.Header, proxy.upstream.Value)
	}
	if proxy.upstream.ScanUsage &&
		request.Out.Body != nil && request.Out.Body != http.NoBody {
		request.Out.Body = &previewingBody{
			ReadCloser: request.Out.Body,
			capture:    &exchange.preview,
		}
	}
}

type exchange struct {
	ctx       context.Context
	scanUsage bool
	preview   previewCapture
	usage     UsageScanner
	bytes     int64
	once      sync.Once
	onDone    func(Result)
}

func (exchange *exchange) finish(status int, errorText string,
	clientGone, forbidden bool) {
	exchange.once.Do(func() {
		model := ""
		if exchange.scanUsage {
			model = ModelFromPreview(exchange.preview.snapshot())
		}
		exchange.onDone(Result{
			Status:       status,
			Model:        model,
			InputTokens:  exchange.usage.InputTokens,
			OutputTokens: exchange.usage.OutputTokens,
			Bytes:        exchange.bytes,
			Error:        errorText,
			ClientGone:   clientGone,
			Forbidden:    forbidden,
		})
	})
}

func (exchange *exchange) observeResponse(response *http.Response) error {
	if response.StatusCode == http.StatusSwitchingProtocols {
		exchange.finish(response.StatusCode, "", false, false)
		return nil
	}
	response.Body = &scanningBody{
		ReadCloser: response.Body,
		exchange:   exchange,
		status:     response.StatusCode,
	}
	return nil
}

func (exchange *exchange) fail(w http.ResponseWriter, r *http.Request,
	err error) {
	if r.Context().Err() != nil || errors.Is(err, context.Canceled) {
		exchange.finish(StatusClientGone, err.Error(), true, false)
		return
	}
	if errors.Is(err, ErrForbidden) {
		exchange.finish(http.StatusForbidden, err.Error(), false, true)
		WriteError(w, http.StatusForbidden,
			"egress to restricted host address is not allowed")
		return
	}
	exchange.finish(http.StatusBadGateway, err.Error(), false, false)
	WriteError(w, http.StatusBadGateway, "upstream request failed: "+err.Error())
}

type previewingBody struct {
	io.ReadCloser
	capture *previewCapture
}

func (body *previewingBody) Read(buffer []byte) (int, error) {
	count, err := body.ReadCloser.Read(buffer)
	if count > 0 {
		body.capture.observe(buffer[:count])
	}
	return count, err
}

type scanningBody struct {
	io.ReadCloser
	exchange *exchange
	status   int
	readErr  error
}

func (body *scanningBody) Read(buffer []byte) (int, error) {
	count, err := body.ReadCloser.Read(buffer)
	if count > 0 {
		body.exchange.bytes += int64(count)
		if body.exchange.scanUsage {
			body.exchange.usage.Feed(buffer[:count])
		}
	}
	if err != nil && !errors.Is(err, io.EOF) && body.readErr == nil {
		body.readErr = err
	}
	return count, err
}

func (body *scanningBody) Close() error {
	err := body.ReadCloser.Close()
	errorText := ""
	clientGone := false
	if body.readErr != nil {
		errorText = body.readErr.Error()
		clientGone = errors.Is(body.readErr, context.Canceled) ||
			(body.exchange.ctx != nil && body.exchange.ctx.Err() != nil)
	}
	body.exchange.finish(body.status, errorText, clientGone, false)
	return err
}
