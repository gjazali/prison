package vault

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const testPassphrase = "correct horse battery staple"

func newTestVault(t *testing.T) (*Vault, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "secrets.vault")
	vault, err := Create(path, testPassphrase)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	return vault, path
}

func routeSecret(name string) *Secret {
	return &Secret{
		Name:  name,
		Mode:  ModeRoute,
		Value: "sk-" + name,
		Route: &RouteSpec{
			Upstream:   "api.example.com",
			PathPrefix: "/v1",
			Header:     "Authorization",
			Prefix:     "Bearer ",
			Methods:    []string{"post", "GET", "post"},
			RateLimit:  10,
		},
	}
}

func exposeSecret(name string) *Secret {
	variable := "EXPOSED_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))
	return &Secret{
		Name:   name,
		Mode:   ModeExpose,
		Value:  "value-" + name,
		Expose: &ExposeSpec{Variable: variable},
	}
}

func readContainerFile(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	return parsed
}

func writeContainerFile(t *testing.T, path string, parsed map[string]any) {
	t.Helper()
	raw, err := json.MarshalIndent(parsed, "", "  ")
	if err != nil {
		t.Fatalf("MarshalIndent: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

func TestCreateRefusals(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.vault")
	if _, err := Create(path, ""); err == nil {
		t.Fatal("Create(\"\") = nil, want an error")
	}
	if Exists(path) {
		t.Fatal("Exists = true, want false")
	}
	if _, err := Create(path, testPassphrase); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !Exists(path) {
		t.Fatal("Exists = false, want true")
	}
	if _, err := Create(path, testPassphrase); err == nil {
		t.Fatal("Create = nil, want an error")
	}
}

func TestRoundTrip(t *testing.T) {
	vault, path := newTestVault(t)
	if replaced, err := vault.PutSecret(routeSecret("openai")); err != nil {
		t.Fatalf("PutSecret: %v", err)
	} else if replaced {
		t.Fatal("PutSecret = true, want false")
	}
	if _, err := vault.PutSecret(exposeSecret("alpha")); err != nil {
		t.Fatalf("PutSecret: %v", err)
	}
	if replaced, err := vault.PutSecret(routeSecret("openai")); err != nil {
		t.Fatalf("PutSecret again: %v", err)
	} else if !replaced {
		t.Fatal("PutSecret = false, want true")
	}
	authority := &Authority{KeyPEM: "key", CertificatePEM: "certificate"}
	if err := vault.SetAuthority("api.example.com", authority); err != nil {
		t.Fatalf("SetAuthority: %v", err)
	}

	reopened, err := Open(path, testPassphrase)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	secrets, err := reopened.Secrets()
	if err != nil {
		t.Fatalf("Secrets: %v", err)
	}
	if len(secrets) != 2 || secrets[0].Name != "alpha" ||
		secrets[1].Name != "openai" {
		t.Fatalf("Secrets = %v, want alpha, openai", secrets)
	}
	openai, found, err := reopened.Secret("openai")
	if err != nil || !found {
		t.Fatalf("Secret(openai) = %v, %v, want true, nil", found, err)
	}
	if openai.Value != "sk-openai" || openai.Route == nil ||
		strings.Join(openai.Route.Methods, ",") != "GET,POST" ||
		openai.Created.IsZero() {
		t.Fatalf("Secret(openai) = %+v, want the stored route", openai)
	}
	openai.Route.Methods[0] = "DELETE"
	again, _, err := reopened.Secret("openai")
	if err != nil {
		t.Fatalf("Secret(openai): %v", err)
	}
	if again.Route.Methods[0] != "GET" {
		t.Fatalf("Methods[0] = %q, want GET", again.Route.Methods[0])
	}
	stored, found, err := reopened.Authority("api.example.com")
	if err != nil || !found || stored.KeyPEM != "key" || stored.Created.IsZero() {
		t.Fatalf("Authority = %+v, %v, %v, want the stored key", stored, found, err)
	}
	if _, found, err := reopened.Authority("other.example.com"); err != nil || found {
		t.Fatalf("Authority(other.example.com) = %v, %v, want false, nil", found, err)
	}

	if deleted, err := reopened.DeleteSecret("alpha"); err != nil || !deleted {
		t.Fatalf("DeleteSecret = %v, %v, want true, nil", deleted, err)
	}
	if deleted, err := reopened.DeleteSecret("alpha"); err != nil || deleted {
		t.Fatalf("DeleteSecret = %v, %v, want false, nil", deleted, err)
	}
	if _, found, err := reopened.Secret("alpha"); err != nil || found {
		t.Fatalf("Secret(alpha) = %v, %v, want false, nil", found, err)
	}

	parsed := readContainerFile(t, path)
	if parsed["version"] != float64(2) {
		t.Errorf("version = %v, want 2", parsed["version"])
	}
	kdf, _ := parsed["kdf"].(map[string]any)
	if kdf["name"] != "argon2id" || kdf["time"] != float64(3) ||
		kdf["memory_kib"] != float64(65536) || kdf["threads"] != float64(1) {
		t.Errorf("kdf = %v, want argon2id, 3, 65536, 1", kdf)
	}
	for _, field := range []string{"salt", "nonce", "ciphertext"} {
		if text, _ := parsed[field].(string); text == "" {
			t.Errorf("%s = \"\", want a value", field)
		}
	}
	raw, _ := os.ReadFile(path)
	if !strings.HasPrefix(string(raw), "{\n  \"version\": 2,") {
		t.Errorf("file = %q, want two-space indent", raw[:24])
	}
}

func TestFileMode(t *testing.T) {
	vault, path := newTestVault(t)
	if _, err := vault.PutSecret(exposeSecret("alpha")); err != nil {
		t.Fatalf("PutSecret: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o, want 600", info.Mode().Perm())
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 2 {
		t.Fatalf("ReadDir = %v, want the vault and its lock", entries)
	}
}

func TestSaltReusedNonceFresh(t *testing.T) {
	vault, path := newTestVault(t)
	before := readContainerFile(t, path)
	if _, err := vault.PutSecret(exposeSecret("alpha")); err != nil {
		t.Fatalf("PutSecret: %v", err)
	}
	after := readContainerFile(t, path)
	if before["salt"] != after["salt"] {
		t.Errorf("salt = %v, want %v", after["salt"], before["salt"])
	}
	if before["nonce"] == after["nonce"] {
		t.Error("nonce = previous nonce, want a new one")
	}
}

func TestWrongPassphrase(t *testing.T) {
	_, path := newTestVault(t)
	_, err := Open(path, "not it")
	if !errors.Is(err, ErrWrongPassphrase) {
		t.Fatalf("Open = %v, want ErrWrongPassphrase", err)
	}
	if err.Error() != "wrong passphrase or tampered vault" {
		t.Fatalf("Open = %q, want \"wrong passphrase or tampered vault\"",
			err.Error())
	}
}

func TestTampering(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(parsed map[string]any)
		wantErr error
		wantMsg string
	}{
		{
			name: "kdf time",
			mutate: func(parsed map[string]any) {
				parsed["kdf"].(map[string]any)["time"] = 1
			},
			wantErr: ErrWrongPassphrase,
		},
		{
			name: "salt",
			mutate: func(parsed map[string]any) {
				salt := []byte(parsed["salt"].(string))
				if salt[0] == 'A' {
					salt[0] = 'B'
				} else {
					salt[0] = 'A'
				}
				parsed["salt"] = string(salt)
			},
			wantErr: ErrWrongPassphrase,
		},
		{
			name: "ciphertext",
			mutate: func(parsed map[string]any) {
				text := []byte(parsed["ciphertext"].(string))
				if text[3] == 'A' {
					text[3] = 'B'
				} else {
					text[3] = 'A'
				}
				parsed["ciphertext"] = string(text)
			},
			wantErr: ErrWrongPassphrase,
		},
		{
			name: "version",
			mutate: func(parsed map[string]any) {
				parsed["version"] = 1
			},
			wantMsg: "is a version 1 vault",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, path := newTestVault(t)
			parsed := readContainerFile(t, path)
			c.mutate(parsed)
			writeContainerFile(t, path, parsed)
			_, err := Open(path, testPassphrase)
			if err == nil {
				t.Fatal("Open = nil, want an error")
			}
			if c.wantErr != nil && !errors.Is(err, c.wantErr) {
				t.Fatalf("Open = %v, want %v", err, c.wantErr)
			}
			if c.wantMsg != "" && !strings.Contains(err.Error(), c.wantMsg) {
				t.Fatalf("Open = %v, want %q", err, c.wantMsg)
			}
		})
	}
}

func TestReloadSeesExternalWrite(t *testing.T) {
	first, path := newTestVault(t)
	second, err := Open(path, testPassphrase)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, found, err := first.Secret("alpha"); err != nil || found {
		t.Fatalf("Secret(alpha) = %v, %v, want false, nil", found, err)
	}
	if _, err := second.PutSecret(exposeSecret("alpha")); err != nil {
		t.Fatalf("PutSecret: %v", err)
	}
	if _, found, err := first.Secret("alpha"); err != nil || !found {
		t.Fatalf("Secret(alpha) = %v, %v, want true, nil", found, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := first.Secrets(); err == nil {
		t.Fatal("Secrets() after Remove = nil error, want an error")
	}
}

func TestReloadDetectsSameSizeAndMtimeReplacement(t *testing.T) {
	first, path := newTestVault(t)
	if _, err := first.PutSecret(&Secret{
		Name:   "alpha",
		Mode:   ModeExpose,
		Value:  "aaaa1111",
		Expose: &ExposeSpec{Variable: "ALPHA"},
	}); err != nil {
		t.Fatalf("PutSecret: %v", err)
	}
	beforeInfo, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	second, err := Open(path, testPassphrase)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := second.PutSecret(&Secret{
		Name:   "alpha",
		Mode:   ModeExpose,
		Value:  "bbbb2222",
		Expose: &ExposeSpec{Variable: "ALPHA"},
	}); err != nil {
		t.Fatalf("second PutSecret: %v", err)
	}
	// Restore the old modification time so only the inode distinguishes the
	// atomically replaced file.
	if err := os.Chtimes(path, beforeInfo.ModTime(), beforeInfo.ModTime()); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}
	got, found, err := first.Secret("alpha")
	if err != nil || !found || got.Value != "bbbb2222" {
		t.Fatalf("Secret(alpha) = %+v, %v, %v, want bbbb2222", got, found, err)
	}
	if err := first.Reload(); err != nil {
		t.Fatalf("Reload: %v", err)
	}
}

func TestLock(t *testing.T) {
	vault, _ := newTestVault(t)
	vault.Lock()
	_, err := vault.PutSecret(exposeSecret("alpha"))
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("PutSecret = %v, want ErrLocked", err)
	}
	if _, found, err := vault.Secret("alpha"); found || !errors.Is(err, ErrLocked) {
		t.Fatalf("Secret(alpha) = %v, %v, want false, ErrLocked", found, err)
	}
}

func TestConcurrentReadersDuringExternalWrites(t *testing.T) {
	reader, path := newTestVault(t)
	writer, err := Open(path, testPassphrase)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	const writes = 20
	const readers = 8
	var group sync.WaitGroup
	stop := make(chan struct{})

	for index := 0; index < readers; index++ {
		group.Add(1)
		go func() {
			defer group.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_, _ = reader.Secrets()
				_, _, _ = reader.Secret("external-5")
				_, _, _ = reader.Authority("api.example.com")
			}
		}()
	}
	group.Add(1)
	go func() {
		defer group.Done()
		for index := 0; index < writes; index++ {
			name := "external-" + string(rune('a'+index%26))
			if _, err := writer.PutSecret(exposeSecret(name)); err != nil {
				t.Errorf("PutSecret: %v", err)
				return
			}
		}
	}()
	for index := 0; index < writes; index++ {
		if _, err := reader.PutSecret(exposeSecret("local")); err != nil {
			t.Fatalf("PutSecret: %v", err)
		}
	}
	close(stop)
	group.Wait()

	if _, found, err := reader.Secret("local"); err != nil || !found {
		t.Fatalf("Secret(local) = %v, %v, want true, nil", found, err)
	}
	if _, err := Open(path, testPassphrase); err != nil {
		t.Fatalf("Open: %v", err)
	}
}

func TestConcurrentWritersKeepAllChanges(t *testing.T) {
	first, path := newTestVault(t)
	second, err := Open(path, testPassphrase)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	const writes = 20
	var group sync.WaitGroup
	for _, writer := range []struct {
		vault  *Vault
		prefix string
	}{{first, "first-"}, {second, "second-"}} {
		group.Add(1)
		go func() {
			defer group.Done()
			for index := range writes {
				name := writer.prefix + string(rune('a'+index))
				if _, err := writer.vault.PutSecret(exposeSecret(name)); err != nil {
					t.Errorf("PutSecret: %v", err)
					return
				}
			}
		}()
	}
	group.Wait()

	secrets, err := first.Secrets()
	if err != nil {
		t.Fatalf("Secrets: %v", err)
	}
	if got := len(secrets); got != 2*writes {
		t.Fatalf("len(Secrets) = %d, want %d", got, 2*writes)
	}
}

func TestValidateSecret(t *testing.T) {
	cases := []struct {
		name   string
		secret *Secret
		fails  bool
	}{
		{name: "route ok", secret: routeSecret("openai")},
		{name: "expose ok", secret: exposeSecret("alpha")},
		{name: "sign hmac ok", secret: &Secret{
			Name: "hooks", Mode: ModeSign, Value: "k",
			Sign: &SignSpec{Algorithm: AlgorithmHMACSHA256}}},
		{name: "sign agent ok", secret: &Secret{
			Name: "git", Mode: ModeSign,
			Sign: &SignSpec{Algorithm: AlgorithmSSHAgent,
				Fingerprint: "SHA256:" + strings.Repeat("a", 43)}}},
		{name: "nil", secret: nil, fails: true},
		{name: "uppercase name", secret: mutate(routeSecret("Openai"), nil),
			fails: true},
		{name: "name starts with digit", secret: routeSecret("1x"),
			fails: true},
		{name: "name too long", secret: routeSecret(strings.Repeat("a", 33)),
			fails: true},
		{name: "reserved name", secret: routeSecret("prison"), fails: true},
		{name: "unknown mode", secret: mutate(routeSecret("x"),
			func(s *Secret) { s.Mode = "other" }), fails: true},
		{name: "spec missing", secret: mutate(routeSecret("x"),
			func(s *Secret) { s.Route = nil }), fails: true},
		{name: "extra spec", secret: mutate(routeSecret("x"),
			func(s *Secret) { s.Expose = &ExposeSpec{Variable: "A"} }),
			fails: true},
		{name: "route no upstream", secret: mutate(routeSecret("x"),
			func(s *Secret) { s.Route.Upstream = "" }), fails: true},
		{name: "route upstream scheme", secret: mutate(routeSecret("x"),
			func(s *Secret) { s.Route.Upstream = "https://api.example.com" }),
			fails: true},
		{name: "route upstream path", secret: mutate(routeSecret("x"),
			func(s *Secret) { s.Route.Upstream = "api.example.com/v1" }),
			fails: true},
		{name: "route upstream bad port", secret: mutate(routeSecret("x"),
			func(s *Secret) { s.Route.Upstream = "api.example.com:x" }),
			fails: true},
		{name: "route prefix", secret: mutate(routeSecret("x"),
			func(s *Secret) { s.Route.PathPrefix = "v1" }), fails: true},
		{name: "route no header", secret: mutate(routeSecret("x"),
			func(s *Secret) { s.Route.Header = "" }), fails: true},
		{name: "route bad base url variable", secret: mutate(routeSecret("x"),
			func(s *Secret) { s.Route.BaseURLVariable = "1X" }), fails: true},
		{name: "route bad token variable", secret: mutate(routeSecret("x"),
			func(s *Secret) {
				s.Route.TokenVariable = "1X"
				s.Route.TokenPlaceholder = "fake"
			}), fails: true},
		{name: "route token variable without placeholder", secret: mutate(routeSecret("x"),
			func(s *Secret) { s.Route.TokenVariable = "API_KEY" }), fails: true},
		{name: "route token placeholder without variable", secret: mutate(routeSecret("x"),
			func(s *Secret) { s.Route.TokenPlaceholder = "fake" }), fails: true},
		{name: "route token placeholder with newline", secret: mutate(routeSecret("x"),
			func(s *Secret) {
				s.Route.TokenVariable = "API_KEY"
				s.Route.TokenPlaceholder = "fake\nkey"
			}), fails: true},
		{name: "route token variable with placeholder", secret: mutate(routeSecret("x"),
			func(s *Secret) {
				s.Route.TokenVariable = "API_KEY"
				s.Route.TokenPlaceholder = "sk_test_placeholder"
			}), fails: false},
		{name: "route bad method", secret: mutate(routeSecret("x"),
			func(s *Secret) { s.Route.Methods = []string{"GE T"} }),
			fails: true},
		{name: "route negative rate", secret: mutate(routeSecret("x"),
			func(s *Secret) { s.Route.RateLimit = -1 }), fails: true},
		{name: "route empty value", secret: mutate(routeSecret("x"),
			func(s *Secret) { s.Value = "" }), fails: true},
		{name: "sign bad algorithm", secret: &Secret{
			Name: "x", Mode: ModeSign, Value: "k",
			Sign: &SignSpec{Algorithm: "rsa"}}, fails: true},
		{name: "sign agent no fingerprint", secret: &Secret{
			Name: "x", Mode: ModeSign,
			Sign: &SignSpec{Algorithm: AlgorithmSSHAgent}}, fails: true},
		{name: "sign agent md5 fingerprint", secret: &Secret{
			Name: "x", Mode: ModeSign,
			Sign: &SignSpec{Algorithm: AlgorithmSSHAgent,
				Fingerprint: "MD5:aa:bb"}}, fails: true},
		{name: "sign agent with value", secret: &Secret{
			Name: "x", Mode: ModeSign, Value: "k",
			Sign: &SignSpec{Algorithm: AlgorithmSSHAgent,
				Fingerprint: "SHA256:" + strings.Repeat("a", 43)}},
			fails: true},
		{name: "sign hmac no value", secret: &Secret{
			Name: "x", Mode: ModeSign,
			Sign: &SignSpec{Algorithm: AlgorithmHMACSHA256}}, fails: true},
		{name: "sign negative rate", secret: &Secret{
			Name: "x", Mode: ModeSign, Value: "k",
			Sign: &SignSpec{Algorithm: AlgorithmHMACSHA256, RateLimit: -1}},
			fails: true},
		{name: "expose bad variable", secret: mutate(exposeSecret("x"),
			func(s *Secret) { s.Expose.Variable = "9X" }), fails: true},
		{name: "expose dash variable", secret: mutate(exposeSecret("x"),
			func(s *Secret) { s.Expose.Variable = "A-B" }), fails: true},
		{name: "expose newline", secret: mutate(exposeSecret("x"),
			func(s *Secret) { s.Value = "a\nb" }), fails: true},
		{name: "expose empty value", secret: mutate(exposeSecret("x"),
			func(s *Secret) { s.Value = "" }), fails: true},
	}
	for _, c := range cases {
		err := ValidateSecret(c.secret)
		if c.fails && err == nil {
			t.Errorf("%s: ValidateSecret = nil, want an error", c.name)
		}
		if !c.fails && err != nil {
			t.Errorf("%s: ValidateSecret = %v, want nil", c.name, err)
		}
	}

	normalized := routeSecret("x")
	normalized.Route.Upstream = "API.Example.COM.:443"
	if err := ValidateSecret(normalized); err != nil {
		t.Fatalf("ValidateSecret: %v", err)
	}
	if normalized.Route.Upstream != "api.example.com" {
		t.Errorf("upstream = %q, want api.example.com",
			normalized.Route.Upstream)
	}
	if strings.Join(normalized.Route.Methods, ",") != "GET,POST" {
		t.Errorf("methods = %v, want [GET POST]", normalized.Route.Methods)
	}
	normalized.Route.Upstream = "Api.Example.com:8443"
	normalized.Route.Methods = []string{" ", ""}
	if err := ValidateSecret(normalized); err != nil {
		t.Fatalf("ValidateSecret: %v", err)
	}
	if normalized.Route.Upstream != "api.example.com:8443" {
		t.Errorf("upstream = %q, want api.example.com:8443",
			normalized.Route.Upstream)
	}
	if normalized.Route.Methods != nil {
		t.Errorf("methods = %v, want nil", normalized.Route.Methods)
	}
	normalized.Route.Upstream = "[2001:db8::1]:443"
	if err := ValidateSecret(normalized); err != nil {
		t.Fatalf("ValidateSecret(ipv6 default port): %v", err)
	}
	if normalized.Route.Upstream != "[2001:db8::1]" {
		t.Errorf("upstream = %q, want [2001:db8::1]", normalized.Route.Upstream)
	}
	normalized.Route.Upstream = "[2001:db8::1]:8443"
	if err := ValidateSecret(normalized); err != nil {
		t.Fatalf("ValidateSecret(ipv6 custom port): %v", err)
	}
	if normalized.Route.Upstream != "[2001:db8::1]:8443" {
		t.Errorf("upstream = %q, want [2001:db8::1]:8443",
			normalized.Route.Upstream)
	}
}

func mutate(secret *Secret, change func(*Secret)) *Secret {
	if change != nil {
		change(secret)
	}
	return secret
}

func TestDigest(t *testing.T) {
	if Digest("") != "-" {
		t.Errorf("Digest(\"\") = %q, want -", Digest(""))
	}
	got := Digest("abc")
	want := "sha256:ba7816bf8f01"
	if got != want {
		t.Errorf("Digest(abc) = %q, want %q", got, want)
	}
}

func TestSplitUpstream(t *testing.T) {
	cases := []struct {
		in   string
		host string
		port int
	}{
		{in: "api.example.com", host: "api.example.com", port: 443},
		{in: "API.Example.COM.", host: "api.example.com", port: 443},
		{in: "api.example.com:8443", host: "api.example.com", port: 8443},
		{in: "Api.Example.com.:80", host: "api.example.com", port: 80},
		{in: "[2001:db8::1]", host: "2001:db8::1", port: 443},
		{in: "[2001:db8::1]:8443", host: "2001:db8::1", port: 8443},
		{in: "localhost:1", host: "localhost", port: 1},
		{in: "api.example.com:0", host: "api.example.com:0", port: 443},
		{in: "api.example.com:x", host: "api.example.com:x", port: 443},
	}
	for _, c := range cases {
		host, port := SplitUpstream(c.in)
		if host != c.host || port != c.port {
			t.Errorf("SplitUpstream(%q) = %q, %d, want %q, %d",
				c.in, host, port, c.host, c.port)
		}
	}
}

func TestPutSecretStampsCreated(t *testing.T) {
	vault, _ := newTestVault(t)
	given := exposeSecret("dated")
	given.Created = time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if _, err := vault.PutSecret(given); err != nil {
		t.Fatalf("PutSecret: %v", err)
	}
	stored, _, err := vault.Secret("dated")
	if err != nil {
		t.Fatalf("Secret(dated): %v", err)
	}
	if !stored.Created.Equal(given.Created) {
		t.Errorf("Created = %v, want %v", stored.Created, given.Created)
	}
	fresh := exposeSecret("fresh")
	if _, err := vault.PutSecret(fresh); err != nil {
		t.Fatalf("PutSecret: %v", err)
	}
	if fresh.Created.IsZero() {
		t.Error("Created = zero, want a time")
	}
}

func TestInmateCredentialsRoundTripAndDelete(t *testing.T) {
	v, path := newTestVault(t)

	replaced, err := v.PutInmateCredential(&InmateCredential{
		Inmate:   "claude-code",
		Variable: "CLAUDE_CODE_OAUTH_TOKEN",
		Value:    "oauth-default",
	})
	if err != nil || replaced {
		t.Fatalf("PutInmateCredential(default) = %v, %v, want false, nil", replaced, err)
	}
	replaced, err = v.PutInmateCredential(&InmateCredential{
		Inmate:   "claude-code",
		Profile:  "work",
		Variable: "ANTHROPIC_API_KEY",
		Value:    "sk-work",
	})
	if err != nil || replaced {
		t.Fatalf("PutInmateCredential(work) = %v, %v, want false, nil", replaced, err)
	}
	replaced, err = v.PutInmateCredential(&InmateCredential{
		Inmate:   "claude-code",
		Profile:  "alpha",
		Variable: "ANTHROPIC_API_KEY",
		Value:    "sk-alpha",
	})
	if err != nil || replaced {
		t.Fatalf("PutInmateCredential(alpha) = %v, %v, want false, nil", replaced, err)
	}
	replaced, err = v.PutInmateCredential(&InmateCredential{
		Inmate:   "claude-code",
		Profile:  "work",
		Variable: "ANTHROPIC_API_KEY",
		Value:    "sk-work-rotated",
	})
	if err != nil || !replaced {
		t.Fatalf("PutInmateCredential(rotate) = %v, %v, want true, nil", replaced, err)
	}

	reopened, err := Open(path, testPassphrase)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	listed, err := reopened.InmateCredentials()
	if err != nil {
		t.Fatalf("InmateCredentials: %v", err)
	}
	if len(listed) != 3 {
		t.Fatalf("len(InmateCredentials) = %d, want 3", len(listed))
	}
	if listed[0].Profile != DefaultInmateProfile || listed[1].Profile != "alpha" || listed[2].Profile != "work" {
		t.Fatalf("order = [%s %s %s], want [default alpha work]",
			listed[0].Profile, listed[1].Profile, listed[2].Profile)
	}
	got, found, err := reopened.InmateCredential("claude-code", "work", "ANTHROPIC_API_KEY")
	if err != nil || !found || got.Value != "sk-work-rotated" {
		t.Fatalf("InmateCredential(work) = %+v, %v, %v", got, found, err)
	}
	gotDefault, found, err := reopened.InmateCredential(
		"claude-code", "", "CLAUDE_CODE_OAUTH_TOKEN")
	if err != nil || !found || gotDefault.Value != "oauth-default" {
		t.Fatalf("InmateCredential(empty profile) = %+v, %v, %v",
			gotDefault, found, err)
	}

	removed, err := reopened.DeleteInmateCredential("claude-code", "alpha", "ANTHROPIC_API_KEY")
	if err != nil || !removed {
		t.Fatalf("DeleteInmateCredential = %v, %v, want true, nil", removed, err)
	}
	count, err := reopened.DeleteInmateProfileCredentials("claude-code", "work")
	if err != nil || count != 1 {
		t.Fatalf("DeleteInmateProfileCredentials = %d, %v, want 1, nil", count, err)
	}
	_, found, err = reopened.InmateCredential(
		"claude-code", "work", "ANTHROPIC_API_KEY")
	if err != nil || found {
		t.Fatalf("work credential survived DeleteInmateProfileCredentials: %v, %v",
			found, err)
	}
}

func TestValidateInmateCredential(t *testing.T) {
	bad := []*InmateCredential{
		nil,
		{Inmate: "Bad", Variable: "KEY", Value: "v"},
		{Inmate: "claude", Profile: "Bad_Profile", Variable: "KEY", Value: "v"},
		{Inmate: "claude", Profile: InBoxInmateProfile, Variable: "KEY", Value: "v"},
		{Inmate: "claude", Profile: "work", Variable: "1BAD", Value: "v"},
		{Inmate: "claude", Profile: "work", Variable: "KEY", Value: ""},
		{Inmate: "claude", Profile: "work", Variable: "KEY", Value: "line1\nline2"},
		{Inmate: "claude", Variable: "KEY", Value: "v", OAuth: &InmateOAuthSpec{TokenURL: "http://oauth.example/token"}},
		{Inmate: "claude", Variable: "KEY", Value: "v", OAuth: &InmateOAuthSpec{TokenURL: "https://"}},
		{Inmate: "claude", Variable: "KEY", Value: "v", OAuth: &InmateOAuthSpec{ClientID: "a\nb"}},
		{Inmate: "claude", Variable: "KEY", Value: "v", OAuth: &InmateOAuthSpec{ClientSecret: "a\rb"}},
	}
	for index, candidate := range bad {
		if err := ValidateInmateCredential(candidate); err == nil {
			t.Errorf("case %d (%+v): ValidateInmateCredential = nil, want an error", index, candidate)
		}
	}

	good := &InmateCredential{
		Inmate:   "agy",
		Variable: "REFRESH_TOKEN",
		Value:    "rt-1",
		OAuth: &InmateOAuthSpec{
			TokenURL:     "https://oauth2.googleapis.com/token",
			ClientID:     "client-123",
			ClientSecret: "secret-456",
		},
	}
	if err := ValidateInmateCredential(good); err != nil {
		t.Fatalf("ValidateInmateCredential(good) = %v", err)
	}
}

func TestReadMethodsSurfaceCorruptVaultError(t *testing.T) {
	v, path := newTestVault(t)
	if err := os.WriteFile(path, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := v.Secret("alpha"); err == nil {
		t.Error("Secret() = nil error on corrupt vault, want an error")
	}
	if _, err := v.Secrets(); err == nil {
		t.Error("Secrets() = nil error on corrupt vault, want an error")
	}
	if _, _, err := v.Authority("api.example.com"); err == nil {
		t.Error("Authority() = nil error on corrupt vault, want an error")
	}
	if _, _, err := v.InmateCredential("claude", DefaultInmateProfile, "KEY"); err == nil {
		t.Error("InmateCredential() = nil error on corrupt vault, want an error")
	}
	if _, err := v.InmateCredentials(); err == nil {
		t.Error("InmateCredentials() = nil error on corrupt vault, want an error")
	}
}

func TestConcurrentCreateAllowsOnlyOne(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "vault.json")
	const callers = 6
	results := make(chan error, callers)
	start := make(chan struct{})
	var group sync.WaitGroup
	for range callers {
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			created, err := Create(path, testPassphrase)
			if created != nil {
				created.Lock()
			}
			results <- err
		}()
	}
	close(start)
	group.Wait()
	close(results)

	succeeded := 0
	for err := range results {
		if err == nil {
			succeeded++
		} else if !strings.Contains(err.Error(), "a vault exists") {
			t.Errorf("unexpected Create error: %v", err)
		}
	}
	if succeeded != 1 {
		t.Fatalf("succeeded = %d, want 1", succeeded)
	}
	opened, err := Open(path, testPassphrase)
	if err != nil {
		t.Fatalf("Open after concurrent Create: %v", err)
	}
	opened.Lock()
}

