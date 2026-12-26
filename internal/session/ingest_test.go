package session

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"prison/internal/broker/control"
	"prison/internal/config"
	"prison/internal/isolator"
	"prison/internal/isolator/isolatortest"
	"prison/internal/state"
)

type fakeNetIPResolver struct {
	hosts map[string][]netip.Addr
	err   error
}

func (f fakeNetIPResolver) LookupNetIP(ctx context.Context,
	network, host string) ([]netip.Addr, error) {
	if f.err != nil {
		return nil, f.err
	}
	if addrs, ok := f.hosts[host]; ok {
		return addrs, nil
	}
	return nil, errors.New("no such host")
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type ingestExecCapture struct {
	fake   *isolatortest.Fake
	stdin  []byte
	stdout string
	stderr string
	status int
	err    error
}

func newIngestExecCapture(stdout, stderr string, status int, err error) *ingestExecCapture {
	capture := &ingestExecCapture{
		fake:   isolatortest.New(),
		stdout: stdout,
		stderr: stderr,
		status: status,
		err:    err,
	}
	capture.fake.OnExec = func(_ context.Context, spec isolator.ExecSpec) (int, error) {
		if spec.Stdin != nil {
			data, readErr := io.ReadAll(spec.Stdin)
			if readErr != nil {
				return 1, readErr
			}
			capture.stdin = data
		}
		if spec.Stdout != nil && capture.stdout != "" {
			_, _ = io.WriteString(spec.Stdout, capture.stdout)
		}
		if spec.Stderr != nil && capture.stderr != "" {
			_, _ = io.WriteString(spec.Stderr, capture.stderr)
		}
		return capture.status, capture.err
	}
	return capture
}

func (c *ingestExecCapture) lastSpec() isolator.ExecSpec {
	return c.fake.ExecSpecs[len(c.fake.ExecSpecs)-1]
}

type fakeEgressBroker struct {
	control.BrokerControl
	updates     []control.TempEgressUpdate
	unpublished []string
}

func (b *fakeEgressBroker) UpdateProjectEgress(ctx context.Context,
	projectID string, update control.TempEgressUpdate) (*control.ProjectEgress, error) {
	b.updates = append(b.updates, update)
	return &control.ProjectEgress{}, nil
}

func (b *fakeEgressBroker) Alive(ctx context.Context) bool {
	return true
}

func (b *fakeEgressBroker) Unpublish(ctx context.Context, box string) error {
	b.unpublished = append(b.unpublished, box)
	return nil
}

func TestValidateSourceURL(t *testing.T) {
	valid := []string{
		"https://example.com/repo",
		"http://example.com:8080/archive.tar.gz",
		"HTTPS://github.com/org/repo.git",
	}
	for _, raw := range valid {
		if _, err := validateSourceURL(raw); err != nil {
			t.Errorf("validateSourceURL(%q) = %v, want nil", raw, err)
		}
	}

	invalid := []struct {
		url  string
		want string
	}{
		{"file:///etc/passwd", "unsupported URL scheme"},
		{"ssh://git@github.com/org/repo.git", "unsupported URL scheme"},
		{"ftp://example.com/file.tar.gz", "unsupported URL scheme"},
		{"git://example.com/repo.git", "unsupported URL scheme"},
		{"https:///only-path", "has no host"},
		{"http://[fe80::1%25en0]/secret", "IPv6 zone"},
		{"https://user:pass@example.com/repo", "must not contain credentials"},
		{"https://example.com:99999/repo", "invalid port"},
	}
	for _, tc := range invalid {
		_, err := validateSourceURL(tc.url)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("validateSourceURL(%q) = %v, want substring %q",
				tc.url, err, tc.want)
		}
	}
}

func TestIsBlockedHostAddr(t *testing.T) {
	cases := []struct {
		addr          string
		allowLoopback bool
		wantBlocked   bool
	}{
		{"127.0.0.1", false, true},
		{"127.0.0.2", false, true},
		{"::1", false, true},
		{"::ffff:127.0.0.1", false, true},
		{"169.254.169.254", false, true},
		{"fe80::1", false, true},
		{"0.0.0.0", false, true},
		{"::", false, true},
		{"93.184.216.34", false, false},
		{"2001:db8::1", false, false},
		{"127.0.0.1", true, false},
		{"::1", true, false},
		{"169.254.169.254", true, true},
		{"fe80::1", true, true},
		{"0.0.0.0", true, true},
		{"::", true, true},
	}
	for _, tc := range cases {
		addr := netip.MustParseAddr(tc.addr)
		got := isBlockedHostAddr(addr, tc.allowLoopback)
		if got != tc.wantBlocked {
			t.Errorf("isBlockedHostAddr(%s, allowLoopback=%v) = %v, want %v",
				tc.addr, tc.allowLoopback, got, tc.wantBlocked)
		}
	}
	if !isBlockedHostAddr(netip.Addr{}, true) {
		t.Error("invalid addr was not blocked")
	}
}

