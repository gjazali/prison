package session

import (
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
	"prison/internal/plugin"
	"prison/internal/state"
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
	// Pure-vsock networks have no SubnetV4 and need no host packet filter.
	if session.hostFirewallIsMissing(isolator.NetworkInfo{Name: "prison", Exists: true, HostOnly: true}) {
		t.Fatal("hostFirewallIsMissing = true for vsock network without SubnetV4, want false")
	}
	if runtime.GOOS != "linux" {
		t.Skip("this host has no packet filter support")
	}
	// Port 0 makes `hostfw.Status` and `hostfw.Install` fail before sudo.
	network := isolator.NetworkInfo{SubnetV4: "192.168.128.0/24"}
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

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	previousStderr := os.Stderr
	os.Stderr = writer
	s.warnAboutInBoxLogin()
	writer.Close()
	os.Stderr = previousStderr
	warningBytes, err := io.ReadAll(reader)
	reader.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(warningBytes), "antigravity-cli inmate uses in-box login") {
		t.Fatalf("warning output = %q", string(warningBytes))
	}
}

type fakeRecreateIsolator struct {
	isolator.Isolator
	exists        bool
	running       bool
	boxImage      string
	otherBoxes    []isolator.BoxInfo
	started       int
	stopped       int
	deleted       int
	created       int
	lastImage     string
	lastTmpfs     []string
	deletedImages []string
}

func (f *fakeRecreateIsolator) Box(ctx context.Context, name string) (isolator.BoxInfo, error) {
	return isolator.BoxInfo{
		Name:    name,
		Exists:  f.exists,
		Running: f.running,
		Image:   f.boxImage,
	}, nil
}

func (f *fakeRecreateIsolator) ListBoxes(ctx context.Context) ([]isolator.BoxInfo, error) {
	boxes := append([]isolator.BoxInfo(nil), f.otherBoxes...)
	if f.exists {
		boxes = append(boxes, isolator.BoxInfo{
			Name:    "current",
			Exists:  true,
			Running: f.running,
			Image:   f.boxImage,
		})
	}
	return boxes, nil
}

func (f *fakeRecreateIsolator) DeleteImage(ctx context.Context, tag string) error {
	f.deletedImages = append(f.deletedImages, tag)
	return nil
}

func (f *fakeRecreateIsolator) Start(ctx context.Context, name string) error {
	f.started++
	f.running = true
	return nil
}

func (f *fakeRecreateIsolator) Stop(ctx context.Context, name string) error {
	f.stopped++
	f.running = false
	return nil
}

func (f *fakeRecreateIsolator) Delete(ctx context.Context, name string) error {
	f.deleted++
	f.exists = false
	f.boxImage = ""
	return nil
}

