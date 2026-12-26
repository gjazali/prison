// Package boxapi sends bounded HTTP requests to the broker from inside a box.
package boxapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"prison/internal/broker/protocol"
)

const (
	DefaultTimeout       = 60 * time.Second
	MaxAnswerBytes       = 4 * 1024 * 1024
	maxSignResponseBytes = 1 << 20
	maxErrorBodyBytes    = 64 * 1024
)

// Client stores no token because the tunnel adds the token to each broker
// connection.
type Client struct {
	baseURL    string
	httpClient *http.Client
}

type HostsResponse struct {
	Body        []byte
	Version     string
	NotModified bool
}

func New(timeout time.Duration) *Client {
	return &Client{
		baseURL:    "http://" + protocol.BrokerHost,
		httpClient: &http.Client{Timeout: timeout},
	}
}

func NewWithHTTPClient(baseURL string, httpClient *http.Client) *Client {
	return &Client{
		baseURL:    baseURL,
		httpClient: httpClient,
	}
}

func (c *Client) FetchBody(ctx context.Context, path string,
	maxBytes int64) ([]byte, error) {
	return c.do(ctx, http.MethodGet, path, nil, "", maxBytes)
}

func (c *Client) do(ctx context.Context, method, path string,
	requestBody []byte, contentType string, maxBytes int64) ([]byte, error) {
	var bodyReader io.Reader
	if requestBody != nil {
		bodyReader = bytes.NewReader(requestBody)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.baseURL+path,
		bodyReader)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	response, err := c.httpClient.Do(request)
	if err != nil {
		return nil, fmt.Errorf("cannot reach the broker: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return nil, brokerError(response)
	}
	return readBoundedBody(response.Body, maxBytes)
}

func (c *Client) FetchHosts(ctx context.Context, since string,
	wait time.Duration) (HostsResponse, error) {
	path := protocol.PathHosts
	if since != "" && wait > 0 {
		path = fmt.Sprintf("%s?since=%s&wait=%s",
			protocol.PathHosts, url.QueryEscape(since), wait.String())
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.baseURL+path, nil)
	if err != nil {
		return HostsResponse{}, err
	}
	response, err := c.httpClient.Do(request)
	if err != nil {
		return HostsResponse{}, err
	}
	defer response.Body.Close()
	version := strings.TrimSpace(
		response.Header.Get(protocol.HeaderHostsVersion))
	if response.StatusCode == http.StatusNotModified {
		_, _ = io.Copy(io.Discard,
			io.LimitReader(response.Body, maxErrorBodyBytes))
		return HostsResponse{Version: version, NotModified: true}, nil
	}
	if response.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard,
			io.LimitReader(response.Body, maxErrorBodyBytes))
		return HostsResponse{}, fmt.Errorf("GET %s: %s",
			protocol.PathHosts, response.Status)
	}
	body, err := readBoundedBody(response.Body, MaxAnswerBytes)
	if err != nil {
		return HostsResponse{}, fmt.Errorf("GET %s: %w",
			protocol.PathHosts, err)
	}
	return HostsResponse{Body: body, Version: version}, nil
}

func (c *Client) Sign(ctx context.Context, secret string, data []byte,
	namespace string) (string, error) {
	body, err := json.Marshal(protocol.SignRequest{
		Secret:    secret,
		Data:      base64.StdEncoding.EncodeToString(data),
		Namespace: namespace,
	})
	if err != nil {
		return "", err
	}
	raw, err := c.do(ctx, http.MethodPost, protocol.PathSign, body,
		"application/json", maxSignResponseBytes)
	if err != nil {
		return "", err
	}
	var answer protocol.SignResponse
	if err := json.Unmarshal(raw, &answer); err != nil {
		return "", fmt.Errorf("cannot read the signature: %w", err)
	}
	if answer.Signature == "" {
		return "", errors.New("the broker sent no signature")
	}
	return answer.Signature, nil
}

func (c *Client) Keys(ctx context.Context) ([]protocol.KeyDescription, error) {
	raw, err := c.FetchBody(ctx, protocol.PathKeys, maxSignResponseBytes)
	if err != nil {
		return nil, err
	}
	var answer protocol.KeysResponse
	if err := json.Unmarshal(raw, &answer); err != nil {
		return nil, fmt.Errorf("cannot read the key list: %w", err)
	}
	return answer.Keys, nil
}

func readBoundedBody(body io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response exceeds %d bytes", limit)
	}
	return data, nil
}

func brokerError(response *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(response.Body, maxErrorBodyBytes))
	var envelope struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &envelope) == nil &&
		envelope.Error.Message != "" {
		return errors.New(envelope.Error.Message)
	}
	return fmt.Errorf("the broker returned %s", response.Status)
}