func TestCheckURLHostAddressesAndSafeDialer(t *testing.T) {
	publicAddr := netip.MustParseAddr("93.184.216.34")
	loopbackAddr := netip.MustParseAddr("127.0.0.1")
	imdsAddr := netip.MustParseAddr("169.254.169.254")

	resolver := fakeNetIPResolver{
		hosts: map[string][]netip.Addr{
			"public.example": {publicAddr},
			"rebind.example": {publicAddr, loopbackAddr},
			"imds.example":   {imdsAddr},
		},
	}
	cfg := ingestHTTPConfig{Resolver: resolver}

	publicURL, _ := url.Parse("https://public.example/file.tar.gz")
	if err := checkURLHostAddresses(context.Background(), publicURL, cfg); err != nil {
		t.Fatalf("public host rejected: %v", err)
	}

	for _, raw := range []string{
		"http://127.0.0.1/secret",
		"http://[::1]/secret",
		"http://169.254.169.254/latest/meta-data",
		"https://rebind.example/file.tar.gz",
		"https://imds.example/file.tar.gz",
	} {
		parsed, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		err = checkURLHostAddresses(context.Background(), parsed, cfg)
		if !errors.Is(err, errRestrictedIngestHost) {
			t.Errorf("checkURLHostAddresses(%q) = %v, want restricted host error",
				raw, err)
		}
	}

	dial := safeDialContext(resolver, false)
	for _, target := range []string{
		"127.0.0.1:80",
		"[::1]:443",
		"169.254.169.254:80",
		"rebind.example:443",
		"imds.example:80",
	} {
		_, err := dial(context.Background(), "tcp", target)
		if !errors.Is(err, errRestrictedIngestHost) {
			t.Errorf("safeDialContext(%q) = %v, want restricted host error",
				target, err)
		}
	}
}

func TestSafeHTTPClientRedirects(t *testing.T) {
	t.Run("rejects restricted redirect", func(t *testing.T) {
		client, err := newSafeHTTPClient(ingestHTTPConfig{
			transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {"http://169.254.169.254/meta"}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			}),
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Get("https://example.com/start")
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		if !errors.Is(err, errRestrictedIngestHost) {
			t.Fatalf("redirect to IMDS = %v, want restricted host error", err)
		}
	})

	t.Run("rejects non-HTTP redirect scheme", func(t *testing.T) {
		client, err := newSafeHTTPClient(ingestHTTPConfig{
			transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {"file:///etc/passwd"}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			}),
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Get("https://example.com/start")
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		if err == nil || !strings.Contains(err.Error(), "unsupported URL scheme") {
			t.Fatalf("redirect to file:// = %v, want unsupported scheme error", err)
		}
	})

	t.Run("stops after max redirects", func(t *testing.T) {
		client, err := newSafeHTTPClient(ingestHTTPConfig{
			transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusFound,
					Header:     http.Header{"Location": {"https://example.com/loop"}},
					Body:       io.NopCloser(strings.NewReader("")),
					Request:    req,
				}, nil
			}),
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Get("https://example.com/loop")
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		if err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") {
			t.Fatalf("redirect loop = %v, want max redirects error", err)
		}
	})
}

