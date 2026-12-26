package broker

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"prison/internal/broker/brokerlog"
	"prison/internal/broker/protocol"
	"prison/internal/broker/relay"
	"prison/internal/broker/signing"
	"prison/internal/vault"
)

const maxSignBodyBytes = 16 << 20

const maxHostsWait = 60 * time.Second

const unknownPathMessage = "unknown path. Use /v1/hosts, /v1/certificates, " +
	"/v1/environment, /v1/keys, or /v1/sign"

func (broker *Broker) brokerAPIHandler(projectID string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		snapshot := broker.projects.snapshot(projectID)
		if snapshot == nil {
			relay.WriteError(w, http.StatusNotFound, errNoProject.Error())
			return
		}
		wantMethod := http.MethodGet
		if r.URL.Path == protocol.PathSign {
			wantMethod = http.MethodPost
		}
		switch r.URL.Path {
		case protocol.PathHosts, protocol.PathCertificates, protocol.PathEnvironment,
			protocol.PathKeys, protocol.PathSign:
		default:
			relay.WriteError(w, http.StatusNotFound, unknownPathMessage)
			return
		}
		if r.Method != wantMethod {
			w.Header().Set("Allow", wantMethod)
			relay.WriteError(w, http.StatusMethodNotAllowed,
				fmt.Sprintf("%s accepts only %s", r.URL.Path, wantMethod))
			return
		}
		switch r.URL.Path {
		case protocol.PathHosts:
			broker.serveHosts(w, r, projectID)
		case protocol.PathCertificates:
			broker.serveCertificates(w, snapshot)
		case protocol.PathEnvironment:
			writeTextLines(w, broker.vaults.environmentLines(snapshot))
		case protocol.PathKeys:
			broker.serveKeys(w, r, snapshot)
		case protocol.PathSign:
			broker.serveSign(w, r, snapshot)
		}
	})
}

func (broker *Broker) serveHosts(
	w http.ResponseWriter, r *http.Request, projectID string,
) {
	query := r.URL.Query()
	since := strings.TrimSpace(query.Get("since"))
	var wait time.Duration
	if waitText := strings.TrimSpace(query.Get("wait")); waitText != "" {
		if parsed, err := time.ParseDuration(waitText); err == nil && parsed > 0 {
			if parsed > maxHostsWait {
				parsed = maxHostsWait
			}
			wait = parsed
		}
	}
	if since == "" || wait <= 0 {
		lines, version, ok := broker.currentHosts(projectID)
		if !ok {
			relay.WriteError(w, http.StatusNotFound, errNoProject.Error())
			return
		}
		w.Header().Set(protocol.HeaderHostsVersion, version)
		writeTextLines(w, lines)
		return
	}

	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		changed := broker.projects.hostsNotifyChannel(projectID)
		lines, version, ok := broker.currentHosts(projectID)
		if !ok {
			relay.WriteError(w, http.StatusNotFound, errNoProject.Error())
			return
		}
		if version != since {
			w.Header().Set(protocol.HeaderHostsVersion, version)
			writeTextLines(w, lines)
			return
		}
		select {
		case <-changed:
		case <-timer.C:
			w.Header().Set(protocol.HeaderHostsVersion, version)
			w.WriteHeader(http.StatusNotModified)
			return
		case <-r.Context().Done():
			return
		case <-broker.shutdownRequested:
			w.Header().Set(protocol.HeaderHostsVersion, version)
			w.WriteHeader(http.StatusNotModified)
			return
		case <-broker.runContext.Done():
			return
		}
	}
}

func (broker *Broker) serveCertificates(
	w http.ResponseWriter, snapshot *projectSnapshot,
) {
	var bundle []byte
	hosts := broker.interceptHosts(snapshot)
	if authorities := broker.vaults.currentAuthorities(); authorities != nil &&
		len(hosts) > 0 {
		built, err := authorities.Bundle(hosts)
		if err != nil {
			relay.WriteError(w, http.StatusInternalServerError,
				"cannot make the certificate bundle: "+err.Error())
			return
		}
		bundle = built
	}
	w.Header().Set("Content-Type", "application/x-pem-file")
	w.Header().Set("Content-Length", strconv.Itoa(len(bundle)))
	w.WriteHeader(http.StatusOK)
	w.Write(bundle)
}

