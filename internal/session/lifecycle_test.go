package session

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"prison/internal/broker/brokerlog"
	"prison/internal/broker/control"
	"prison/internal/config"
	"prison/internal/isolator"
	"prison/internal/isolator/isolatortest"
	"prison/internal/plugin"
	"prison/internal/state"
	"prison/internal/ui"
)

func TestDestroyBoxAndRecreateClearTempEgressAndUnpublishPorts(t *testing.T) {
	t.Parallel()
	root, err := state.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	projectDir := filepath.Join(t.TempDir(), "app")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	project, err := root.Project(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	boxName := project.BoxName("prison")
	fakeIso := isolatortest.New()
	fakeIso.Boxes[boxName] = isolator.BoxInfo{
		Name:    boxName,
		Exists:  true,
		Running: true,
		Image:   "prison/box:old",
	}
	broker := &fakeBroker{}
	var errBuf bytes.Buffer
	env := &Environment{
		Root:         root,
		Isolator:     fakeIso,
		Overrides:    &config.Overrides{Domain: "prison"},
		WorkDir:      projectDir,
		IO:           ui.NewConsole(nil, nil, &errBuf),
		BrokerClient: broker,
	}

	if err := env.DestroyBox(context.Background(), boxName); err != nil {
		t.Fatalf("DestroyBox: %v", err)
	}
	if !slices.Equal(broker.unpublishedBoxes, []string{boxName}) {
		t.Fatalf("unpublished = %v, want [%s]",
			broker.unpublishedBoxes, boxName)
	}
	if len(broker.egressUpdates) != 1 || !broker.egressUpdates[0].Clear {
		t.Fatalf("egressUpdates = %+v, want one Clear update",
			broker.egressUpdates)
	}

	broker.unpublishedBoxes = nil
	broker.egressUpdates = nil
	fakeIso.Boxes[boxName] = isolator.BoxInfo{
		Name:   boxName,
		Exists: true,
		Image:  "prison/box:old2",
	}
	record := &state.ProjectRecord{
		Path: projectDir,
		Box:  &state.BoxShape{Image: "prison/box:old2"},
	}
	sess := &Session{
		Environment: env,
		Project:     project,
		Record:      record,
		BoxName:     boxName,
	}
	if _, err := sess.deleteExistingBox(
		context.Background(), record, fakeIso.Boxes[boxName]); err != nil {
		t.Fatalf("deleteExistingBox: %v", err)
	}
	if len(broker.egressUpdates) != 1 || !broker.egressUpdates[0].Clear {
		t.Fatalf("deleteExistingBox egressUpdates = %+v, want one Clear update",
			broker.egressUpdates)
	}
}

func TestTrustConfigurationRefreshesSessionAndPushesToBroker(t *testing.T) {
	t.Parallel()
	root, err := state.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	projectDir := filepath.Join(t.TempDir(), "app")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	project, err := root.Project(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	broker := &fakeBroker{}
	env := &Environment{
		Root:         root,
		Overrides:    &config.Overrides{Domain: "prison"},
		Global:       &config.Global{},
		Registry:     plugin.NewRegistry(fstest.MapFS{}, root.InmatesDir(), root.TrustDir()),
		IO:           ui.NewConsole(nil, nil, &bytes.Buffer{}),
		BrokerClient: broker,
	}
	sess := &Session{
		Environment: env,
		Directory:   projectDir,
		Project:     project,
		ConfigPath:  filepath.Join(projectDir, ProjectConfigFileName),
	}

	if _, err := sess.TrustConfiguration(
		context.Background(), []byte("not valid = [toml")); err == nil {
		t.Fatal("TrustConfiguration accepted invalid TOML")
	}
	if sess.ConfigTrusted {
		t.Fatal("ConfigTrusted = true after invalid TOML")
	}

	// Keep an existing record intact if writing the trusted copy fails.
	sess.Record = &state.ProjectRecord{
		Path:                projectDir,
		TrustedConfigSHA256: "old-hash",
	}
	blocker := filepath.Join(project.TrustedConfigCopy(), "nested")
	if err := os.MkdirAll(blocker, 0o700); err != nil {
		t.Fatal(err)
	}
	valid := []byte("[egress]\nhosts = [\"example.com\"]\n")
	if _, err := sess.TrustConfiguration(context.Background(), valid); err == nil {
		t.Fatal("TrustConfiguration succeeded despite blocked trusted copy path")
	}
	if sess.Record.TrustedConfigSHA256 != "old-hash" {
		t.Fatalf("Record.TrustedConfigSHA256 = %q after error, want old-hash",
			sess.Record.TrustedConfigSHA256)
	}
	if err := os.RemoveAll(project.TrustedConfigCopy()); err != nil {
		t.Fatal(err)
	}

	live, err := sess.TrustConfiguration(context.Background(), valid)
	if err != nil {
		t.Fatalf("TrustConfiguration: %v", err)
	}
	if !live {
		t.Fatal("appliedLive = false, want true")
	}
	if !sess.ConfigTrusted || !sess.ConfigPresent || sess.Config == nil {
		t.Fatalf("session state not updated: trusted=%v present=%v cfg=%v",
			sess.ConfigTrusted, sess.ConfigPresent, sess.Config)
	}
	if !slices.Equal(broker.updatedProjects, []string{project.ID}) {
		t.Fatalf("updatedProjects = %v, want [%s]",
			broker.updatedProjects, project.ID)
	}
}

func TestExecInteractiveRestoresCursorOnCanceledTTY(t *testing.T) {
	t.Parallel()
	fakeIso := isolatortest.New()
	ctx, cancel := context.WithCancel(context.Background())
	fakeIso.OnExec = func(_ context.Context, _ isolator.ExecSpec) (int, error) {
		cancel()
		return 130, nil
	}
	var outBuf, errBuf bytes.Buffer
	sess := &Session{
		Environment: &Environment{
			Isolator:  fakeIso,
			Overrides: &config.Overrides{Domain: "prison"},
			IO: &ui.Console{
				In:         strings.NewReader(""),
				Out:        &outBuf,
				Err:        &errBuf,
				WindowSize: func() (int, int) { return 30, 100 },
			},
			LookupEnv: func(name string) (string, bool) {
				if name == "TERM" {
					return "dumb", true
				}
				return "", false
			},
		},
		BoxName: "box-1234567890ab.prison",
	}

	err := sess.ExecInteractive(ctx, nil, "true", true)
	var exitErr *ui.ExitError
	if !errors.As(err, &exitErr) || exitErr.Status != 130 {
		t.Fatalf("ExecInteractive err = %v, want ExitError(130)", err)
	}
	if !strings.Contains(outBuf.String(), "\x1b[?25h") {
		t.Fatalf("stdout = %q, want cursor restore escape sequence",
			outBuf.String())
	}
	if errBuf.Len() != 0 {
		t.Fatalf("stderr = %q, want empty on non-terminal stdin",
			errBuf.String())
	}
}

func TestUpdateAllInmatesReloadsSessionDirectory(t *testing.T) {
	t.Parallel()
	root, err := state.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(t.TempDir(), "other-cwd")
	targetDir := filepath.Join(t.TempDir(), "target-proj")
	for _, dir := range []string{workDir, targetDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	bundled := fstest.MapFS{
		"alpha/inmate.toml": {
			Data: []byte("[inmate]\nname = \"alpha\"\n[command]\nrun = \"alpha\"\n"),
		},
		"alpha/Dockerfile": {Data: []byte("FROM ${PRISON_BASE}\n")},
		"beta/inmate.toml": {
			Data: []byte("[inmate]\nname = \"beta\"\n[command]\nrun = \"beta\"\n"),
		},
		"beta/Dockerfile": {Data: []byte("FROM ${PRISON_BASE}\n")},
	}
	defaultInmates := []string{"alpha"}
	env := &Environment{
		Root:      root,
		WorkDir:   workDir,
		Overrides: &config.Overrides{Domain: "prison", Image: "custom:test"},
		Global: &config.Global{
			Prison: config.GlobalPrison{Inmates: &defaultInmates},
		},
		Registry: plugin.NewRegistry(
			bundled, root.InmatesDir(), root.TrustDir()),
		IO: ui.NewConsole(nil, nil, &bytes.Buffer{}),
	}

	targetSession, err := env.Open(targetDir)
	if err != nil {
		t.Fatalf("Open(targetDir): %v", err)
	}
	cfg := []byte("[prison]\ninmates = [\"beta\"]\n")
	if err := os.WriteFile(
		filepath.Join(targetDir, ProjectConfigFileName), cfg, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := targetSession.TrustConfiguration(
		context.Background(), cfg); err != nil {
		t.Fatalf("TrustConfiguration: %v", err)
	}

	result, err := targetSession.UpdateAllInmates(context.Background(), nil)
	if err != nil {
		t.Fatalf("UpdateAllInmates: %v", err)
	}
	if !result.SkippedRebuild {
		t.Fatalf("SkippedRebuild = false, want true")
	}
	revisions, err := root.InmateRevisions()
	if err != nil {
		t.Fatal(err)
	}
	if revisions["beta"] != 1 || revisions["alpha"] != 0 {
		t.Fatalf("revisions = %v, want beta=1 alpha=0", revisions)
	}
}

func TestReadBrokerLogFallsBackToLogFileWhenBrokerErrors(t *testing.T) {
	t.Parallel()
	root, err := state.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	entry := brokerlog.Entry{
		Time:    time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Kind:    brokerlog.KindRoute,
		Project: "abcd12345678",
		Secret:  "api-key",
		Method:  "POST",
		Path:    "/v1/messages",
		Status:  200,
	}
	line, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		root.BrokerLog(), append(line, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	env := &Environment{
		Root: root,
		BrokerClient: &fakeBroker{
			logErr: errors.New("broker stopped"),
		},
	}
	entries, err := env.ReadBrokerLog(context.Background(), control.LogQuery{
		Project: "abcd12345678",
		Secret:  "api-key",
	})
	if err != nil {
		t.Fatalf("ReadBrokerLog: %v", err)
	}
	if len(entries) != 1 || entries[0].Secret != "api-key" {
		t.Fatalf("entries = %+v, want one api-key entry", entries)
	}
}
