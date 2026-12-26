package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"prison/internal/checkpoint"
	"prison/internal/config"
	"prison/internal/isolator"
	"prison/internal/isolator/isolatortest"
	"prison/internal/plugin"
	"prison/internal/session"
	"prison/internal/state"
)

func newPruneTestEnvironment(
	t *testing.T, iso isolator.Isolator,
) (*session.Environment, *state.Root) {
	t.Helper()
	root, err := state.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	assets := fstest.MapFS{
		"images/base/Dockerfile":   {Data: []byte("FROM ${PRISON_FOUNDATION}\n")},
		"images/base/prison-guest": {Data: []byte("guest")},
		"plugins/inmates/claude-code/inmate.toml": {
			Data: []byte("[inmate]\nname = \"claude-code\"\ndescription = \"claude\"\n[command]\nrun = \"claude\"\n"),
		},
		"plugins/inmates/claude-code/Dockerfile": {
			Data: []byte("FROM ${PRISON_BASE}\n"),
		},
	}
	bundled := fstest.MapFS{
		"claude-code/inmate.toml": assets["plugins/inmates/claude-code/inmate.toml"],
		"claude-code/Dockerfile":  assets["plugins/inmates/claude-code/Dockerfile"],
	}
	inmates := []string{"claude-code"}
	env := &session.Environment{
		Assets:  assets,
		Version: "test",
		Overrides: &config.Overrides{
			Domain:     "prison",
			Network:    "prison",
			BrokerPort: 8787,
		},
		Global: &config.Global{
			Prison: config.GlobalPrison{Inmates: &inmates},
		},
		Root:     root,
		Isolator: iso,
		Registry: plugin.NewRegistry(bundled, root.InmatesDir(), root.TrustDir()),
		HostUID:  501,
		HostGID:  501,
		HomeDir:  t.TempDir(),
	}
	return env, root
}