func (broker *Broker) serveKeys(
	w http.ResponseWriter, r *http.Request, snapshot *projectSnapshot,
) {
	keys := []protocol.KeyDescription{}
	for _, secret := range broker.vaults.grantedSecrets(snapshot) {
		if secret.Mode != vault.ModeSign || secret.Sign == nil {
			continue
		}
		described := protocol.KeyDescription{
			Secret:      secret.Name,
			Algorithm:   secret.Sign.Algorithm,
			Fingerprint: secret.Sign.Fingerprint,
			Namespace:   secret.Sign.Namespace,
			Available:   secret.Sign.Algorithm != vault.AlgorithmSSHAgent,
		}
		if secret.Sign.Algorithm == vault.AlgorithmSSHAgent {
			if publicKey, err := broker.agent.PublicKey(r.Context(),
				secret.Sign.Fingerprint); err == nil {
				described.PublicKey = &publicKey
				described.Available = true
			}
		}
		keys = append(keys, described)
	}
	writeJSON(w, http.StatusOK, protocol.KeysResponse{Keys: keys})
}

func decodeSignRequest(
	w http.ResponseWriter, body io.ReadCloser,
) (*protocol.SignRequest, string) {
	decoder := json.NewDecoder(http.MaxBytesReader(w, body, maxSignBodyBytes))
	var request *protocol.SignRequest
	if err := decoder.Decode(&request); err != nil {
		var typeErr *json.UnmarshalTypeError
		if errors.As(err, &typeErr) {
			if typeErr.Field == "" {
				return nil, "the request body is not an object"
			}
			if typeErr.Field == "data" {
				return nil, `"data" must be base64 of the bytes to sign`
			}
			return nil, "the request body is not JSON"
		}
		var syntaxErr *json.SyntaxError
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
			errors.As(err, &syntaxErr) {
			return nil, "the request body is not JSON"
		}
		return nil, "cannot read the request body: " + err.Error()
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		var syntaxErr *json.SyntaxError
		if err == nil || errors.Is(err, io.ErrUnexpectedEOF) ||
			errors.As(err, &syntaxErr) {
			return nil, "the request body is not JSON"
		}
		return nil, "cannot read the request body: " + err.Error()
	}
	if request == nil {
		return nil, "the request body is not an object"
	}
	return request, ""
}

func (broker *Broker) serveSign(
	w http.ResponseWriter, r *http.Request, snapshot *projectSnapshot,
) {
	started := broker.now()
	secretName := ""
	status := 0
	defer func() {
		broker.record(brokerlog.Entry{
			Kind: brokerlog.KindSign, Project: snapshot.id, Secret: secretName,
			Status: status, DurationMS: broker.elapsedMilliseconds(started),
		})
	}()
	refuse := func(code int, message string) {
		status = code
		relay.WriteError(w, code, message)
	}

	request, decodeErr := decodeSignRequest(w, r.Body)
	if decodeErr != "" {
		refuse(http.StatusBadRequest, decodeErr)
		return
	}
	secretName = request.Secret
	secret := broker.vaults.grantedSecret(snapshot, secretName)
	if secret == nil || secret.Mode != vault.ModeSign || secret.Sign == nil {
		refuse(http.StatusNotFound, fmt.Sprintf(
			"no signing secret %q for this project", secretName))
		return
	}
	data, err := base64.StdEncoding.DecodeString(request.Data)
	if err != nil {
		refuse(http.StatusBadRequest, `"data" must be base64 of the bytes to sign`)
		return
	}
	if !broker.limiter.Allow(rateKey(snapshot.id, secretName), secret.Sign.RateLimit) {
		refuse(http.StatusTooManyRequests, fmt.Sprintf(
			"the %s secret allows %d signatures a minute",
			secretName, secret.Sign.RateLimit))
		return
	}
	if secret.Sign.Algorithm == vault.AlgorithmHMACSHA256 {
		digest := signing.HMACSHA256([]byte(secret.Value), data)
		status = http.StatusOK
		writeJSON(w, status, protocol.SignResponse{
			Secret:    secretName,
			Algorithm: vault.AlgorithmHMACSHA256,
			Signature: base64.StdEncoding.EncodeToString(digest),
		})
		return
	}
	namespace := request.Namespace
	if secret.Sign.Namespace != "" && namespace != "" &&
		namespace != secret.Sign.Namespace {
		refuse(http.StatusForbidden, fmt.Sprintf(
			"the %s secret signs only in the %q namespace",
			secretName, secret.Sign.Namespace))
		return
	}
	if namespace == "" {
		namespace = secret.Sign.Namespace
	}
	if namespace == "" {
		namespace = "git"
	}
	signature, err := broker.agent.SignSSHSIG(r.Context(), secret.Sign.Fingerprint,
		namespace, data)
	if err != nil {
		refuse(http.StatusServiceUnavailable, err.Error())
		return
	}
	status = http.StatusOK
	writeJSON(w, status, protocol.SignResponse{
		Secret:    secretName,
		Algorithm: vault.AlgorithmSSHAgent,
		Namespace: signature.Namespace,
		PublicKey: signature.PublicKey,
		Signature: string(signature.Armored),
	})
}

func rateKey(projectID, secretName string) string {
	return projectID + "/" + secretName
}
