package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolveInmates(t *testing.T) {
	cases := []struct {
		name      string
		overrides *Overrides
		project   *Project
		global    *Global
		want      string
	}{
		{
			name:      "the variable comes first",
			overrides: &Overrides{Inmates: pointerTo([]string{"from-env"})},
			project:   projectWithInmates("from-project"),
			global:    globalWithInmates("from-global"),
			want:      "from-env",
		},
		{
			name:      "an empty variable",
			overrides: &Overrides{Inmates: pointerTo([]string{})},
			project:   projectWithInmates("from-project"),
			global:    globalWithInmates("from-global"),
			want:      "",
		},
		{
			name:      "a trusted project beats the global file",
			overrides: &Overrides{},
			project:   projectWithInmates("from-project"),
			global:    globalWithInmates("from-global"),
			want:      "from-project",
		},
		{
			name:      "an empty project list",
			overrides: &Overrides{},
			project:   projectWithInmates(),
			global:    globalWithInmates("from-global"),
			want:      "",
		},
		{
			name:      "an untrusted project falls through",
			overrides: &Overrides{},
			project:   nil,
			global:    globalWithInmates("from-global"),
			want:      "from-global",
		},
		{
			name:      "no value anywhere",
			overrides: &Overrides{},
			project:   &Project{},
			global:    &Global{},
			want:      "",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			got := ResolveInmates(testCase.overrides, testCase.project,
				testCase.global)
			if strings.Join(got, ",") != testCase.want {
				t.Errorf("ResolveInmates = %v, want %q", got, testCase.want)
			}
		})
	}
}

func TestResolveBoxShape(t *testing.T) {
	project := &Project{}
	project.Box.CPUs = pointerTo(2)
	project.Box.Memory = pointerTo("2G")
	project.Box.Workspace = pointerTo("hostless")
	project.Box.Disk = pointerTo("32G")
	project.Box.Sudo = pointerTo(true)

	empty := &Overrides{}
	if got := ResolveCPUs(empty, nil); got != DefaultCPUs {
		t.Errorf("ResolveCPUs = %d, want %d", got, DefaultCPUs)
	}
	if got := ResolveMemory(empty, nil); got != DefaultMemory {
		t.Errorf("ResolveMemory = %q, want %q",
			got, DefaultMemory)
	}
	if got, explicit := ResolveWorkspaceMode(empty, nil); got != DefaultWorkspaceMode || explicit {
		t.Errorf("ResolveWorkspaceMode = %q, %v; want %q, false",
			got, explicit, DefaultWorkspaceMode)
	}
	if got, explicit := ResolveWorkspaceDisk(empty, nil); got != DefaultWorkspaceDisk || explicit {
		t.Errorf("ResolveWorkspaceDisk = %q, %v; want %q, false",
			got, explicit, DefaultWorkspaceDisk)
	}
	if ResolveSudo(empty, nil) {
		t.Errorf("ResolveSudo = true, want false")
	}

	if got := ResolveCPUs(empty, project); got != 2 {
		t.Errorf("ResolveCPUs = %d, want 2", got)
	}
	if got := ResolveMemory(empty, project); got != "2G" {
		t.Errorf("ResolveMemory = %q, want 2G", got)
	}
	if got, explicit := ResolveWorkspaceMode(empty, project); got != "hostless" || !explicit {
		t.Errorf("ResolveWorkspaceMode = %q, %v; want hostless, true",
			got, explicit)
	}
	if got, explicit := ResolveWorkspaceDisk(empty, project); got != "32G" || !explicit {
		t.Errorf("ResolveWorkspaceDisk = %q, %v; want 32G, true",
			got, explicit)
	}
	if !ResolveSudo(empty, project) {
		t.Errorf("ResolveSudo = false, want true")
	}

	overrides := &Overrides{
		CPUs:      pointerTo(16),
		Memory:    pointerTo("32G"),
		Workspace: pointerTo("mount"),
		Disk:      pointerTo("128G"),
		Sudo:      pointerTo(false),
	}
	if got := ResolveCPUs(overrides, project); got != 16 {
		t.Errorf("ResolveCPUs = %d, want 16", got)
	}
	if got := ResolveMemory(overrides, project); got != "32G" {
		t.Errorf("ResolveMemory = %q, want 32G", got)
	}
	if got, explicit := ResolveWorkspaceMode(overrides, project); got != "mount" || !explicit {
		t.Errorf("ResolveWorkspaceMode = %q, %v; want mount, true",
			got, explicit)
	}
	if got, explicit := ResolveWorkspaceDisk(overrides, project); got != "128G" || !explicit {
		t.Errorf("ResolveWorkspaceDisk = %q, %v; want 128G, true",
			got, explicit)
	}
	if ResolveSudo(overrides, project) {
		t.Errorf("ResolveSudo = true, want false")
	}
}

func TestParseSizeBytes(t *testing.T) {
	got, err := ParseSizeBytes("64M")
	if err != nil || got != 64<<20 {
		t.Fatalf("ParseSizeBytes(64M) = %d, %v", got, err)
	}
	got, err = ParseSizeBytes("64G")
	if err != nil || got != 64<<30 {
		t.Fatalf("ParseSizeBytes(64G) = %d, %v", got, err)
	}
	for _, bad := range []string{"", "0G", "64", "64T", "9999999999999999G"} {
		if _, err := ParseSizeBytes(bad); err == nil {
			t.Errorf("ParseSizeBytes(%q) = nil error, want error", bad)
		}
	}
}

