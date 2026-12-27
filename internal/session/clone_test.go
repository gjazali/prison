package session

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"prison"
	"prison/internal/config"
	"prison/internal/isolator"
	"prison/internal/isolator/isolatortest"
	"prison/internal/plugin"
	"prison/internal/state"
)

func newTestEnvironment(t *testing.T, global *config.Global) *Environment {
	t.Helper()
	root, err := state.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	bundled, err := fs.Sub(prison.Assets, prison.BundledInmatesDir)
	if err != nil {
		t.Fatal(err)
	}
	if global == nil {
		global = &config.Global{}
	}
	return &Environment{
		Assets: prison.Assets,
		Overrides: &config.Overrides{
			Domain:     "prison",
			Network:    "prison",
			BrokerPort: 8787,
		},
		Global:   global,
		Root:     root,
		Registry: plugin.NewRegistry(bundled, root),
		HostUID:  501,
		HostGID:  501,
		HomeDir:  t.TempDir(),
	}
}

func TestResolveBoxArgumentSupportsSlugIDBoxNameAndEnv(t *testing.T) {
	env := newTestEnvironment(t, nil)

	first, err := env.Root.NewHostlessProject("tool")
	if err != nil {
		t.Fatal(err)
	}
	if err := first.SaveRecord(&state.ProjectRecord{
		Slug:          "tool",
		Source:        "https://example.com/tool.tar.gz",
		WorkspaceMode: state.WorkspaceModeHostless,
		Created:       time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	other, err := env.Root.NewHostlessProject("alpha")
	if err != nil {
		t.Fatal(err)
	}
	if err := other.SaveRecord(&state.ProjectRecord{
		Slug:          "alpha",
		WorkspaceMode: state.WorkspaceModeHostless,
		Created:       time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	fullBox := first.BoxName("prison")
	withoutDomain := strings.TrimSuffix(fullBox, ".prison")
	for _, query := range []string{fullBox, withoutDomain, first.ID, "tool"} {
		resolved, err := env.ResolveBoxArgument(query)
		if err != nil {
			t.Fatalf("ResolveBoxArgument(%q) = %v", query, err)
		}
		if resolved.ID != first.ID {
			t.Fatalf("ResolveBoxArgument(%q) = %s, want %s",
				query, resolved.ID, first.ID)
		}
	}

	env.Overrides.Box = "alpha"
	resolved, err := env.ResolveBoxArgument("")
	if err != nil || resolved.ID != other.ID {
		t.Fatalf("ResolveBoxArgument(\"\") with PRISON_BOX = %v, %v; want %s",
			resolved, err, other.ID)
	}
	env.Overrides.Box = ""

	second, err := env.Root.NewHostlessProject("tool")
	if err != nil {
		t.Fatal(err)
	}
	if err := second.SaveRecord(&state.ProjectRecord{
		Slug:          "tool",
		WorkspaceMode: state.WorkspaceModeHostless,
		Created:       time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	_, err = env.ResolveBoxArgument("tool")
	if err == nil {
		t.Fatal("ResolveBoxArgument(ambiguous slug) = nil, want error")
	}
	if !strings.Contains(err.Error(), first.BoxName("prison")) ||
		!strings.Contains(err.Error(), second.BoxName("prison")) {
		t.Fatalf("ambiguous error = %q, want both full box names", err.Error())
	}

	if _, err := env.ResolveBoxArgument("missing"); err == nil {
		t.Fatal("ResolveBoxArgument(missing) = nil, want error")
	}
}

func TestOpenProjectAndOpenTargetHostless(t *testing.T) {
	inmates := []string{"codex"}
	env := newTestEnvironment(t, &config.Global{
		Prison: config.GlobalPrison{Inmates: &inmates},
	})
	project, err := env.Root.NewHostlessProject("suspect")
	if err != nil {
		t.Fatal(err)
	}
	if err := project.SaveRecord(&state.ProjectRecord{
		Slug:          "suspect",
		Source:        "https://example.com/suspect.zip",
		WorkspaceMode: state.WorkspaceModeHostless,
		Created:       time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	opened, err := env.OpenTarget("suspect")
	if err != nil {
		t.Fatalf("OpenTarget(suspect): %v", err)
	}
	if !opened.IsHostlessProject() || !opened.IsHostlessMode() {
		t.Fatalf("IsHostlessProject=%v IsHostlessMode=%v, want true true",
			opened.IsHostlessProject(), opened.IsHostlessMode())
	}
	if opened.Directory != "" || opened.ConfigPath != "" || opened.ConfigPresent {
		t.Fatalf("hostless session has host paths: dir=%q cfg=%q present=%v",
			opened.Directory, opened.ConfigPath, opened.ConfigPresent)
	}
	if opened.BoxName != project.BoxName("prison") {
		t.Fatalf("BoxName = %q, want %q", opened.BoxName, project.BoxName("prison"))
	}
	if !slices.Equal(opened.InmateNames, []string{"codex"}) {
		t.Fatalf("InmateNames = %v, want [codex]", opened.InmateNames)
	}
}

func TestCloneModeMountsDisksEnvironmentAndPrepare(t *testing.T) {
	env := newTestEnvironment(t, nil)
	projectDir := t.TempDir()
	hooksDir := filepath.Join(projectDir, ".git", "hooks")
	if err := os.MkdirAll(hooksDir, 0o755); err != nil {
		t.Fatal(err)
	}
	project, err := env.Root.Project(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	record := &state.ProjectRecord{
		Path:          projectDir,
		WorkspaceMode: state.WorkspaceModeHostless,
		Created:       time.Now(),
	}
	if err := project.SaveRecord(record); err != nil {
		t.Fatal(err)
	}

	diskSize := "128M"
	s := &Session{
		Environment: env,
		Directory:   projectDir,
		Project:     project,
		Record:      record,
		BoxName:     project.BoxName("prison"),
		Config: &config.Project{
			Box: config.ProjectBox{
				Shadow: []string{"node_modules"},
				Disk:   &diskSize,
			},
		},
		Inmates: []*plugin.Inmate{{
			Name: "codex",
			Manifest: plugin.Manifest{
				Persist: plugin.PersistTable{Paths: []string{"/home/dev/.codex"}},
			},
		}},
	}

	if !s.IsHostlessMode() {
		t.Fatal("IsHostlessMode() = false, want true")
	}
	if got := s.ShadowPaths(); len(got) != 0 {
		t.Fatalf("ShadowPaths() = %v, want empty in hostless mode", got)
	}
	disks := s.Disks()
	wantDisks := []isolator.DiskMount{{
		Source: project.WorkspaceDisk(),
		Target: WorkspaceDir,
	}}
	if !slices.Equal(disks, wantDisks) {
		t.Fatalf("Disks() = %+v, want %+v", disks, wantDisks)
	}
	for _, mount := range s.Mounts([]string{"node_modules"}) {
		if mount.Target == WorkspaceDir ||
			strings.HasPrefix(mount.Target, WorkspaceDir+"/") {
			t.Fatalf("clone Mounts() unexpectedly contains workspace mount: %+v", mount)
		}
	}
	envVars := s.CreationEnvironment("tok", false, s.PersistPaths())
	for _, assignment := range envVars {
		if strings.HasPrefix(assignment, "PRISON_READ_ONLY_FILES=") {
			t.Fatalf("clone CreationEnvironment() unexpectedly set %s", assignment)
		}
	}

	if err := s.prepareDirectories(nil); err != nil {
		t.Fatalf("prepareDirectories(): %v", err)
	}
	info, err := os.Stat(project.WorkspaceDisk())
	if err != nil {
		t.Fatalf("WorkspaceDisk missing: %v", err)
	}
	if info.Size() != 128<<20 {
		t.Fatalf("WorkspaceDisk size = %d, want %d", info.Size(), 128<<20)
	}
	if _, err := os.Stat(project.ShadowDir("node_modules")); !os.IsNotExist(err) {
		t.Fatalf("ShadowDir unexpectedly created in hostless mode: err=%v", err)
	}
	if _, err := os.Stat(project.MiseDir()); err != nil {
		t.Fatalf("MiseDir missing: %v", err)
	}

	hostless, err := env.Root.NewHostlessProject("clean")
	if err != nil {
		t.Fatal(err)
	}
	hostlessRecord := &state.ProjectRecord{
		Slug:          "clean",
		WorkspaceMode: state.WorkspaceModeHostless,
		Created:       time.Now(),
	}
	hostlessSession := &Session{
		Environment: env,
		Project:     hostless,
		Record:      hostlessRecord,
	}
	if err := hostlessSession.prepareDirectories(nil); err != nil {
		t.Fatalf("hostless prepareDirectories(): %v", err)
	}
	if _, err := os.Stat(hostless.EmptyDir()); !os.IsNotExist(err) {
		t.Fatalf("hostless EmptyDir unexpectedly created: err=%v", err)
	}
	if _, err := os.Stat(hostless.WorkspaceDisk()); err != nil {
		t.Fatalf("hostless WorkspaceDisk missing: %v", err)
	}
}

func TestCloneModeSkipsGlobalMCPUnlessAllowed(t *testing.T) {
	global := &config.Global{
		MCP: config.MCPConfig{
			Servers: []config.MCPServer{{
				Name: "global-linear",
				URL:  "https://mcp.linear.app/mcp",
			}},
		},
	}
	env := newTestEnvironment(t, global)
	project, err := env.Root.NewHostlessProject("untrusted")
	if err != nil {
		t.Fatal(err)
	}
	record := &state.ProjectRecord{
		Slug:          "untrusted",
		WorkspaceMode: state.WorkspaceModeHostless,
		Created:       time.Now(),
	}
	if err := project.SaveRecord(record); err != nil {
		t.Fatal(err)
	}
	inmate := &plugin.Inmate{
		Name: "claude-code",
		Manifest: plugin.Manifest{
			Persist: plugin.PersistTable{Paths: []string{"/home/dev/.claude"}},
			MCP: &plugin.MCPTable{
				File:   ".claude.json",
				Format: "claude-code",
				Key:    "mcpServers",
			},
		},
	}

	s := &Session{
		Environment: env,
		Project:     project,
		Record:      record,
		Inmates:     []*plugin.Inmate{inmate},
	}
	if got := s.ActiveMCPServers(); len(got) != 0 {
		t.Fatalf("clone ActiveMCPServers() = %+v, want empty", got)
	}
	s.reconcileMCP(s.Inmates)
	if len(record.ManagedMCP) != 0 {
		t.Fatalf("clone ManagedMCP = %+v, want empty", record.ManagedMCP)
	}

	s.AllowGlobalMCP = true
	got := s.ActiveMCPServers()
	if len(got) != 1 || got[0].Name != "global-linear" {
		t.Fatalf("allowed ActiveMCPServers() = %+v, want global-linear", got)
	}
	if err := os.MkdirAll(s.PersistedHome(inmate), 0o700); err != nil {
		t.Fatal(err)
	}
	s.reconcileMCP(s.Inmates)
	if !slices.Equal(record.ManagedMCP["claude-code"], []string{"global-linear"}) {
		t.Fatalf("allowed ManagedMCP = %+v, want [global-linear]", record.ManagedMCP)
	}
}

func TestCloneModePortsDefaultsAndPersistence(t *testing.T) {
	env := newTestEnvironment(t, nil)
	project, err := env.Root.NewHostlessProject("web")
	if err != nil {
		t.Fatal(err)
	}
	record := &state.ProjectRecord{
		Slug:          "web",
		WorkspaceMode: state.WorkspaceModeHostless,
		Created:       time.Now(),
	}
	s := &Session{
		Environment: env,
		Project:     project,
		Record:      record,
	}

	ports, err := s.ResolvePorts()
	if err != nil {
		t.Fatalf("ResolvePorts() = %v", err)
	}
	if len(ports) != 0 {
		t.Fatalf("default clone ResolvePorts() = %+v, want empty", ports)
	}

	explicit := []int{3000, 8080}
	s.ExplicitPorts = &explicit
	ports, err = s.ResolvePorts()
	if err != nil {
		t.Fatalf("ResolvePorts(explicit) = %v", err)
	}
	want := []isolator.PortMapping{
		{Host: 3000, Guest: 3000},
		{Host: 8080, Guest: 8080},
	}
	if !slices.Equal(ports, want) {
		t.Fatalf("explicit ResolvePorts() = %+v, want %+v", ports, want)
	}

	// Recorded box ports persist on restart when --port is omitted.
	s.ExplicitPorts = nil
	record.Box = &state.BoxShape{
		Workspace: state.WorkspaceModeHostless,
		Ports:     [][2]int{{3000, 3000}},
	}
	ports, err = s.ResolvePorts()
	if err != nil {
		t.Fatalf("ResolvePorts(recorded) = %v", err)
	}
	wantRecorded := []isolator.PortMapping{{Host: 3000, Guest: 3000}}
	if !slices.Equal(ports, wantRecorded) {
		t.Fatalf("recorded ResolvePorts() = %+v, want %+v", ports, wantRecorded)
	}

	// Empty PRISON_PORTS clears recorded ports explicitly.
	cleared := []int{}
	s.Overrides.Ports = &cleared
	ports, err = s.ResolvePorts()
	if err != nil || len(ports) != 0 {
		t.Fatalf("cleared ResolvePorts() = %+v, %v; want empty", ports, err)
	}

	// Switching a mount box to hostless mode does not inherit mount default ports.
	s.Overrides.Ports = nil
	record.Box = &state.BoxShape{
		Ports: [][2]int{{40000, 3000}, {40001, 5173}},
	}
	ports, err = s.ResolvePorts()
	if err != nil || len(ports) != 0 {
		t.Fatalf("mount-to-clone ResolvePorts() = %+v, %v; want empty",
			ports, err)
	}

	deduped, err := normalizeExplicitPorts([]int{3000, 8080, 3000})
	if err != nil || !slices.Equal(deduped, []int{3000, 8080}) {
		t.Fatalf("normalizeExplicitPorts() = %v, %v; want [3000 8080]",
			deduped, err)
	}
	if _, err := normalizeExplicitPorts([]int{0}); err == nil {
		t.Fatal("normalizeExplicitPorts([0]) = nil error, want error")
	}
}

func TestEnsureRecordPreservesExistingBoxWorkspaceMode(t *testing.T) {
	env := newTestEnvironment(t, nil)
	projectDir := t.TempDir()
	project, err := env.Root.Project(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	hostlessMode := state.WorkspaceModeHostless
	env.Overrides.Workspace = &hostlessMode
	legacyRecord := &state.ProjectRecord{
		Path:    projectDir,
		Created: time.Now(),
		Box:     &state.BoxShape{Image: "prison/box:old"},
	}
	if err := project.SaveRecord(legacyRecord); err != nil {
		t.Fatal(err)
	}
	s := &Session{
		Environment: env,
		Directory:   projectDir,
		Project:     project,
		Record:      legacyRecord,
	}
	saved, err := s.ensureRecord()
	if err != nil {
		t.Fatalf("ensureRecord(): %v", err)
	}
	if saved.WorkspaceMode != "" {
		t.Fatalf("WorkspaceMode = %q, want empty until box is recreated",
			saved.WorkspaceMode)
	}
}

func TestDescribeShapeDriftWorkspaceAndDisk(t *testing.T) {
	base := &state.BoxShape{
		Image:   "prison/box:1",
		CPUs:    4,
		Memory:  "8G",
		Network: "prison",
	}
	if drift := DescribeShapeDrift(base, base); len(drift) != 0 {
		t.Fatalf("legacy mount shape drift = %v, want none", drift)
	}

	hostless64 := &state.BoxShape{
		Image:     "prison/box:1",
		CPUs:      4,
		Memory:    "8G",
		Network:   "prison",
		Workspace: state.WorkspaceModeHostless,
		Disk:      "64G",
	}
	drift := DescribeShapeDrift(base, hostless64)
	want := []string{"the workspace mode changed from mount to hostless"}
	if !slices.Equal(drift, want) {
		t.Fatalf("mount->hostless drift = %v, want %v", drift, want)
	}

	hostless128 := *hostless64
	hostless128.Disk = "128G"
	drift = DescribeShapeDrift(hostless64, &hostless128)
	want = []string{"the workspace disk changed from 64G to 128G"}
	if !slices.Equal(drift, want) {
		t.Fatalf("disk drift = %v, want %v", drift, want)
	}
}

func TestActiveImageTagsAndOrphansForHostlessProjects(t *testing.T) {
	env := newTestEnvironment(t, nil)
	env.Isolator = isolatortest.New()

	project, err := env.Root.NewHostlessProject("sandbox")
	if err != nil {
		t.Fatal(err)
	}
	if err := project.SaveRecord(&state.ProjectRecord{
		Slug:          "sandbox",
		Source:        "https://example.com/archive.tar.gz",
		WorkspaceMode: state.WorkspaceModeHostless,
		Created:       time.Now(),
		Box:           &state.BoxShape{Image: "prison/box:hostless-1"},
	}); err != nil {
		t.Fatal(err)
	}

	active, err := env.ActiveImageTags(context.Background(), true)
	if err != nil {
		t.Fatalf("ActiveImageTags: %v", err)
	}
	if !active["prison/box:hostless-1"] {
		t.Fatalf("ActiveImageTags = %v, want prison/box:hostless-1 retained", active)
	}

	orphans, err := env.OrphanedProjects(context.Background())
	if err != nil {
		t.Fatalf("OrphanedProjects: %v", err)
	}
	if len(orphans) != 0 {
		t.Fatalf("OrphanedProjects = %+v, want empty for hostless project", orphans)
	}
}

func TestActiveImageTagsIgnoresImageOverrideAvoidsCreatesAndFailsClosed(
	t *testing.T,
) {
	env := newTestEnvironment(t, nil)
	env.Isolator = isolatortest.New()

	// This state directory contains only `project.json` and no subdirectories.
	projectDir := filepath.Join(t.TempDir(), "app")
	if err := os.MkdirAll(projectDir, 0o755); err != nil {
		t.Fatal(err)
	}
	realProjectDir, err := filepath.EvalSymlinks(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	projectID := state.ProjectID(realProjectDir)
	stateDir := filepath.Join(env.Root.ProjectsDir(), projectID)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	project, err := env.Root.ProjectByID(projectID)
	if err != nil {
		t.Fatal(err)
	}
	if err := project.SaveRecord(&state.ProjectRecord{
		Path:    realProjectDir,
		Created: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	opened, err := env.OpenProject(project)
	if err != nil {
		t.Fatalf("OpenProject: %v", err)
	}
	plan, err := opened.ImagePlan(nil)
	if err != nil {
		t.Fatalf("ImagePlan: %v", err)
	}

	// Caller overrides for image, inmates, and foundation do not alter other
	// projects' active image sets.
	callerInmates := []string{"codex"}
	env.Overrides.Image = "custom/override:latest"
	env.Overrides.Inmates = &callerInmates
	env.Overrides.Foundation = "debian:bookworm-slim"

	active, err := env.ActiveImageTags(context.Background(), true)
	if err != nil {
		t.Fatalf("ActiveImageTags: %v", err)
	}
	if !active[plan.Final] {
		t.Fatalf("ActiveImageTags = %v, want planned final tag %q despite overrides",
			active, plan.Final)
	}
	if _, statErr := os.Stat(project.EmptyDir()); !os.IsNotExist(statErr) {
		t.Fatalf("ActiveImageTags created %s during inspection", project.EmptyDir())
	}

	// Corrupt `project.json` fails closed and returns an error.
	brokenDir := filepath.Join(env.Root.ProjectsDir(), "deadbeef0001")
	if err := os.MkdirAll(brokenDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join(brokenDir, "project.json"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := env.ActiveImageTags(context.Background(), true); err == nil {
		t.Fatal("ActiveImageTags = nil error for corrupt project.json, want error")
	}
}

func TestCreateOrStartBoxPassesDisksInCloneMode(t *testing.T) {
	env := newTestEnvironment(t, nil)
	project, err := env.Root.NewHostlessProject("diskbox")
	if err != nil {
		t.Fatal(err)
	}
	record := &state.ProjectRecord{
		Slug:          "diskbox",
		WorkspaceMode: state.WorkspaceModeHostless,
		Created:       time.Now(),
	}
	if err := project.SaveRecord(record); err != nil {
		t.Fatal(err)
	}

	fake := isolatortest.New()
	env.Isolator = fake

	s := &Session{
		Environment: env,
		Project:     project,
		Record:      record,
		BoxName:     project.BoxName("prison"),
	}
	created, err := s.createOrStartBox(context.Background(), record, boxSpec{
		ImageTag: "prison/box:test",
	})
	if err != nil || !created {
		t.Fatalf("createOrStartBox = %v, %v; want true, nil", created, err)
	}
	if len(fake.CreatedSpecs) != 1 {
		t.Fatalf("CreatedSpecs = %d, want 1", len(fake.CreatedSpecs))
	}
	captured := fake.CreatedSpecs[0]
	wantDisks := []isolator.DiskMount{{
		Source: project.WorkspaceDisk(),
		Target: WorkspaceDir,
	}}
	if !slices.Equal(captured.Disks, wantDisks) {
		t.Fatalf("CreateSpec.Disks = %+v, want %+v", captured.Disks, wantDisks)
	}
	if record.Box == nil || record.Box.Workspace != state.WorkspaceModeHostless ||
		record.Box.Disk != config.DefaultWorkspaceDisk {
		t.Fatalf("record.Box = %+v, want hostless 64G", record.Box)
	}
}