func TestClassifyURL(t *testing.T) {
	publicResolver := fakeNetIPResolver{
		hosts: map[string][]netip.Addr{
			"old.example.com": {netip.MustParseAddr("93.184.216.34")},
			"git.example.com": {netip.MustParseAddr("93.184.216.35")},
			"cdn.example.com": {netip.MustParseAddr("93.184.216.36")},
		},
	}

	t.Run("archive extension skips Git probe", func(t *testing.T) {
		called := false
		cfg := ingestHTTPConfig{
			Resolver: publicResolver,
			transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				called = true
				return nil, errors.New("unexpected network call")
			}),
		}
		got, err := classifyURL(context.Background(),
			"https://cdn.example.com/releases/tool-1.0.tar.gz", false, cfg)
		if err != nil {
			t.Fatalf("classifyURL = %v", err)
		}
		if got.Kind != SourceKindDownload || called {
			t.Fatalf("got=%+v called=%v, want download with no probe", got, called)
		}
	})

	t.Run("query string skips Git probe", func(t *testing.T) {
		called := false
		cfg := ingestHTTPConfig{
			Resolver: publicResolver,
			transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				called = true
				return nil, errors.New("unexpected network call")
			}),
		}
		got, err := classifyURL(context.Background(),
			"https://cdn.example.com/download?token=abc", false, cfg)
		if err != nil {
			t.Fatalf("classifyURL = %v", err)
		}
		if got.Kind != SourceKindDownload || called {
			t.Fatalf("got=%+v called=%v, want download with no probe", got, called)
		}
	})

	t.Run("force download skips Git probe", func(t *testing.T) {
		called := false
		cfg := ingestHTTPConfig{
			Resolver: publicResolver,
			transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				called = true
				return nil, errors.New("unexpected network call")
			}),
		}
		got, err := classifyURL(context.Background(),
			"https://git.example.com/org/repo", true, cfg)
		if err != nil {
			t.Fatalf("classifyURL = %v", err)
		}
		if got.Kind != SourceKindDownload || called {
			t.Fatalf("got=%+v called=%v, want download with no probe", got, called)
		}
	})

	t.Run("Smart HTTP Git with redirect records both hosts", func(t *testing.T) {
		cfg := ingestHTTPConfig{
			Resolver: publicResolver,
			transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host == "old.example.com" {
					return &http.Response{
						StatusCode: http.StatusMovedPermanently,
						Header: http.Header{
							"Location": {"https://git.example.com:8443/org/repo/info/refs?service=git-upload-pack"},
						},
						Body:    io.NopCloser(strings.NewReader("")),
						Request: req,
					}, nil
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header: http.Header{
						"Content-Type": {"application/x-git-upload-pack-advertisement; charset=utf-8"},
					},
					Body:    io.NopCloser(strings.NewReader("001e# service=git-upload-pack\n0000")),
					Request: req,
				}, nil
			}),
		}
		got, err := classifyURL(context.Background(),
			"https://old.example.com/org/repo", false, cfg)
		if err != nil {
			t.Fatalf("classifyURL = %v", err)
		}
		if got.Kind != SourceKindGit {
			t.Fatalf("Kind = %q, want git", got.Kind)
		}
		wantHosts := []string{"old.example.com", "git.example.com:8443"}
		if !slices.Equal(got.GitEgressPatterns, wantHosts) {
			t.Fatalf("GitEgressPatterns = %v, want %v",
				got.GitEgressPatterns, wantHosts)
		}
	})

	t.Run("dumb HTTP .git HEAD fallback isolates redirect hosts", func(t *testing.T) {
		cfg := ingestHTTPConfig{
			Resolver: publicResolver,
			transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if strings.HasSuffix(req.URL.Path, "/info/refs") &&
					req.URL.Host == "git.example.com" {
					return &http.Response{
						StatusCode: http.StatusFound,
						Header: http.Header{
							"Location": {"https://cdn.example.com/404"},
						},
						Body:    io.NopCloser(strings.NewReader("")),
						Request: req,
					}, nil
				}
				if req.URL.Host == "cdn.example.com" {
					return &http.Response{
						StatusCode: http.StatusNotFound,
						Header:     http.Header{},
						Body:       io.NopCloser(strings.NewReader("not found")),
						Request:    req,
					}, nil
				}
				if strings.HasSuffix(req.URL.Path, "/HEAD") {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"text/plain"}},
						Body:       io.NopCloser(strings.NewReader("ref: refs/heads/main\n")),
						Request:    req,
					}, nil
				}
				return nil, errors.New("unexpected path: " + req.URL.Path)
			}),
		}
		got, err := classifyURL(context.Background(),
			"https://git.example.com/org/repo.git", false, cfg)
		if err != nil {
			t.Fatalf("classifyURL = %v", err)
		}
		if got.Kind != SourceKindGit {
			t.Fatalf("Kind = %q, want git", got.Kind)
		}
		wantHosts := []string{"git.example.com"}
		if !slices.Equal(got.GitEgressPatterns, wantHosts) {
			t.Fatalf("GitEgressPatterns = %v, want %v",
				got.GitEgressPatterns, wantHosts)
		}
	})

	t.Run("extensionless endpoint and scripts fall back to download", func(t *testing.T) {
		cfg := ingestHTTPConfig{
			Resolver: publicResolver,
			transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader("404")),
					Request:    req,
				}, nil
			}),
		}
		for _, raw := range []string{
			"https://cdn.example.com/download",
			"https://cdn.example.com/install.sh",
			"https://cdn.example.com/script.py",
		} {
			got, err := classifyURL(context.Background(), raw, false, cfg)
			if err != nil {
				t.Fatalf("classifyURL(%q) = %v", raw, err)
			}
			if got.Kind != SourceKindDownload {
				t.Errorf("classifyURL(%q) = %q, want download", raw, got.Kind)
			}
		}
	})

	t.Run("Git repo ending in .py classifies as Git", func(t *testing.T) {
		cfg := ingestHTTPConfig{
			Resolver: publicResolver,
			transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header: http.Header{
						"Content-Type": {"application/x-git-upload-pack-advertisement"},
					},
					Body:    io.NopCloser(strings.NewReader("001e# service=git-upload-pack\n0000")),
					Request: req,
				}, nil
			}),
		}
		got, err := classifyURL(context.Background(),
			"https://git.example.com/org/discord.py", false, cfg)
		if err != nil {
			t.Fatalf("classifyURL = %v", err)
		}
		if got.Kind != SourceKindGit {
			t.Fatalf("Kind = %q, want git", got.Kind)
		}
	})
}