func TestPruneRemovesStaleImagesBuilderCheckpointsAndOrphanedState(t *testing.T) {
	fake := isolatortest.New()
	fake.BuilderPresent = true
	env, root := newPruneTestEnvironment(t, fake)

	// 1. Live project with no active box (e.g. user ran `prison rm`).
	liveDir := filepath.Join(t.TempDir(), "live")
	if err := os.MkdirAll(liveDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(liveDir, "hello.txt"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	liveProject, err := root.Project(liveDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := liveProject.SaveRecord(&state.ProjectRecord{
		Path:    liveDir,
		Created: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	liveSession, err := env.Open(liveDir)
	if err != nil {
		t.Fatal(err)
	}
	livePlan, err := liveSession.ImagePlan(nil)
	if err != nil {
		t.Fatal(err)
	}
	activeBase := livePlan.Steps[0].Tag
	activeFinal := livePlan.Final

	// Create and remove a checkpoint so an unreferenced blob exists.
	store, err := checkpoint.Open(liveProject.CheckpointsDir(), liveDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	taken, _, err := store.TakeWithOptions("first", checkpoint.TakeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Remove(taken.ID); err != nil {
		t.Fatal(err)
	}

	// 2. Orphaned project whose directory was deleted and still had a stopped box
	// pinning an old `prison/box:orphanimg` image.
	goneDir := filepath.Join(t.TempDir(), "deleted-project")
	if err := os.MkdirAll(goneDir, 0o755); err != nil {
		t.Fatal(err)
	}
	goneProject, err := root.Project(goneDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := goneProject.SaveRecord(&state.ProjectRecord{
		Path:    goneDir,
		Created: time.Now(),
		Box:     &state.BoxShape{Image: "prison/box:orphanimg"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(goneDir); err != nil {
		t.Fatal(err)
	}
	orphanBoxName := goneProject.BoxName("prison")
	fake.Boxes[orphanBoxName] = isolator.BoxInfo{
		Name:    orphanBoxName,
		Exists:  true,
		Running: false,
		Image:   "prison/box:orphanimg",
	}

	// 3. Running box pinning `prison/box:runningimg`.
	fake.Boxes["active-111111111111.prison"] = isolator.BoxInfo{
		Name:    "active-111111111111.prison",
		Exists:  true,
		Running: true,
		Image:   "prison/box:runningimg",
	}

	fake.AddImages(
		"docker.io/library/alpine:latest",
		"postgres:16",
		activeBase,
		activeFinal,
		"prison/base:stale0000000",
		"prison/box:stale1111111",
		"prison/box:orphanimg",
		"prison/box:runningimg",
	)

	// Dry-run leaves everything untouched.
	var dryOut bytes.Buffer
	err = runPruneWithEnvironment(context.Background(), env, pruneOptions{
		builder:         true,
		dryRun:          true,
		stdinIsTerminal: func() bool { return false },
		confirm:         func(string) bool { return false },
	}, &dryOut)
	if err != nil {
		t.Fatalf("prune --dry-run: %v", err)
	}
	if len(fake.DeletedImages) != 0 || len(fake.DeletedBoxes) != 0 || fake.DeletedBuilder != 0 {
		t.Fatalf("dry-run mutated isolator: images=%v boxes=%v builder=%d",
			fake.DeletedImages, fake.DeletedBoxes, fake.DeletedBuilder)
	}
	for _, want := range []string{
		"would remove box " + orphanBoxName,
		"would remove state " + goneProject.ID,
		"would remove image prison/base:stale0000000",
		"would remove image prison/box:stale1111111",
		"would remove the image builder if present",
		"would remove 1 checkpoint object(s)",
	} {
		if !strings.Contains(dryOut.String(), want) {
			t.Errorf("dry-run output missing %q:\n%s", want, dryOut.String())
		}
	}

	// Real prune with `--yes` removes orphaned state + box first, freeing
	// `prison/box:orphanimg` in the same pass while keeping live and non-prison images.
	var out bytes.Buffer
	err = runPruneWithEnvironment(context.Background(), env, pruneOptions{
		builder:         true,
		assumeYes:       true,
		stdinIsTerminal: func() bool { return false },
		confirm:         func(string) bool { return false },
	}, &out)
	if err != nil {
		t.Fatalf("prune --yes: %v", err)
	}
	if _, statErr := os.Stat(goneProject.Dir); !os.IsNotExist(statErr) {
		t.Errorf("orphaned state %s still exists", goneProject.Dir)
	}
	if !slices.Equal(fake.DeletedBoxes, []string{orphanBoxName}) {
		t.Errorf("DeletedBoxes = %v, want [%s]", fake.DeletedBoxes, orphanBoxName)
	}
	wantDeleted := []string{
		"prison/base:stale0000000",
		"prison/box:orphanimg",
		"prison/box:stale1111111",
	}
	if !slices.Equal(fake.DeletedImages, wantDeleted) {
		t.Errorf("DeletedImages = %v, want %v", fake.DeletedImages, wantDeleted)
	}
	wantKept := []string{
		"docker.io/library/alpine:latest",
		"postgres:16",
		activeBase,
		activeFinal,
		"prison/box:runningimg",
	}
	if !slices.Equal(fake.ImageList(), wantKept) {
		t.Errorf("remaining images = %v, want %v", fake.ImageList(), wantKept)
	}
	if fake.DeletedBuilder != 1 {
		t.Errorf("DeletedBuilder = %d, want 1", fake.DeletedBuilder)
	}
	if !strings.Contains(out.String(), "removed 1 checkpoint object(s)") {
		t.Errorf("output missing checkpoint prune:\n%s", out.String())
	}

	// Second run has nothing left to prune.
	out.Reset()
	if err := runPruneWithEnvironment(context.Background(), env, pruneOptions{
		builder:         true,
		assumeYes:       true,
		stdinIsTerminal: func() bool { return false },
		confirm:         func(string) bool { return false },
	}, &out); err != nil {
		t.Fatalf("second prune: %v", err)
	}
	if strings.TrimSpace(out.String()) != "nothing to prune" {
		t.Errorf("second prune output = %q, want nothing to prune", out.String())
	}

	// `prison prune --all` also drops cached images of boxless projects while
	// preserving `prison/box:runningimg` and non-prison images.
	fake.DeletedImages = nil
	out.Reset()
	if err := runPruneWithEnvironment(context.Background(), env, pruneOptions{
		all:             true,
		builder:         true,
		assumeYes:       true,
		stdinIsTerminal: func() bool { return false },
		confirm:         func(string) bool { return false },
	}, &out); err != nil {
		t.Fatalf("prune --all: %v", err)
	}
	if !slices.Equal(fake.ImageList(), []string{
		"docker.io/library/alpine:latest",
		"postgres:16",
		"prison/box:runningimg",
	}) {
		t.Errorf("remaining images after --all = %v", fake.ImageList())
	}
}