func TestOpenRejectsOversizedAndTrailingData(t *testing.T) {
	_, path := newTestVault(t)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	trailingPath := filepath.Join(t.TempDir(), "trailing.json")
	trailingData := append(data, []byte(`{"extra":1}`)...)
	if err := os.WriteFile(trailingPath, trailingData, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(trailingPath, testPassphrase); err == nil ||
		!strings.Contains(err.Error(), "trailing data") {
		t.Fatalf("Open(trailing) = %v, want trailing data error", err)
	}

	oversizedPath := filepath.Join(t.TempDir(), "oversized.json")
	file, err := os.Create(oversizedPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(maxVaultFileBytes + 1); err != nil {
		file.Close()
		t.Fatal(err)
	}
	file.Close()
	if _, err := Open(oversizedPath, testPassphrase); err == nil ||
		!strings.Contains(err.Error(), "vault limit") {
		t.Fatalf("Open(oversized) = %v, want vault limit error", err)
	}
}

func TestOpenRejectsExtremeArgon2Parameters(t *testing.T) {
	_, path := newTestVault(t)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		mutate func(*container)
	}{
		{"time too high", func(c *container) { c.KDF.Time = maxArgon2Time + 1 }},
		{"memory too high", func(c *container) { c.KDF.MemoryKiB = maxArgon2MemoryKiB + 1 }},
		{"threads too high", func(c *container) { c.KDF.Threads = maxArgon2Threads + 1 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var parsed container
			if err := json.Unmarshal(raw, &parsed); err != nil {
				t.Fatal(err)
			}
			tc.mutate(&parsed)
			encoded, err := json.Marshal(parsed)
			if err != nil {
				t.Fatal(err)
			}
			badPath := filepath.Join(t.TempDir(), "bad-kdf.json")
			if err := os.WriteFile(badPath, encoded, 0o600); err != nil {
				t.Fatal(err)
			}
			_, err = Open(badPath, testPassphrase)
			if err == nil {
				t.Fatalf("Open(%s) = nil error, want rejection", tc.name)
			}
			if errors.Is(err, ErrWrongPassphrase) {
				t.Fatalf("Open(%s) ran KDF and failed AEAD instead of rejecting header: %v",
					tc.name, err)
			}
			if !strings.Contains(err.Error(), "unsupported key derivation") {
				t.Fatalf("Open(%s) = %v, want unsupported key derivation error",
					tc.name, err)
			}
		})
	}
}

func TestValidateRouteHardeningAndOAuthURL(t *testing.T) {
	baseRoute := func() *Secret {
		return &Secret{
			Name:  "stripe",
			Mode:  ModeRoute,
			Value: "sk_test_123",
			Route: &RouteSpec{
				Upstream:   "api.stripe.com",
				PathPrefix: "/v1/",
				Header:     "Authorization",
				Prefix:     "Bearer ",
			},
		}
	}
	badRoutes := []*Secret{
		mutate(baseRoute(), func(s *Secret) { s.Route.Header = "Bad\x00Header" }),
		mutate(baseRoute(), func(s *Secret) { s.Route.Header = "Bad/Header" }),
		mutate(baseRoute(), func(s *Secret) { s.Route.Prefix = "Bearer \r\nX-Inject: 1" }),
		mutate(baseRoute(), func(s *Secret) { s.Value = "token\nX-Inject: 1" }),
		mutate(baseRoute(), func(s *Secret) {
			s.Route.Upstream = "198.51.100.10:443"
			s.Route.Intercept = true
		}),
		mutate(baseRoute(), func(s *Secret) {
			s.Route.Upstream = "[2001:db8::1]:443"
			s.Route.Intercept = true
		}),
	}
	for index, candidate := range badRoutes {
		if err := ValidateSecret(candidate); err == nil {
			t.Errorf("case %d: ValidateSecret = nil, want error", index)
		}
	}
	if err := ValidateOAuthTokenURL("https://:443/token"); err == nil {
		t.Error("ValidateOAuthTokenURL(https://:443/token) = nil, want error")
	}
}