func TestResolvePorts(t *testing.T) {
	project := &Project{}
	project.Box.Ports = pointerTo([]int{4000})

	ports, explicit := ResolvePorts(&Overrides{}, nil)
	if len(ports) != len(DefaultPorts) || explicit {
		t.Errorf("ResolvePorts = %v, %v, want the defaults, false",
			ports, explicit)
	}
	ports, explicit = ResolvePorts(&Overrides{}, project)
	if len(ports) != 1 || ports[0] != 4000 || !explicit {
		t.Errorf("ResolvePorts = %v, %v, want [4000], true", ports, explicit)
	}
	ports, explicit = ResolvePorts(&Overrides{Ports: pointerTo([]int{})}, project)
	if len(ports) != 0 || !explicit {
		t.Errorf("ResolvePorts = %v, %v, want [], true",
			ports, explicit)
	}
}

func TestResolvePortsDoesNotShareTheDefault(t *testing.T) {
	ports, _ := ResolvePorts(&Overrides{}, nil)
	ports[0] = 1
	again, _ := ResolvePorts(&Overrides{}, nil)
	if again[0] != DefaultPorts[0] {
		t.Errorf("ResolvePorts = %v, want the defaults", again)
	}
}

func TestResolvePager(t *testing.T) {
	global := &Global{}
	global.Checkpoint.Pager = pointerTo("more")
	withPager := mapGetenv(map[string]string{"PAGER": "bat"})

	named := &Overrides{Pager: pointerTo("less -S")}
	got := ResolvePager(named, global, withPager)
	if got != "less -S" {
		t.Errorf("ResolvePager = %q, want less -S", got)
	}
	cleared := &Overrides{Pager: pointerTo("")}
	if got := ResolvePager(cleared, global, withPager); got != "" {
		t.Errorf("ResolvePager = %q, want empty", got)
	}
	if got := ResolvePager(&Overrides{}, global, withPager); got != "more" {
		t.Errorf("ResolvePager = %q, want more", got)
	}
	if got := ResolvePager(&Overrides{}, &Global{}, withPager); got != "bat" {
		t.Errorf("ResolvePager = %q, want bat", got)
	}

	withLess := mapGetenv(map[string]string{})
	t.Setenv("PATH", directoryHoldingLess(t))
	got = ResolvePager(&Overrides{}, &Global{}, withLess)
	if got != fallbackPager {
		t.Errorf("ResolvePager = %q, want %q", got, fallbackPager)
	}
	t.Setenv("PATH", t.TempDir())
	if got := ResolvePager(&Overrides{}, &Global{}, withLess); got != "" {
		t.Errorf("ResolvePager = %q, want empty", got)
	}
}

func TestResolveDiffTool(t *testing.T) {
	global := &Global{}
	global.Checkpoint.DiffTool = pointerTo("delta")

	overrides := &Overrides{DiffTool: pointerTo("diff-so-fancy")}
	if got := ResolveDiffTool(overrides, global); got != "diff-so-fancy" {
		t.Errorf("ResolveDiffTool = %q, want diff-so-fancy", got)
	}
	if got := ResolveDiffTool(&Overrides{}, global); got != "delta" {
		t.Errorf("ResolveDiffTool = %q, want delta", got)
	}
	clearedTool := &Overrides{DiffTool: pointerTo("")}
	if got := ResolveDiffTool(clearedTool, global); got != "" {
		t.Errorf("ResolveDiffTool = %q, want empty", got)
	}
	if got := ResolveDiffTool(&Overrides{}, &Global{}); got != "" {
		t.Errorf("ResolveDiffTool = %q, want empty", got)
	}
}

func TestResolveCheckpointBehavior(t *testing.T) {
	if !ResolveCheckpointAuto(nil, nil) {
		t.Error("ResolveCheckpointAuto default = false, want true")
	}
	if got := ResolveCheckpointMaxAuto(nil, nil); got != DefaultMaxAutoCheckpoints {
		t.Errorf("ResolveCheckpointMaxAuto default = %d, want %d", got, DefaultMaxAutoCheckpoints)
	}
	if !ResolveCheckpointGitignore(nil, nil) {
		t.Error("ResolveCheckpointGitignore default = false, want true")
	}

	global := &Global{}
	global.Checkpoint.Auto = pointerTo(false)
	global.Checkpoint.MaxAuto = pointerTo(10)
	global.Checkpoint.Gitignore = pointerTo(false)

	if ResolveCheckpointAuto(nil, global) {
		t.Error("ResolveCheckpointAuto(global=false) = true, want false")
	}
	if got := ResolveCheckpointMaxAuto(nil, global); got != 10 {
		t.Errorf("ResolveCheckpointMaxAuto(global=10) = %d, want 10", got)
	}
	if ResolveCheckpointGitignore(nil, global) {
		t.Error("ResolveCheckpointGitignore(global=false) = true, want false")
	}

	project := &Project{}
	project.Checkpoint.Auto = pointerTo(true)
	project.Checkpoint.MaxAuto = pointerTo(5)
	project.Checkpoint.Gitignore = pointerTo(true)

	if !ResolveCheckpointAuto(project, global) {
		t.Error("ResolveCheckpointAuto(project=true) = false, want true")
	}
	if got := ResolveCheckpointMaxAuto(project, global); got != 5 {
		t.Errorf("ResolveCheckpointMaxAuto(project=5) = %d, want 5", got)
	}
	if !ResolveCheckpointGitignore(project, global) {
		t.Error("ResolveCheckpointGitignore(project=true) = false, want true")
	}
}

func projectWithInmates(names ...string) *Project {
	project := &Project{}
	list := append([]string{}, names...)
	project.Prison.Inmates = &list
	return project
}

func globalWithInmates(names ...string) *Global {
	global := &Global{}
	list := append([]string{}, names...)
	global.Prison.Inmates = &list
	return global
}

func directoryHoldingLess(t *testing.T) string {
	t.Helper()
	directory := t.TempDir()
	path := filepath.Join(directory, "less")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
	return directory
}