func TestFilenameFromHTTPResponse(t *testing.T) {
	fallback, _ := url.Parse("https://example.com/fallback.bin")

	resp := &http.Response{
		Header: http.Header{
			"Content-Disposition": {`attachment; filename="../../evil.tar.gz"`},
		},
		Request: &http.Request{URL: fallback},
	}
	if got := filenameFromHTTPResponse(resp, fallback); got != "evil.tar.gz" {
		t.Fatalf("Content-Disposition filename = %q, want evil.tar.gz", got)
	}

	redirected, _ := url.Parse("https://cdn.example.com/assets/release-v2.zip?sig=1")
	resp = &http.Response{
		Header:  http.Header{},
		Request: &http.Request{URL: redirected},
	}
	if got := filenameFromHTTPResponse(resp, fallback); got != "release-v2.zip" {
		t.Fatalf("redirected filename = %q, want release-v2.zip", got)
	}

	bare, _ := url.Parse("https://example.com/")
	resp = &http.Response{
		Header:  http.Header{},
		Request: &http.Request{URL: bare},
	}
	if got := filenameFromHTTPResponse(resp, bare); got != "download" {
		t.Fatalf("bare filename = %q, want download", got)
	}
}

func TestDeriveSlugs(t *testing.T) {
	urlCases := map[string]string{
		"https://github.com/org/cool-repo.git":          "cool-repo",
		"https://github.com/org/cool-repo/":             "cool-repo",
		"https://example.com/releases/tool-v1.0.tar.gz": "tool-v1-0",
		"https://example.com/files/suspect.zip":         "suspect",
		"https://example.com/download":                  "download",
		"https://example.com/":                          "example-com",
	}
	for raw, want := range urlCases {
		if got := deriveSlugFromURL(raw); got != want {
			t.Errorf("deriveSlugFromURL(%q) = %q, want %q", raw, got, want)
		}
	}

	if got := deriveSlugFromPath("/tmp/archive-v2.tar.xz", false); got != "archive-v2" {
		t.Errorf("deriveSlugFromPath(file) = %q, want archive-v2", got)
	}
	if got := deriveSlugFromPath("/tmp/my.dir", true); got != "my-dir" {
		t.Errorf("deriveSlugFromPath(dir) = %q, want my-dir", got)
	}
}

