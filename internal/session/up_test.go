package session

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"prison/internal/broker/control"
	"prison/internal/config"
	"prison/internal/isolator"
	"prison/internal/isolator/isolatortest"
	"prison/internal/plugin"
	"prison/internal/state"
	"prison/internal/ui"
	"prison/internal/vault"
)

func TestInmateByNameAnswersToAliases(t *testing.T) {
	aliased := &plugin.Inmate{Name: "antigravity-cli"}
	aliased.Inmate.Aliases = []string{"agy"}
	named := &plugin.Inmate{Name: "agy"}
	session := &Session{Inmates: []*plugin.Inmate{aliased}}

	found, enabled := session.InmateByName("agy")
	if !enabled || found != aliased {
		t.Errorf("InmateByName(\"agy\") = %v, %v, want antigravity-cli, true",
			found, enabled)
	}
	if _, enabled := session.InmateByName("nothing"); enabled {
		t.Error("InmateByName(\"nothing\") = true, want false")
	}

	session.Inmates = []*plugin.Inmate{aliased, named}
	if found, _ := session.InmateByName("agy"); found != named {
		t.Errorf("InmateByName(\"agy\") = %v, want agy",
			found)
	}
}

func TestEnsureHostFirewallFailsWhenTheStatusIsUnknown(t *testing.T) {
	session := &Session{Environment: &Environment{
		Overrides: &config.Overrides{BrokerPort: 0},
		Root:      &state.Root{Path: t.TempDir()},
	}}
	// Pure-vsock networks do not require a host packet filter.
	if session.hostFirewallIsMissing(isolator.NetworkInfo{
		Name: "prison", Exists: true, HostOnly: true,
	}) {
		t.Fatal("hostFirewallIsMissing = true for vsock network, want false")
	}
	if runtime.GOOS != "linux" {
		t.Skip("this host has no packet filter support")
	}
	// Port 0 makes `hostfw.Status` and `hostfw.Install` fail before sudo.
	network := isolator.NetworkInfo{
		RequiresHostFirewall: true,
		SubnetV4:             "192.168.128.0/24",
	}
	if !session.hostFirewallIsMissing(network) {
		t.Error("hostFirewallIsMissing = false, want true")
	}
	if err := session.ensureHostFirewall(
		context.Background(), network); err == nil {
		t.Error("ensureHostFirewall = nil, want an error")
	}
}

