package broker

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"prison/internal/broker/brokerlog"
	"prison/internal/broker/protocol"
	"prison/internal/broker/signing"
	"prison/internal/vault"
)

func TestSignHMAC(t *testing.T) {
	h := newHarness(t, func(h *harness, options *Options) {
		h.createVault(&vault.Secret{
			Name: "hm", Mode: vault.ModeSign, Value: "the-key",
			Sign: &vault.SignSpec{Algorithm: vault.AlgorithmHMACSHA256, RateLimit: 3},
		})
		h.grant("hm")
	})
	h.unlock()
	api := h.tunnelClient(protocol.BrokerHost)
	post := func(body string) *http.Response {
		t.Helper()
		response, err := api.Post("http://x"+protocol.PathSign, "application/json",
			strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	message := []byte("sign me please")
	encoded := base64.StdEncoding.EncodeToString(message)

	response := post(`{"secret":"hm","data":"` + encoded + `"}`)
	defer response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("status %d: %s", response.StatusCode, errorMessage(t, response))
	}
	var answer struct {
		Secret, Algorithm, Signature string
	}
	if err := json.NewDecoder(response.Body).Decode(&answer); err != nil {
		t.Fatal(err)
	}
	want := base64.StdEncoding.EncodeToString(signing.HMACSHA256([]byte("the-key"), message))
	if answer.Signature != want || answer.Algorithm != "hmac-sha256" || answer.Secret != "hm" {
		t.Fatalf("answer = %+v", answer)
	}

	expectPostRefusal := func(body string, status int, message string) {
		t.Helper()
		resp := post(body)
		defer resp.Body.Close()
		expectRefusal(t, resp, status, message)
	}
	expectPostRefusal(`not json`, http.StatusBadRequest,
		"the request body is not JSON")
	expectPostRefusal(`[1]`, http.StatusBadRequest,
		"the request body is not an object")
	expectPostRefusal(`null`, http.StatusBadRequest,
		"the request body is not an object")
	expectPostRefusal(`{"secret":"hm","data":123}`, http.StatusBadRequest,
		`"data" must be base64 of the bytes to sign`)
	expectPostRefusal(`{"secret":"hm","data":""} extra`, http.StatusBadRequest,
		"the request body is not JSON")
	expectPostRefusal(`{"secret":"hm","data":"%%%"}`, http.StatusBadRequest,
		`"data" must be base64 of the bytes to sign`)
	expectPostRefusal(`{"secret":"nope","data":""}`, http.StatusNotFound,
		`no signing secret "nope" for this project`)
	post(`{"secret":"hm","data":""}`).Body.Close()
	post(`{"secret":"hm","data":""}`).Body.Close()
	expectPostRefusal(`{"secret":"hm","data":""}`, http.StatusTooManyRequests,
		"the hm secret allows 3 signatures a minute")
	entry := h.waitForEntry(brokerlog.KindSign, func(entry brokerlog.Entry) bool {
		return entry.Status == 200
	})
	if entry.Secret != "hm" || entry.Project != h.project.ID {
		t.Fatalf("entry = %+v", entry)
	}
}

func TestDecodeSignRequestEdgeCases(t *testing.T) {
	dataErr := `"data" must be base64 of the bytes to sign`
	cases := []struct {
		name    string
		body    string
		wantErr string
	}{
		{"valid", `{"secret":"hm","data":"aGk="}`, ""},
		{"empty", "", "the request body is not JSON"},
		{"syntax", `{"secret":`, "the request body is not JSON"},
		{"array", `[1,2]`, "the request body is not an object"},
		{"number", `42`, "the request body is not an object"},
		{"null", `null`, "the request body is not an object"},
		{"null-trailing", `null extra`, "the request body is not JSON"},
		{"second-object", `{}{}`, "the request body is not JSON"},
		{"bad-data-type", `{"secret":"hm","data":99}`, dataErr},
		{"bad-secret-type", `{"secret":99,"data":""}`, "the request body is not JSON"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			body := io.NopCloser(strings.NewReader(tc.body))
			req, msg := decodeSignRequest(rec, body)
			if msg != tc.wantErr {
				t.Fatalf("decodeSignRequest(%q) err = %q, want %q",
					tc.body, msg, tc.wantErr)
			}
			if tc.wantErr == "" &&
				(req == nil || req.Secret != "hm" || req.Data != "aGk=") {
				t.Fatalf("decodeSignRequest(%q) = %+v", tc.body, req)
			}
		})
	}

	trailingErrReader := io.MultiReader(
		strings.NewReader(`{"secret":"hm","data":"aGk="}`),
		errorReader{err: errors.New("connection reset")},
	)
	if _, msg := decodeSignRequest(
		httptest.NewRecorder(), io.NopCloser(trailingErrReader),
	); !strings.Contains(msg, "cannot read the request body: connection reset") {
		t.Fatalf("trailing read error = %q", msg)
	}
}

type errorReader struct {
	err error
}

func (r errorReader) Read([]byte) (int, error) {
	return 0, r.err
}

func TestKeysWithoutAgent(t *testing.T) {
	fingerprint := "SHA256:" + strings.Repeat("A", 43)
	h := newHarness(t, func(h *harness, options *Options) {
		options.SSHAuthSocket = ""
		h.createVault(&vault.Secret{
			Name: "commit", Mode: vault.ModeSign,
			Sign: &vault.SignSpec{Algorithm: vault.AlgorithmSSHAgent,
				Fingerprint: fingerprint, Namespace: "git"},
		})
		h.grant("commit")
	})
	h.unlock()
	api := h.tunnelClient(protocol.BrokerHost)
	response, err := api.Get("http://x" + protocol.PathKeys)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	var listed struct {
		Keys []struct {
			Secret      string  `json:"secret"`
			Algorithm   string  `json:"algorithm"`
			Fingerprint string  `json:"fingerprint"`
			Namespace   string  `json:"namespace"`
			PublicKey   *string `json:"public_key"`
			Available   bool    `json:"available"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(body, &listed); err != nil {
		t.Fatalf("keys body %q: %v", body, err)
	}
	if len(listed.Keys) != 1 || listed.Keys[0].Secret != "commit" ||
		listed.Keys[0].Algorithm != "ssh-agent" || listed.Keys[0].Fingerprint != fingerprint ||
		listed.Keys[0].PublicKey != nil || listed.Keys[0].Available {
		t.Fatalf("keys = %s", body)
	}
	if !bytes.Contains(body, []byte(`"public_key":null`)) {
		t.Fatalf("public_key is not null in %s", body)
	}
	response, err = api.Post("http://x"+protocol.PathSign, "application/json",
		strings.NewReader(`{"secret":"commit","data":"aGk="}`))
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d", response.StatusCode)
	}
	if message := errorMessage(t, response); !strings.Contains(message, "SSH_AUTH_SOCK") {
		t.Fatalf("message = %q", message)
	}
	response, err = api.Post("http://x"+protocol.PathSign, "application/json",
		strings.NewReader(`{"secret":"commit","data":"aGk=","namespace":"file"}`))
	if err != nil {
		t.Fatal(err)
	}
	expectRefusal(t, response, http.StatusForbidden,
		`the commit secret signs only in the "git" namespace`)
	response, _ = api.Get("http://x/v1/nothing")
	expectRefusal(t, response, http.StatusNotFound, unknownPathMessage)
}