func TestPrepareSourceFlagsAndLocalPaths(t *testing.T) {
	tempDir := t.TempDir()
	archivePath := filepath.Join(tempDir, "pkg-1.0.tar.gz")
	if err := os.WriteFile(archivePath, []byte("payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(tempDir, "sample-project")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	spec, err := PrepareSource(context.Background(), SourcePrepareOptions{
		Empty: true,
	})
	if err != nil || spec.Kind != SourceKindEmpty || spec.Slug != "sandbox" {
		t.Fatalf("PrepareSource(--empty) = %+v, %v", spec, err)
	}

	spec, err = PrepareSource(context.Background(), SourcePrepareOptions{
		Empty: true,
		Name:  "My Scratch",
	})
	if err != nil || spec.Slug != "my-scratch" {
		t.Fatalf("PrepareSource(--empty --name) = %+v, %v", spec, err)
	}

	spec, err = PrepareSource(context.Background(), SourcePrepareOptions{
		RawSource: archivePath,
	})
	if err != nil || spec.Kind != SourceKindLocalFile || spec.Slug != "pkg-1-0" || spec.Extract || spec.Unwrap {
		t.Fatalf("PrepareSource(local file default) = %+v, %v", spec, err)
	}

	spec, err = PrepareSource(context.Background(), SourcePrepareOptions{
		RawSource: archivePath,
		Extract:   true,
	})
	if err != nil || !spec.Extract || spec.Unwrap {
		t.Fatalf("PrepareSource(local file --extract) = %+v, %v", spec, err)
	}

	spec, err = PrepareSource(context.Background(), SourcePrepareOptions{
		RawSource: archivePath,
		Unwrap:    true,
	})
	if err != nil || spec.Kind != SourceKindLocalFile || spec.Slug != "pkg-1-0" || !spec.Extract || !spec.Unwrap {
		t.Fatalf("PrepareSource(local file --unwrap) = %+v, %v", spec, err)
	}

	spec, err = PrepareSource(context.Background(), SourcePrepareOptions{
		RawSource: subDir,
	})
	if err != nil || spec.Kind != SourceKindLocalDir || spec.Slug != "sample-project" {
		t.Fatalf("PrepareSource(local dir) = %+v, %v", spec, err)
	}

	// Plain `prison up` or `prison up --clone` returns nil spec.
	spec, err = PrepareSource(context.Background(), SourcePrepareOptions{
		Clone: true,
	})
	if err != nil || spec != nil {
		t.Fatalf("PrepareSource(--clone) = %+v, %v; want nil, nil", spec, err)
	}

	badCases := []struct {
		name string
		opts SourcePrepareOptions
		want string
	}{
		{"empty and source", SourcePrepareOptions{Empty: true, RawSource: archivePath}, "`--empty`"},
		{"empty and clone", SourcePrepareOptions{Empty: true, Clone: true}, "`--clone`"},
		{"clone and source", SourcePrepareOptions{Clone: true, RawSource: archivePath}, "`--clone`"},
		{"download and recurse", SourcePrepareOptions{RawSource: "https://example.com/a", ForceDownload: true, RecurseSubmodules: true}, "`--download`"},
		{"name without source", SourcePrepareOptions{Name: "foo"}, "`--name`"},
		{"blank sanitized name", SourcePrepareOptions{Empty: true, Name: "---"}, "letter or digit"},
		{"extract with empty", SourcePrepareOptions{Empty: true, Extract: true}, "`--extract`"},
		{"unwrap with local dir", SourcePrepareOptions{RawSource: subDir, Unwrap: true}, "`--unwrap`"},
		{"extract with local dir", SourcePrepareOptions{RawSource: subDir, Extract: true}, "`--extract`"},
		{"download with local file", SourcePrepareOptions{RawSource: archivePath, ForceDownload: true}, "`--download`"},
		{"recurse with local file", SourcePrepareOptions{RawSource: archivePath, RecurseSubmodules: true}, "`--recurse-submodules`"},
		{"scp git url", SourcePrepareOptions{RawSource: "git@github.com:org/repo.git"}, "does not support SSH Git URLs"},
		{"file scheme", SourcePrepareOptions{RawSource: "file:///etc/passwd"}, "unsupported URL scheme"},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := PrepareSource(context.Background(), tc.opts)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("PrepareSource(%s) = %v, want substring %q",
					tc.name, err, tc.want)
			}
		})
	}
}