func TestInBoxLoginProfileEnvironmentAndWarning(t *testing.T) {
	root, err := state.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	projectDir := t.TempDir()
	project, err := root.Project(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	inmate := &plugin.Inmate{
		Name: "antigravity-cli",
		Manifest: plugin.Manifest{
			Auth: &plugin.AuthTable{
				Upstream:        "generativelanguage.googleapis.com",
				PathPrefix:      "/",
				BaseURLVariable: "GOOGLE_GEMINI_BASE_URL",
				TokenVariable:   "GEMINI_API_KEY",
				Credentials: []plugin.Credential{{
					Variable: "GEMINI_API_KEY",
					Header:   "x-goog-api-key",
				}},
				InBox: &plugin.InBoxAuthTable{
					Hosts: []string{"accounts.google.com", "oauth2.googleapis.com"},
				},
			},
			Egress: plugin.EgressTable{
				Hosts: []string{"generativelanguage.googleapis.com"},
			},
		},
	}
	s := &Session{
		Environment: &Environment{Root: root, HomeDir: t.TempDir()},
		Project:     project,
		Inmates:     []*plugin.Inmate{inmate},
	}

	// Brokered mode is the default.
	if !s.hasAuthInmates() {
		t.Fatal("hasAuthInmates() = false, want true")
	}
	brokerProfile := s.Profile()
	if len(brokerProfile.Inmates) != 1 {
		t.Fatalf("broker profile inmates = %+v, want 1", brokerProfile.Inmates)
	}
	if slices.Contains(brokerProfile.Egress, "accounts.google.com") {
		t.Fatalf("broker egress unexpectedly includes in-box host: %v", brokerProfile.Egress)
	}

	if err := project.SetInmateAuthProfile(inmate.Name, vault.InBoxInmateProfile); err != nil {
		t.Fatal(err)
	}
	if s.hasAuthInmates() {
		t.Fatal("hasAuthInmates() = true in in-box mode, want false")
	}
	inBoxProfile := s.Profile()
	if len(inBoxProfile.Inmates) != 0 {
		t.Fatalf("in-box profile inmates = %+v, want none", inBoxProfile.Inmates)
	}
	if !slices.Contains(inBoxProfile.Egress, "accounts.google.com") ||
		!slices.Contains(inBoxProfile.Egress, "oauth2.googleapis.com") ||
		!slices.Contains(inBoxProfile.Egress, "generativelanguage.googleapis.com") {
		t.Fatalf("in-box profile egress = %v", inBoxProfile.Egress)
	}

	env, err := s.ExecEnvironment(context.Background(), nil, "")
	if err != nil {
		t.Fatalf("ExecEnvironment: %v", err)
	}
	for _, entry := range env {
		if strings.HasPrefix(entry, "GOOGLE_GEMINI_BASE_URL=") ||
			strings.HasPrefix(entry, "GEMINI_API_KEY=") {
			t.Fatalf("ExecEnvironment leaked broker auth var %q in in-box mode", entry)
		}
	}

	var errBuf bytes.Buffer
	s.Environment = &Environment{IO: &ui.Console{Out: io.Discard, Err: &errBuf}}
	s.warnAboutInBoxLogin()
	if !strings.Contains(errBuf.String(), "antigravity-cli inmate uses in-box login") {
		t.Fatalf("warning output = %q", errBuf.String())
	}
}

func TestCreateOrStartBoxRecreate(t *testing.T) {
	root, err := state.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	projectDir := t.TempDir()
	project, err := root.Project(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	record := &state.ProjectRecord{
		Path:           projectDir,
		SetupSignature: "old-sig",
		Box:            &state.BoxShape{Image: "prison/box:old"},
	}
	if err := project.SaveRecord(record); err != nil {
		t.Fatal(err)
	}
	boxName := "proj-1234567890ab.prison"
	fake := isolatortest.New()
	fake.Boxes[boxName] = isolator.BoxInfo{
		Name:    boxName,
		Exists:  true,
		Running: true,
		Image:   "prison/box:old",
	}
	s := &Session{
		Environment: &Environment{
			Root:      root,
			Isolator:  fake,
			Overrides: &config.Overrides{Network: "prison", BrokerPort: 8787},
		},
		Directory: projectDir,
		Project:   project,
		Record:    record,
		BoxName:   boxName,
	}

	created, err := s.createOrStartBox(
		context.Background(), record, boxSpec{ImageTag: "prison/box:new", Recreate: true})
	if err != nil {
		t.Fatalf("createOrStartBox(recreate): %v", err)
	}
	if !created {
		t.Fatal("created = false, want true")
	}
	if len(fake.StoppedBoxes) != 1 || len(fake.DeletedBoxes) != 1 || len(fake.CreatedSpecs) != 1 {
		t.Fatalf("calls: stopped=%d deleted=%d created=%d",
			len(fake.StoppedBoxes), len(fake.DeletedBoxes), len(fake.CreatedSpecs))
	}
	if fake.CreatedSpecs[0].Image != "prison/box:new" {
		t.Fatalf("created image = %q, want prison/box:new", fake.CreatedSpecs[0].Image)
	}
	if !slices.Equal(fake.CreatedSpecs[0].Tmpfs, []string{"/tmp"}) {
		t.Fatalf("Tmpfs = %v, want [/tmp]", fake.CreatedSpecs[0].Tmpfs)
	}
	if !slices.Equal(fake.DeletedImages, []string{"prison/box:old"}) {
		t.Fatalf("DeletedImages = %v, want [prison/box:old]", fake.DeletedImages)
	}
	if record.SetupSignature != "" {
		t.Fatalf("SetupSignature = %q, want cleared", record.SetupSignature)
	}
	if record.Box == nil || record.Box.Image != "prison/box:new" {
		t.Fatalf("record.Box = %+v, want prison/box:new", record.Box)
	}
}

func TestCreateOrStartBoxRecreateKeepsSharedOldImage(t *testing.T) {
	root, err := state.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	projectDir := t.TempDir()
	project, err := root.Project(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	record := &state.ProjectRecord{
		Path: projectDir,
		Box:  &state.BoxShape{Image: "prison/box:shared"},
	}
	if err := project.SaveRecord(record); err != nil {
		t.Fatal(err)
	}
	boxName := "proj-1234567890ab.prison"
	fake := isolatortest.New()
	fake.Boxes[boxName] = isolator.BoxInfo{
		Name:    boxName,
		Exists:  true,
		Running: true,
		Image:   "prison/box:shared",
	}
	fake.Boxes["other-aaaaaaaaaaaa.prison"] = isolator.BoxInfo{
		Name:   "other-aaaaaaaaaaaa.prison",
		Exists: true,
		Image:  "prison/box:shared",
	}
	s := &Session{
		Environment: &Environment{
			Root:      root,
			Isolator:  fake,
			Overrides: &config.Overrides{Network: "prison", BrokerPort: 8787},
		},
		Directory: projectDir,
		Project:   project,
		Record:    record,
		BoxName:   boxName,
	}

	if _, err := s.createOrStartBox(
		context.Background(), record, boxSpec{ImageTag: "prison/box:new", Recreate: true}); err != nil {
		t.Fatalf("createOrStartBox: %v", err)
	}
	if len(fake.DeletedImages) != 0 {
		t.Fatalf("DeletedImages = %v, want none while shared", fake.DeletedImages)
	}
}

func TestMiseDirectoryIsPersistedAndMounted(t *testing.T) {
	root, err := state.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	projectDir := t.TempDir()
	project, err := root.Project(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	s := &Session{
		Environment: &Environment{Root: root},
		Directory:   projectDir,
		Project:     project,
	}

	if err := s.prepareDirectories(nil); err != nil {
		t.Fatalf("prepareDirectories: %v", err)
	}
	if info, err := os.Stat(project.MiseDir()); err != nil || !info.IsDir() {
		t.Fatalf("MiseDir %s not created: %v", project.MiseDir(), err)
	}
	if !slices.Contains(s.PersistPaths(), MiseGuestDir) {
		t.Fatalf("PersistPaths() = %v, want %s", s.PersistPaths(), MiseGuestDir)
	}
	mounted := false
	for _, mount := range s.Mounts(nil) {
		if mount.Target == MiseGuestDir && mount.Source == project.MiseDir() && !mount.ReadOnly {
			mounted = true
		}
	}
	if !mounted {
		t.Fatalf("Mounts() = %+v, missing writable mount for %s", s.Mounts(nil), MiseGuestDir)
	}
}

func TestCreateOrStartBoxDriftPromptsInteractively(t *testing.T) {
	newSession := func(t *testing.T, running bool) (*Session, *state.ProjectRecord, *isolatortest.Fake) {
		t.Helper()
		root, err := state.OpenRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		projectDir := t.TempDir()
		project, err := root.Project(projectDir)
		if err != nil {
			t.Fatal(err)
		}
		record := &state.ProjectRecord{
			Path:           projectDir,
			SetupSignature: "old-sig",
			Box:            &state.BoxShape{Image: "prison/box:old", Network: "prison"},
		}
		if err := project.SaveRecord(record); err != nil {
			t.Fatal(err)
		}
		boxName := "proj-1234567890ab.prison"
		fake := isolatortest.New()
		fake.Boxes[boxName] = isolator.BoxInfo{
			Name:    boxName,
			Exists:  true,
			Running: running,
		}
		s := &Session{
			Environment: &Environment{
				Root:      root,
				Isolator:  fake,
				Overrides: &config.Overrides{Network: "prison", BrokerPort: 8787},
			},
			Directory: projectDir,
			Project:   project,
			Record:    record,
			BoxName:   boxName,
		}
		return s, record, fake
	}

	t.Run("interactive confirm recreates without starting old box", func(t *testing.T) {
		prompted := 0
		s, record, fake := newSession(t, false)
		s.IO = &ui.Console{
			Out:          io.Discard,
			Err:          io.Discard,
			InIsTerminal: func() bool { return true },
			ConfirmPrompt: func(question string) bool {
				prompted++
				return true
			},
		}
		created, err := s.createOrStartBox(
			context.Background(), record, boxSpec{ImageTag: "prison/box:new"})
		if err != nil || !created {
			t.Fatalf("createOrStartBox = %v, %v, want true, nil", created, err)
		}
		if prompted != 1 {
			t.Errorf("prompted = %d, want 1", prompted)
		}
		if len(fake.StartedBoxes) != 0 || len(fake.DeletedBoxes) != 1 || len(fake.CreatedSpecs) != 1 {
			t.Errorf("calls: started=%d deleted=%d created=%d, want 0, 1, 1",
				len(fake.StartedBoxes), len(fake.DeletedBoxes), len(fake.CreatedSpecs))
		}
		if record.Box == nil || record.Box.Image != "prison/box:new" {
			t.Errorf("record.Box = %+v, want prison/box:new", record.Box)
		}
	})

	t.Run("interactive decline keeps existing box and starts it", func(t *testing.T) {
		prompted := 0
		s, record, fake := newSession(t, false)
		s.IO = &ui.Console{
			Out:          io.Discard,
			Err:          io.Discard,
			InIsTerminal: func() bool { return true },
			ConfirmPrompt: func(question string) bool {
				prompted++
				return false
			},
		}
		created, err := s.createOrStartBox(
			context.Background(), record, boxSpec{ImageTag: "prison/box:new"})
		if err != nil || created {
			t.Fatalf("createOrStartBox = %v, %v, want false, nil", created, err)
		}
		if prompted != 1 {
			t.Errorf("prompted = %d, want 1", prompted)
		}
		if len(fake.StartedBoxes) != 1 || len(fake.DeletedBoxes) != 0 || len(fake.CreatedSpecs) != 0 {
			t.Errorf("calls: started=%d deleted=%d created=%d, want 1, 0, 0",
				len(fake.StartedBoxes), len(fake.DeletedBoxes), len(fake.CreatedSpecs))
		}
		if record.Box == nil || record.Box.Image != "prison/box:old" {
			t.Errorf("record.Box = %+v, want prison/box:old", record.Box)
		}
	})

	t.Run("non-interactive skips prompt and keeps existing box", func(t *testing.T) {
		prompted := 0
		s, record, fake := newSession(t, true)
		s.IO = &ui.Console{
			Out:          io.Discard,
			Err:          io.Discard,
			InIsTerminal: func() bool { return false },
			ConfirmPrompt: func(question string) bool {
				prompted++
				return true
			},
		}
		created, err := s.createOrStartBox(
			context.Background(), record, boxSpec{ImageTag: "prison/box:new"})
		if err != nil || created {
			t.Fatalf("createOrStartBox = %v, %v, want false, nil", created, err)
		}
		if prompted != 0 {
			t.Errorf("prompted = %d, want 0", prompted)
		}
		if len(fake.DeletedBoxes) != 0 || len(fake.CreatedSpecs) != 0 {
			t.Errorf("calls: deleted=%d created=%d, want 0, 0",
				len(fake.DeletedBoxes), len(fake.CreatedSpecs))
		}
	})
}

func startFakeControlServer(t *testing.T, status func() control.Status) *control.Client {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "prison-ctrl-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	socketPath := filepath.Join(dir, "broker.sock")
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/status" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(status())
		}),
	}
	go server.Serve(listener)
	t.Cleanup(func() {
		_ = server.Close()
		_ = listener.Close()
	})
	return control.NewClient(socketPath)
}

func TestEnsureInmateAuthReady(t *testing.T) {
	newTestSession := func(t *testing.T, withInBox bool) (*Session, *plugin.Inmate) {
		t.Helper()
		root, err := state.OpenRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		project, err := root.Project(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		auth := &plugin.AuthTable{
			Upstream:       "api2.cursor.sh",
			InterceptHosts: []string{"*.cursor.sh"},
			PathPrefix:     "/",
			TokenVariable:  "CURSOR_AUTH_TOKEN",
			Credentials: []plugin.Credential{{
				Variable: "CURSOR_API_KEY",
				Header:   "Authorization",
				Prefix:   "Bearer ",
			}},
		}
		if withInBox {
			auth.InBox = &plugin.InBoxAuthTable{Hosts: []string{"cursor.com", "*.cursor.sh"}}
		}
		inmate := &plugin.Inmate{
			Name:     "cursor-cli",
			Manifest: plugin.Manifest{Auth: auth},
		}
		return &Session{
			Environment: &Environment{Root: root, HomeDir: t.TempDir()},
			Project:     project,
			Inmates:     []*plugin.Inmate{inmate},
		}, inmate
	}

	t.Run("vault absent fails fast with in-box hint", func(t *testing.T) {
		s, inmate := newTestSession(t, true)
		err := s.EnsureInmateAuthReady(context.Background(), nil, inmate)
		if err == nil {
			t.Fatal("EnsureInmateAuthReady = nil, want error")
		}
		want := "no credential for the cursor-cli inmate. Run `prison secret init`, " +
			"then `prison inmate auth set cursor-cli`, or use `prison inmate auth in-box cursor-cli`"
		if err.Error() != want {
			t.Errorf("error = %q, want %q", err.Error(), want)
		}
	})

	t.Run("vault absent omits in-box hint when unsupported", func(t *testing.T) {
		s, inmate := newTestSession(t, false)
		err := s.EnsureInmateAuthReady(context.Background(), nil, inmate)
		if err == nil {
			t.Fatal("EnsureInmateAuthReady = nil, want error")
		}
		want := "no credential for the cursor-cli inmate. Run `prison secret init`, " +
			"then `prison inmate auth set cursor-cli`"
		if err.Error() != want {
			t.Errorf("error = %q, want %q", err.Error(), want)
		}
	})

	t.Run("in-box login skips vault and credential checks", func(t *testing.T) {
		s, inmate := newTestSession(t, true)
		if err := s.Project.SetInmateAuthProfile(inmate.Name, vault.InBoxInmateProfile); err != nil {
			t.Fatal(err)
		}
		if err := s.EnsureInmateAuthReady(context.Background(), nil, inmate); err != nil {
			t.Fatalf("EnsureInmateAuthReady = %v, want nil", err)
		}
	})

	t.Run("locked vault fails fast when non-interactive", func(t *testing.T) {
		s, inmate := newTestSession(t, true)
		if err := os.WriteFile(s.Root.VaultFile(), []byte("placeholder"), 0o600); err != nil {
			t.Fatal(err)
		}
		client := startFakeControlServer(t, func() control.Status {
			return control.Status{Vault: control.VaultLocked}
		})
		err := s.EnsureInmateAuthReady(context.Background(), client, inmate)
		if err == nil {
			t.Fatal("EnsureInmateAuthReady = nil, want error")
		}
		if !strings.Contains(err.Error(), "the vault is locked. Run `prison secret unlock`") {
			t.Errorf("error = %q", err.Error())
		}
	})

	t.Run("unlocked vault without credential fails fast", func(t *testing.T) {
		s, inmate := newTestSession(t, true)
		if err := os.WriteFile(s.Root.VaultFile(), []byte("placeholder"), 0o600); err != nil {
			t.Fatal(err)
		}
		client := startFakeControlServer(t, func() control.Status {
			return control.Status{Vault: control.VaultUnlocked}
		})
		err := s.EnsureInmateAuthReady(context.Background(), client, inmate)
		if err == nil {
			t.Fatal("EnsureInmateAuthReady = nil, want error")
		}
		want := "no credential for the cursor-cli inmate. Run `prison inmate auth set cursor-cli`, " +
			"or use `prison inmate auth in-box cursor-cli`"
		if err.Error() != want {
			t.Errorf("error = %q, want %q", err.Error(), want)
		}
	})

	t.Run("unlocked vault missing named profile fails fast", func(t *testing.T) {
		s, inmate := newTestSession(t, true)
		if err := os.WriteFile(s.Root.VaultFile(), []byte("placeholder"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := s.Project.SetInmateAuthProfile(inmate.Name, "work"); err != nil {
			t.Fatal(err)
		}
		client := startFakeControlServer(t, func() control.Status {
			return control.Status{
				Vault: control.VaultUnlocked,
				InmateCredentials: []control.InmateCredential{{
					Inmate:   "cursor-cli",
					Profile:  vault.DefaultInmateProfile,
					Variable: "CURSOR_API_KEY",
				}},
			}
		})
		err := s.EnsureInmateAuthReady(context.Background(), client, inmate)
		if err == nil {
			t.Fatal("EnsureInmateAuthReady = nil, want error")
		}
		want := `no credential for the cursor-cli inmate in profile "work". ` +
			"Run `prison inmate auth set cursor-cli --profile work`"
		if err.Error() != want {
			t.Errorf("error = %q, want %q", err.Error(), want)
		}
	})

	t.Run("unlocked vault with matching credential succeeds", func(t *testing.T) {
		s, inmate := newTestSession(t, true)
		if err := os.WriteFile(s.Root.VaultFile(), []byte("placeholder"), 0o600); err != nil {
			t.Fatal(err)
		}
		client := startFakeControlServer(t, func() control.Status {
			return control.Status{
				Vault: control.VaultUnlocked,
				InmateCredentials: []control.InmateCredential{{
					Inmate:   "cursor-cli",
					Profile:  vault.DefaultInmateProfile,
					Variable: "CURSOR_API_KEY",
				}},
			}
		})
		if err := s.EnsureInmateAuthReady(context.Background(), client, inmate); err != nil {
			t.Fatalf("EnsureInmateAuthReady = %v, want nil", err)
		}
	})
}

func TestRunHostOperationsSeedsOnceWithDefaultsThenAuthOnly(t *testing.T) {
	root, err := state.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	homeDir := t.TempDir()
	projectDir := t.TempDir()
	project, err := root.Project(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	record := &state.ProjectRecord{Path: projectDir}
	if err := project.SaveRecord(record); err != nil {
		t.Fatal(err)
	}

	inmate := &plugin.Inmate{
		Name: "antigravity-cli",
		Manifest: plugin.Manifest{
			Persist: plugin.PersistTable{Paths: []string{"/home/dev/.gemini"}},
			Host: plugin.HostTable{
				Root: "~/.gemini",
				Copy: []string{"GEMINI.md"},
				JSON: []plugin.HostJSONOperation{
					{
						From: "antigravity-cli/settings.json",
						To:   "antigravity-cli/settings.json",
						Keep: []string{"colorScheme", "editor"},
					},
					{
						To:       "antigravity-cli/settings.json",
						WhenAuth: plugin.AuthModeBroker,
						Set:      map[string]string{"modelProvider": "gemini"},
					},
					{
						To:       "antigravity-cli/settings.json",
						WhenAuth: plugin.AuthModeInBox,
						Remove:   []string{"modelProvider"},
					},
				},
			},
		},
	}

	// Host files + Prison global defaults.
	if err := os.MkdirAll(filepath.Join(homeDir, ".gemini", "antigravity-cli"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, ".gemini", "GEMINI.md"), []byte("host v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, ".gemini", "antigravity-cli", "settings.json"),
		[]byte(`{"colorScheme": "light", "editor": "vim"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	defaultsDir := root.InmateDefaultDir(inmate.Name)
	if err := os.MkdirAll(filepath.Join(defaultsDir, "antigravity-cli"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(defaultsDir, "antigravity-cli", "settings.json"),
		[]byte(`{"colorScheme": "dark", "fromDefaults": true}`), 0o644); err != nil {
		t.Fatal(err)
	}

	s := &Session{
		Environment: &Environment{Root: root, HomeDir: homeDir},
		Project:     project,
		Record:      record,
		Inmates:     []*plugin.Inmate{inmate},
	}

	// First run: seeds from host, overlays defaults, applies auth plumbing, and records seeded.
	s.runHostOperations(context.Background(), nil)
	if !slices.Contains(s.Record.SeededInmates, inmate.Name) {
		t.Fatalf("SeededInmates = %v, want %s", s.Record.SeededInmates, inmate.Name)
	}
	persisted := s.PersistedHome(inmate)
	data, err := os.ReadFile(filepath.Join(persisted, "antigravity-cli", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]any
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatal(err)
	}
	if settings["editor"] != "vim" || settings["colorScheme"] != "dark" ||
		settings["fromDefaults"] != true || settings["modelProvider"] != "gemini" {
		t.Fatalf("seeded settings = %v", settings)
	}

	// Simulate in-box edits and host changes; second `prison up` must NOT re-copy host files,
	// while still applying auth plumbing changes (switching to in-box login).
	if err := os.WriteFile(filepath.Join(homeDir, ".gemini", "GEMINI.md"), []byte("host v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(persisted, "GEMINI.md"), []byte("box custom\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := project.SetInmateAuthProfile(inmate.Name, vault.InBoxInmateProfile); err != nil {
		t.Fatal(err)
	}
	s.runHostOperations(context.Background(), nil)

	geminiMD, err := os.ReadFile(filepath.Join(persisted, "GEMINI.md"))
	if err != nil || string(geminiMD) != "box custom\n" {
		t.Fatalf("GEMINI.md = %q, %v, want box custom preserved after seed", geminiMD, err)
	}
	data, err = os.ReadFile(filepath.Join(persisted, "antigravity-cli", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	settings = map[string]any{}
	if err := json.Unmarshal(data, &settings); err != nil {
		t.Fatal(err)
	}
	if _, present := settings["modelProvider"]; present {
		t.Fatalf("modelProvider was not removed on second runHostOperations in in-box mode: %v", settings)
	}
	if settings["fromDefaults"] != true {
		t.Fatalf("box settings lost on auth-only run: %v", settings)
	}
}

func TestRunInmatePluginsAndJSONReconciliation(t *testing.T) {
	root, err := state.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	projectDir := t.TempDir()
	project, err := root.Project(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	record := &state.ProjectRecord{Path: projectDir}
	if err := project.SaveRecord(record); err != nil {
		t.Fatal(err)
	}

	claude := &plugin.Inmate{
		Name: "claude-code",
		Manifest: plugin.Manifest{
			Inmate:  plugin.InmateTable{Name: "claude-code", Aliases: []string{"claude"}},
			Persist: plugin.PersistTable{Paths: []string{"/home/dev/.claude"}},
			Plugins: &plugin.PluginsTable{
				MarketplaceCommand: "claude plugin marketplace add ${marketplace}",
				InstallCommand:     "claude plugin install ${plugin}",
			},
		},
	}
	opencode := &plugin.Inmate{
		Name: "opencode",
		Manifest: plugin.Manifest{
			Inmate:  plugin.InmateTable{Name: "opencode"},
			Persist: plugin.PersistTable{Paths: []string{"/home/dev/.config/opencode"}},
			Plugins: &plugin.PluginsTable{
				JSONFile: "opencode.json",
				JSONPath: "plugin",
			},
		},
	}

	fake := isolatortest.New()
	s := &Session{
		Environment: &Environment{
			Root:     root,
			HomeDir:  t.TempDir(),
			Isolator: fake,
			IO: &ui.Console{
				Out:           io.Discard,
				Err:           io.Discard,
				OutIsTerminal: func() bool { return false },
			},
			Global: &config.Global{
				Inmates: map[string]config.InmateConfig{
					"claude-code": {
						Marketplaces: []string{"owner/market"},
						Plugins:      []string{"ponytail@market"},
					},
					"opencode": {
						Plugins: []string{"global-oc-plugin"},
					},
				},
			},
		},
		Project: project,
		Record:  record,
		Config: &config.Project{
			Inmates: map[string]config.InmateConfig{
				"claude":   {Plugins: []string{"project-plugin"}},
				"opencode": {Plugins: []string{"project-oc-plugin"}},
			},
		},
		Inmates: []*plugin.Inmate{claude, opencode},
	}

	// Reconcile JSON-based plugins.
	s.reconcileInmateJSONPlugins(s.Inmates)
	data, err := os.ReadFile(filepath.Join(s.PersistedHome(opencode), "opencode.json"))
	if err != nil {
		t.Fatal(err)
	}
	var ocDoc map[string]any
	if err := json.Unmarshal(data, &ocDoc); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.Record.ManagedPlugins["opencode"], []string{"global-oc-plugin", "project-oc-plugin"}) {
		t.Fatalf("ManagedPlugins = %v", s.Record.ManagedPlugins)
	}

	// Run CLI-based plugins: executes 3 commands (1 marketplace + 2 plugins) and saves signature.
	if err := s.runInmatePlugins(context.Background(), false); err != nil {
		t.Fatalf("runInmatePlugins: %v", err)
	}
	if len(fake.ExecSpecs) != 3 {
		t.Fatalf("commands = %v, want 3 commands", fake.ExecSpecs)
	}
	wantCmds := []string{
		"claude plugin marketplace add 'owner/market'",
		"claude plugin install 'ponytail@market'",
		"claude plugin install 'project-plugin'",
	}
	for i, want := range wantCmds {
		cmd := fake.ExecSpecs[i].Command
		got := cmd[len(cmd)-1]
		if got != want {
			t.Errorf("command[%d] = %q, want %q", i, got, want)
		}
	}
	if s.Record.InmatePluginsSignature == "" {
		t.Fatal("InmatePluginsSignature was not recorded")
	}

	// Second run with same config is skipped (cached by signature).
	if err := s.runInmatePlugins(context.Background(), false); err != nil {
		t.Fatalf("second runInmatePlugins: %v", err)
	}
	if len(fake.ExecSpecs) != 3 {
		t.Fatalf("commands = %d, want 3 (cached)", len(fake.ExecSpecs))
	}

	// Force re-runs all commands.
	if err := s.runInmatePlugins(context.Background(), true); err != nil {
		t.Fatalf("forced runInmatePlugins: %v", err)
	}
	if len(fake.ExecSpecs) != 6 {
		t.Fatalf("commands = %d, want 6 after force", len(fake.ExecSpecs))
	}
}

func TestMCPProfileEgressRequiredSecretsAndReconcile(t *testing.T) {
	root, err := state.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	projectDir := t.TempDir()
	project, err := root.Project(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	record := &state.ProjectRecord{Path: projectDir}
	if err := project.SaveRecord(record); err != nil {
		t.Fatal(err)
	}

	claude := &plugin.Inmate{
		Name: "claude-code",
		Manifest: plugin.Manifest{
			Inmate:  plugin.InmateTable{Name: "claude-code", Aliases: []string{"claude"}},
			Persist: plugin.PersistTable{Paths: []string{"/home/dev/.claude"}},
			MCP:     &plugin.MCPTable{File: ".claude.json", Key: "mcpServers", Format: plugin.MCPFormatClaude},
		},
	}

	s := &Session{
		Environment: &Environment{
			Root:    root,
			HomeDir: t.TempDir(),
			Global: &config.Global{
				MCP: config.MCPConfig{
					Servers: []config.MCPServer{
						{
							Name:   "linear",
							URL:    "https://mcp.linear.app/mcp",
							Secret: "linear-token",
						},
						{
							Name:    "codex-only",
							URL:     "https://codex-only.example.com/mcp",
							Secret:  "codex-secret",
							Inmates: []string{"codex"},
						},
					},
				},
			},
		},
		Project: project,
		Record:  record,
		Inmates: []*plugin.Inmate{claude},
	}

	// Profile egress includes linear (applies to claude-code) but NOT codex-only.
	profile := s.Profile()
	if !slices.Contains(profile.Egress, "mcp.linear.app") {
		t.Fatalf("Profile.Egress = %v, want mcp.linear.app", profile.Egress)
	}
	if slices.Contains(profile.Egress, "codex-only.example.com") {
		t.Fatalf("Profile.Egress = %v, should not include codex-only.example.com", profile.Egress)
	}

	// reportRequiredSecrets warns for linear-token (not granted) and NOT codex-secret.
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	previousStderr := os.Stderr
	os.Stderr = writer
	s.reportRequiredSecrets()
	writer.Close()
	os.Stderr = previousStderr
	warningBytes, err := io.ReadAll(reader)
	reader.Close()
	if err != nil {
		t.Fatal(err)
	}
	warnings := string(warningBytes)
	if !strings.Contains(warnings, "linear-token") {
		t.Errorf("warnings = %q, want linear-token warning", warnings)
	}
	if strings.Contains(warnings, "codex-secret") {
		t.Errorf("warnings = %q, should not warn about inactive codex-secret", warnings)
	}

	// Reconcile renders linear into .claude.json and records ManagedMCP.
	s.reconcileMCP(s.Inmates)
	if !slices.Equal(s.Record.ManagedMCP["claude-code"], []string{"linear"}) {
		t.Fatalf("ManagedMCP = %v, want [linear]", s.Record.ManagedMCP)
	}
	data, err := os.ReadFile(filepath.Join(s.PersistedHome(claude), ".claude.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	servers := doc["mcpServers"].(map[string]any)
	if _, ok := servers["linear"]; !ok {
		t.Fatalf("mcpServers = %v, want linear", servers)
	}
	if _, ok := servers["codex-only"]; ok {
		t.Fatalf("mcpServers = %v, should not include codex-only", servers)
	}
}
