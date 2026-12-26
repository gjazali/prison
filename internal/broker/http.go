package broker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"prison/internal/broker/relay"
)

const maxControlBodyBytes = 4 << 20

func writeJSON(w http.ResponseWriter, status int, value any) {
	body, err := json.Marshal(value)
	if err != nil {
		relay.WriteError(w, http.StatusInternalServerError,
			"cannot encode the response: "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	w.Write(body)
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, out any) bool {
	body := http.MaxBytesReader(w, r.Body, maxControlBodyBytes)
	if err := json.NewDecoder(body).Decode(out); err != nil {
		relay.WriteError(w, http.StatusBadRequest,
			"the request body is not valid JSON: "+err.Error())
		return false
	}
	return true
}

func writeTextLines(w http.ResponseWriter, lines []string) {
	var body strings.Builder
	for _, line := range lines {
		body.WriteString(line)
		body.WriteByte('\n')
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(body.Len()))
	w.WriteHeader(http.StatusOK)
	io.WriteString(w, body.String())
}

func listenUnixSocket(
	socketPath string, refuseLive bool,
) (net.Listener, error) {
	if refuseLive {
		if _, err := os.Lstat(socketPath); err == nil {
			probe, err := net.DialTimeout("unix", socketPath, time.Second)
			if err == nil {
				probe.Close()
				return nil, fmt.Errorf("another broker is listening on %s. "+
					"Run `prison broker stop`", socketPath)
			}
			if err := os.Remove(socketPath); err != nil {
				return nil, fmt.Errorf("cannot remove the stale socket %s: %w",
					socketPath, err)
			}
		}
	} else {
		if err := os.Remove(socketPath); err != nil && !os.IsNotExist(err) {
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

func newProxyHTTPServer(
	ctx context.Context, handler http.Handler, errorLog *log.Logger,
) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       tunnelIdleTimeout,
		ErrorLog:          errorLog,
		BaseContext: func(net.Listener) context.Context {
			return ctx
		},
	}
}

func newTunnelHTTPServer(
	handler http.Handler, useTLS bool, errorLog *log.Logger,
) *http.Server {
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	if useTLS {
		protocols.SetHTTP2(true)
	} else {
		protocols.SetUnencryptedHTTP2(true)
	}
	return &http.Server{
		Handler:           tunnelHandler(handler),
		Protocols:         &protocols,
		ReadHeaderTimeout: readHeaderTimeout,
		IdleTimeout:       tunnelIdleTimeout,
		ErrorLog:          errorLog,
	}
}