func TestStreamDirectoryTarSecurityAndShadow(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../main.go", filepath.Join(dir, "bin", "safe-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(dir, "abs-escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../secret", filepath.Join(dir, "bin", "rel-escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "node_modules", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "node_modules", "pkg", "index.js"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "web", "dist"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "web", "dist", "bundle.js"), []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe.fifo"), 0o600); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	var warnings []string
	err := streamDirectoryTar(context.Background(), dir,
		[]string{"node_modules", "web/dist"},
		func(format string, args ...any) {
			warnings = append(warnings, format)
		}, &buf)
	if err != nil {
		t.Fatalf("streamDirectoryTar = %v", err)
	}
	if len(warnings) != 2 {
		t.Fatalf("warnings count = %d, want 2 (for abs and rel escaping symlinks)",
			len(warnings))
	}

	entries := map[string]tar.Header{}
	tr := tar.NewReader(&buf)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("tar.Next = %v", err)
		}
		entries[hdr.Name] = *hdr
	}

	if _, ok := entries["main.go"]; !ok {
		t.Error("missing main.go in tar stream")
	}
	if hdr, ok := entries["bin/safe-link"]; !ok || hdr.Typeflag != tar.TypeSymlink || hdr.Linkname != "../main.go" {
		t.Errorf("safe symlink entry = %+v, ok=%v", hdr, ok)
	}
	for _, forbidden := range []string{
		"abs-escape",
		"bin/rel-escape",
		"node_modules/",
		"node_modules/pkg/index.js",
		"web/dist/",
		"web/dist/bundle.js",
		"pipe.fifo",
	} {
		if _, exists := entries[forbidden]; exists {
			t.Errorf("tar stream unexpectedly included %q", forbidden)
		}
	}
}

func TestValidateLocalDirectorySourceRefusesRootAndHome(t *testing.T) {
	if _, err := validateLocalDirectorySource("/"); err == nil {
		t.Error("validateLocalDirectorySource(/) = nil, want error")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if _, err := validateLocalDirectorySource(home); err == nil {
			t.Errorf("validateLocalDirectorySource(%q) = nil, want error", home)
		}
	}
}

