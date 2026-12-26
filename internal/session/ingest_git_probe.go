package session

import (
	"context"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"prison/internal/policy"
)

const (
	ingestProbeTimeout   = 20 * time.Second
	ingestProbeReadLimit = 4096
	ingestHeadReadLimit  = 256
)

func runGitProbe(ctx context.Context, cfg ingestHTTPConfig, parsed *url.URL,
	probe func(context.Context, *http.Client, *url.URL) (bool, error),
) ([]string, bool, error) {
	var visitedMu sync.Mutex
	var visitedHosts []string
	recordHost := func(u *url.URL) {
		pattern, err := egressPatternForURL(u)
		if err != nil {
			return
		}
		visitedMu.Lock()
		defer visitedMu.Unlock()
		if !slices.Contains(visitedHosts, pattern) {
			visitedHosts = append(visitedHosts, pattern)
		}
	}
	recordHost(parsed)

	client, err := newSafeHTTPClient(cfg, recordHost)
	if err != nil {
		return nil, false, err
	}
	defer client.CloseIdleConnections()

	matched, err := probe(ctx, client, parsed)
	if err != nil || !matched {
		return nil, false, err
	}
	visitedMu.Lock()
	hosts := append([]string(nil), visitedHosts...)
	visitedMu.Unlock()
	return hosts, true, nil
}

func probeSmartGitHTTP(ctx context.Context, client *http.Client,
	base *url.URL) (bool, error) {
	probeURL := *base
	probeURL.Path = strings.TrimRight(base.Path, "/") + "/info/refs"
	probeURL.RawPath = ""
	probeURL.RawQuery = "service=git-upload-pack"
	probeURL.Fragment = ""

	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		probeURL.String(), nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", "prison")
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, ingestProbeReadLimit))
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != http.StatusOK {
		return false, nil
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return false, nil
	}
	return strings.EqualFold(mediaType,
		"application/x-git-upload-pack-advertisement"), nil
}

func probeDumbGitHead(ctx context.Context, client *http.Client,
	base *url.URL) (bool, error) {
	headURL := *base
	headURL.Path = strings.TrimRight(base.Path, "/") + "/HEAD"
	headURL.RawPath = ""
	headURL.RawQuery = ""
	headURL.Fragment = ""

	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		headURL.String(), nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("User-Agent", "prison")
	resp, err := client.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, ingestHeadReadLimit))
		return false, nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, ingestHeadReadLimit))
	if err != nil {
		return false, err
	}
	text := strings.TrimSpace(string(body))
	return strings.HasPrefix(text, "ref: ") || isGitObjectID(text), nil
}

func isGitObjectID(text string) bool {
	if len(text) != 40 && len(text) != 64 {
		return false
	}
	for i := 0; i < len(text); i++ {
		c := text[i]
		isHex := (c >= '0' && c <= '9') ||
			(c >= 'a' && c <= 'f') ||
			(c >= 'A' && c <= 'F')
		if !isHex {
			return false
		}
	}
	return true
}

func egressPatternForURL(u *url.URL) (string, error) {
	pattern, err := policy.PatternForURL(u)
	if err != nil {
		return "", err
	}
	return pattern.String(), nil
}