func (f *fakeRecreateIsolator) Create(ctx context.Context, spec isolator.CreateSpec) error {
	f.created++
	f.exists = true
	f.running = true
	f.boxImage = spec.Image
	f.lastImage = spec.Image
	f.lastTmpfs = append([]string(nil), spec.Tmpfs...)
	return nil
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
	fake := &fakeRecreateIsolator{
		exists:   true,
		running:  true,
		boxImage: "prison/box:old",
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
		BoxName:   "proj-1234567890ab.prison",
	}

	created, err := s.createOrStartBox(
		context.Background(), record, "prison/box:new", nil, nil, false, true)
	if err != nil {
		t.Fatalf("createOrStartBox(recreate): %v", err)
	}
	if !created {
		t.Fatal("created = false, want true")
	}
	if fake.stopped != 1 || fake.deleted != 1 || fake.created != 1 {
		t.Fatalf("calls: stopped=%d deleted=%d created=%d",
			fake.stopped, fake.deleted, fake.created)
	}
	if fake.lastImage != "prison/box:new" {
		t.Fatalf("created image = %q, want prison/box:new", fake.lastImage)
	}
	if !slices.Equal(fake.lastTmpfs, []string{"/tmp"}) {
		t.Fatalf("Tmpfs = %v, want [/tmp]", fake.lastTmpfs)
	}
	if !slices.Equal(fake.deletedImages, []string{"prison/box:old"}) {
		t.Fatalf("deletedImages = %v, want [prison/box:old]", fake.deletedImages)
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
	fake := &fakeRecreateIsolator{
		exists:   true,
		running:  true,
		boxImage: "prison/box:shared",
		otherBoxes: []isolator.BoxInfo{{
			Name:   "other-aaaaaaaaaaaa.prison",
			Exists: true,
			Image:  "prison/box:shared",
		}},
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
		BoxName:   "proj-1234567890ab.prison",
	}

	if _, err := s.createOrStartBox(
		context.Background(), record, "prison/box:new", nil, nil, false, true); err != nil {
		t.Fatalf("createOrStartBox: %v", err)
	}
	if len(fake.deletedImages) != 0 {
		t.Fatalf("deletedImages = %v, want none while shared", fake.deletedImages)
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
	newSession := func(t *testing.T, running bool) (*Session, *state.ProjectRecord, *fakeRecreateIsolator) {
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
		fake := &fakeRecreateIsolator{exists: true, running: running}
		s := &Session{
			Environment: &Environment{
				Root:      root,
				Isolator:  fake,
				Overrides: &config.Overrides{Network: "prison", BrokerPort: 8787},
			},
			Directory: projectDir,
			Project:   project,
			Record:    record,
			BoxName:   "proj-1234567890ab.prison",
		}
		return s, record, fake
	}

	previousTerminal := stdinIsTerminal
	previousConfirm := confirmPrompt
	t.Cleanup(func() {
		stdinIsTerminal = previousTerminal
		confirmPrompt = previousConfirm
	})

	t.Run("interactive confirm recreates without starting old box", func(t *testing.T) {
		stdinIsTerminal = func() bool { return true }
		prompted := 0
		confirmPrompt = func(question string) bool {
			prompted++
			return true
		}
		s, record, fake := newSession(t, false)
		created, err := s.createOrStartBox(
			context.Background(), record, "prison/box:new", nil, nil, false, false)
		if err != nil || !created {
			t.Fatalf("createOrStartBox = %v, %v, want true, nil", created, err)
		}
		if prompted != 1 {
			t.Errorf("prompted = %d, want 1", prompted)
		}
		if fake.started != 0 || fake.deleted != 1 || fake.created != 1 {
			t.Errorf("calls: started=%d deleted=%d created=%d, want 0, 1, 1",
				fake.started, fake.deleted, fake.created)
		}
		if record.Box == nil || record.Box.Image != "prison/box:new" {
			t.Errorf("record.Box = %+v, want prison/box:new", record.Box)
		}
	})

	t.Run("interactive decline keeps existing box and starts it", func(t *testing.T) {
		stdinIsTerminal = func() bool { return true }
		prompted := 0
		confirmPrompt = func(question string) bool {
			prompted++
			return false
		}
		s, record, fake := newSession(t, false)
		created, err := s.createOrStartBox(
			context.Background(), record, "prison/box:new", nil, nil, false, false)
		if err != nil || created {
			t.Fatalf("createOrStartBox = %v, %v, want false, nil", created, err)
		}
		if prompted != 1 {
			t.Errorf("prompted = %d, want 1", prompted)
		}
		if fake.started != 1 || fake.deleted != 0 || fake.created != 0 {
			t.Errorf("calls: started=%d deleted=%d created=%d, want 1, 0, 0",
				fake.started, fake.deleted, fake.created)
		}
		if record.Box == nil || record.Box.Image != "prison/box:old" {
			t.Errorf("record.Box = %+v, want prison/box:old", record.Box)
		}
	})

	t.Run("non-interactive skips prompt and keeps existing box", func(t *testing.T) {
		stdinIsTerminal = func() bool { return false }
		prompted := 0
		confirmPrompt = func(question string) bool {
			prompted++
			return true
		}
		s, record, fake := newSession(t, true)
		created, err := s.createOrStartBox(
			context.Background(), record, "prison/box:new", nil, nil, false, false)
		if err != nil || created {
			t.Fatalf("createOrStartBox = %v, %v, want false, nil", created, err)
		}
		if prompted != 0 {
			t.Errorf("prompted = %d, want 0", prompted)
		}
		if fake.deleted != 0 || fake.created != 0 {
			t.Errorf("calls: deleted=%d created=%d, want 0, 0",
				fake.deleted, fake.created)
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