func TestIngestDownloadGitLocalFileAndLocalDir(t *testing.T) {
	t.Run("download streams HTTP response into prison-guest ingest", func(t *testing.T) {
		env := newTestEnvironment(t, nil)
		capture := newIngestExecCapture(
			`{"format":"tar.gz","entries":3,"bytes":42,"unwrapped":true}`, "", 0, nil)
		env.Isolator = capture.fake
		s := &Session{Environment: env, BoxName: "dl-1234567890ab.prison"}

		spec := &SourceSpec{
			Kind:     SourceKindDownload,
			Location: "https://cdn.example.com/get",
			Extract:  true,
			Unwrap:   true,
			httpConfig: &ingestHTTPConfig{
				transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header: http.Header{
							"Content-Disposition": {`attachment; filename="pkg.tar.gz"`},
						},
						Body:    io.NopCloser(strings.NewReader("archive-bytes")),
						Request: req,
					}, nil
				}),
			},
		}

		res, err := s.ingestWorkspace(context.Background(), spec)
		if err != nil {
			t.Fatalf("ingestWorkspace(download) = %v", err)
		}
		if res.Format != "tar.gz" || res.Entries != 3 || !res.Unwrapped {
			t.Fatalf("IngestResult = %+v", res)
		}
		if string(capture.stdin) != "archive-bytes" {
			t.Fatalf("stdin = %q, want archive-bytes", string(capture.stdin))
		}
		if !capture.lastSpec().Interactive {
			t.Fatal("execGuestIngest did not set Interactive=true for stdin stream")
		}
		wantCmd := []string{
			GuestBinary, "ingest", "--dir", WorkspaceDir,
			"--filename", "pkg.tar.gz", "--unwrap",
		}
		if !slices.Equal(capture.lastSpec().Command, wantCmd) {
			t.Fatalf("command = %v, want %v", capture.lastSpec().Command, wantCmd)
		}

		// Default download leaves Extract and Unwrap false, passing --no-extract.
		spec.Extract = false
		spec.Unwrap = false
		capture.stdout = `{"format":"file","entries":1,"bytes":13}`
		if _, err := s.ingestWorkspace(context.Background(), spec); err != nil {
			t.Fatalf("ingestWorkspace(download default) = %v", err)
		}
		wantDefaultCmd := []string{
			GuestBinary, "ingest", "--dir", WorkspaceDir,
			"--filename", "pkg.tar.gz", "--no-extract",
		}
		if !slices.Equal(capture.lastSpec().Command, wantDefaultCmd) {
			t.Fatalf("default download command = %v, want %v",
				capture.lastSpec().Command, wantDefaultCmd)
		}
	})

	t.Run("git clone uses hardened flags and temporary egress", func(t *testing.T) {
		env := newTestEnvironment(t, nil)
		capture := newIngestExecCapture("", "", 0, nil)
		broker := &fakeEgressBroker{}
		env.Isolator = capture.fake
		env.BrokerClient = broker

		project, err := env.Root.NewHostlessProject("repo")
		if err != nil {
			t.Fatal(err)
		}
		s := &Session{
			Environment: env,
			Project:     project,
			BoxName:     project.BoxName("prison"),
		}

		revoke, err := s.grantTempEgress(context.Background(), broker,
			[]string{"git.example.com"})
		if err != nil {
			t.Fatalf("grantTempEgress = %v", err)
		}
		res, err := s.ingestWorkspace(context.Background(), &SourceSpec{
			Kind:     SourceKindGit,
			Location: "https://git.example.com/org/repo",
		})
		revoke()
		revoke() // idempotent
		if err != nil {
			t.Fatalf("ingestWorkspace(git) = %v", err)
		}
		if res.Format != "git" {
			t.Fatalf("IngestResult = %+v, want git", res)
		}
		wantCmd := []string{
			"git",
			"-c", "protocol.file.allow=never",
			"-c", "core.hooksPath=/dev/null",
			"-c", "core.fsmonitor=false",
			"clone", "--no-recurse-submodules",
			"--", "https://git.example.com/org/repo", WorkspaceDir,
		}
		if !slices.Equal(capture.lastSpec().Command, wantCmd) {
			t.Fatalf("git command = %v, want %v", capture.lastSpec().Command, wantCmd)
		}
		if !slices.Contains(capture.lastSpec().Environment, "GIT_TERMINAL_PROMPT=0") {
			t.Fatalf("git env missing GIT_TERMINAL_PROMPT=0: %v", capture.lastSpec().Environment)
		}
		if len(broker.updates) != 2 ||
			!slices.Equal(broker.updates[0].Add, []string{"git.example.com"}) ||
			!slices.Equal(broker.updates[1].Remove, []string{"git.example.com"}) {
			t.Fatalf("broker temp egress updates = %+v", broker.updates)
		}
	})

	t.Run("local file streams raw bytes without host extraction", func(t *testing.T) {
		env := newTestEnvironment(t, nil)
		capture := newIngestExecCapture(`{"format":"file","entries":1,"bytes":11}`, "", 0, nil)
		env.Isolator = capture.fake
		s := &Session{Environment: env, BoxName: "local-1234567890ab.prison"}

		filePath := filepath.Join(t.TempDir(), "install.sh")
		if err := os.WriteFile(filePath, []byte("#!/bin/sh\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		res, err := s.ingestWorkspace(context.Background(), &SourceSpec{
			Kind:     SourceKindLocalFile,
			Location: filePath,
		})
		if err != nil {
			t.Fatalf("ingestWorkspace(local file) = %v", err)
		}
		if res.Format != "file" || string(capture.stdin) != "#!/bin/sh\n" {
			t.Fatalf("res=%+v stdin=%q", res, string(capture.stdin))
		}
		wantCmd := []string{
			GuestBinary, "ingest", "--dir", WorkspaceDir,
			"--filename", "install.sh", "--no-extract",
		}
		if !slices.Equal(capture.lastSpec().Command, wantCmd) {
			t.Fatalf("command = %v, want %v", capture.lastSpec().Command, wantCmd)
		}

		// With Extract enabled, `--no-extract` is omitted.
		if _, err := s.ingestWorkspace(context.Background(), &SourceSpec{
			Kind:     SourceKindLocalFile,
			Location: filePath,
			Extract:  true,
		}); err != nil {
			t.Fatalf("ingestWorkspace(local file extract) = %v", err)
		}
		wantExtractCmd := []string{
			GuestBinary, "ingest", "--dir", WorkspaceDir,
			"--filename", "install.sh",
		}
		if !slices.Equal(capture.lastSpec().Command, wantExtractCmd) {
			t.Fatalf("extract command = %v, want %v",
				capture.lastSpec().Command, wantExtractCmd)
		}
	})

	t.Run("local directory streams tar and skips trusted shadow paths", func(t *testing.T) {
		env := newTestEnvironment(t, nil)
		capture := newIngestExecCapture(`{"format":"tar","entries":1,"bytes":5}`, "", 0, nil)
		env.Isolator = capture.fake

		projectDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(projectDir, "keep.txt"), []byte("hello"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(projectDir, ".venv"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projectDir, ".venv", "skip.txt"), []byte("no"), 0o644); err != nil {
			t.Fatal(err)
		}
		s := &Session{
			Environment: env,
			Directory:   projectDir,
			BoxName:     "proj-1234567890ab.prison",
			Config: &config.Project{
				Box: config.ProjectBox{Shadow: []string{".venv"}},
			},
		}

		res, err := s.ingestWorkspace(context.Background(), &SourceSpec{
			Kind:     SourceKindLocalDir,
			Location: projectDir,
		})
		if err != nil {
			t.Fatalf("ingestWorkspace(local dir) = %v", err)
		}
		if res.Format != "tar" {
			t.Fatalf("res = %+v", res)
		}
		tr := tar.NewReader(bytes.NewReader(capture.stdin))
		var names []string
		for {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatalf("tar.Next = %v", err)
			}
			names = append(names, hdr.Name)
		}
		if !slices.Equal(names, []string{"keep.txt"}) {
			t.Fatalf("tar names = %v, want [keep.txt]", names)
		}
	})

	t.Run("local directory surfaces archive error over truncated exec error", func(t *testing.T) {
		env := newTestEnvironment(t, nil)
		capture := newIngestExecCapture("", "prison-guest: ingest: unexpected EOF", 1, nil)
		env.Isolator = capture.fake
		s := &Session{Environment: env, BoxName: "proj-1234567890ab.prison"}

		_, err := s.ingestWorkspace(context.Background(), &SourceSpec{
			Kind:     SourceKindLocalDir,
			Location: filepath.Join(t.TempDir(), "does-not-exist"),
		})
		if err == nil || !strings.Contains(err.Error(), "cannot archive") {
			t.Fatalf("ingestWorkspace(missing dir) = %v, want archive root error", err)
		}
	})
}

func TestPendingIngestSourceAndNewHostlessCleanup(t *testing.T) {
	env := newTestEnvironment(t, nil)
	fake := isolatortest.New()
	broker := &fakeEgressBroker{}
	env.Isolator = fake
	env.BrokerClient = broker

	opened, err := env.NewHostlessSession(&SourceSpec{
		Kind:    SourceKindDownload,
		Display: "https://example.com/pkg.zip",
		Slug:    "pkg",
	})
	if err != nil {
		t.Fatalf("NewHostlessSession = %v", err)
	}
	if !opened.IsHostlessProject() || opened.Record.Source != "https://example.com/pkg.zip" || opened.Record.Seeded {
		t.Fatalf("opened record = %+v", opened.Record)
	}

	// Already seeded record produces nil pending source.
	seededRecord := &state.ProjectRecord{
		WorkspaceMode: state.WorkspaceModeHostless,
		Seeded:        true,
		Created:       time.Now(),
	}
	if got := opened.pendingIngestSource(seededRecord, &SourceSpec{Kind: SourceKindDownload}); got != nil {
		t.Fatalf("pendingIngestSource(seeded) = %+v, want nil", got)
	}

	// Host-backed project in hostless mode gets local-dir source when unseeded.
	hostClone := &Session{
		Environment:       env,
		Directory:         "/tmp/project",
		ExplicitWorkspace: state.WorkspaceModeHostless,
		Record:            &state.ProjectRecord{Path: "/tmp/project"},
	}
	pending := hostClone.pendingIngestSource(hostClone.Record, nil)
	if pending == nil || pending.Kind != SourceKindLocalDir || pending.Location != "/tmp/project" {
		t.Fatalf("pendingIngestSource(host clone) = %+v", pending)
	}

	// CleanupFailedBox deletes VM and state directory.
	stateDir := opened.Project.Dir
	opened.CleanupFailedBox(context.Background())
	if !slices.Equal(fake.StoppedBoxes, []string{opened.BoxName}) ||
		!slices.Equal(fake.DeletedBoxes, []string{opened.BoxName}) ||
		!slices.Equal(broker.unpublished, []string{opened.BoxName}) {
		t.Fatalf("cleanup calls: stopped=%v deleted=%v unpublished=%v",
			fake.StoppedBoxes, fake.DeletedBoxes, broker.unpublished)
	}
	if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
		t.Fatalf("state dir still exists after CleanupFailedBox: err=%v", err)
	}
}
