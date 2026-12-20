package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"prison/internal/plugin"
	"prison/internal/session"
	"prison/internal/state"
)

func TestParseInmateSessionArgs(t *testing.T) {
	cases := []struct {
		name       string
		args       []string
		rootBox    string
		wantName   string
		wantBox    string
		wantYolo   bool
		wantErrStr string
	}{
		{
			name:     "bare inmate",
			args:     []string{"claude"},
			wantName: "claude",
		},
		{
			name:     "inmate with root --box and --yolo",
			args:     []string{"claude", "--yolo"},
			rootBox:  "tool",
			wantName: "claude",
			wantBox:  "tool",
			wantYolo: true,
		},
		{
			name:     "inmate with trailing --box",
			args:     []string{"claude", "--box", "suspect"},
			wantName: "claude",
			wantBox:  "suspect",
		},
		{
			name:     "inmate with --box=value and --yolo",
			args:     []string{"claude", "--box=suspect", "--yolo"},
			wantName: "claude",
			wantBox:  "suspect",
			wantYolo: true,
		},
		{
			name:     "trailing --box overrides root --box",
			args:     []string{"codex", "--yolo", "--box", "second"},
			rootBox:  "first",
			wantName: "codex",
			wantBox:  "second",
			wantYolo: true,
		},
		{
			name:       "missing --box value",
			args:       []string{"claude", "--box"},
			wantErrStr: "flag --box needs a box name",
		},
		{
			name:       "unknown argument",
			args:       []string{"claude", "--unknown"},
			wantErrStr: "unexpected argument",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name, box, yolo, err := parseInmateSessionArgs(tc.args, tc.rootBox)
			if tc.wantErrStr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErrStr) {
					t.Fatalf("err = %v, want substring %q", err, tc.wantErrStr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseInmateSessionArgs(%v) = %v", tc.args, err)
			}
			if name != tc.wantName || box != tc.wantBox || yolo != tc.wantYolo {
				t.Fatalf("got (%q, %q, %v), want (%q, %q, %v)",
					name, box, yolo, tc.wantName, tc.wantBox, tc.wantYolo)
			}
		})
	}
}

func TestCheckpointsDisabledForCloneAndHostlessSessions(t *testing.T) {
	root, err := state.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	hostless, err := root.NewHostlessProject("untrusted")
	if err != nil {
		t.Fatal(err)
	}
	record := &state.ProjectRecord{
		Slug:          "untrusted",
		WorkspaceMode: state.WorkspaceModeHostless,
		Created:       time.Now(),
	}
	if err := hostless.SaveRecord(record); err != nil {
		t.Fatal(err)
	}

	current := &session.Session{
		Environment: &session.Environment{Root: root},
		Project:     hostless,
		Record:      record,
	}

	stderr := captureStderr(t, func() {
		takeAutoSessionCheckpoint(current, "auto: before claude")
	})
	if stderr != "" {
		t.Fatalf("takeAutoSessionCheckpoint stderr = %q, want empty", stderr)
	}
	if _, err := os.Stat(hostless.CheckpointsDir()); !os.IsNotExist(err) {
		t.Fatalf("CheckpointsDir created for hostless box: err=%v", err)
	}

	if _, err := openCheckpointStore(current); err == nil {
		t.Fatal("openCheckpointStore(hostless) = nil error, want error")
	} else if !strings.Contains(
		err.Error(), "workspace files stay inside the box") {
		t.Fatalf("openCheckpointStore error = %q", err.Error())
	}

	// Host-backed clone project also skips checkpoints.
	projectDir := t.TempDir()
	cloned, err := root.Project(projectDir)
	if err != nil {
		t.Fatal(err)
	}
	cloneRecord := &state.ProjectRecord{
		Path:          projectDir,
		WorkspaceMode: state.WorkspaceModeHostless,
		Created:       time.Now(),
	}
	if err := cloned.SaveRecord(cloneRecord); err != nil {
		t.Fatal(err)
	}
	clonedSession := &session.Session{
		Environment: &session.Environment{Root: root},
		Directory:   projectDir,
		Project:     cloned,
		Record:      cloneRecord,
	}
	if _, err := openCheckpointStore(clonedSession); err == nil {
		t.Fatal("openCheckpointStore(cloned) = nil error, want error")
	}
}

func TestWriteSessionLinesIncludesBoxFlagForHostless(t *testing.T) {
	root, err := state.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	project, err := root.NewHostlessProject("suspect")
	if err != nil {
		t.Fatal(err)
	}
	record := &state.ProjectRecord{
		Slug:          "suspect",
		WorkspaceMode: state.WorkspaceModeHostless,
		Created:       time.Now(),
	}
	if err := project.SaveRecord(record); err != nil {
		t.Fatal(err)
	}
	claude := &plugin.Inmate{Name: "claude-code"}
	claude.Inmate.Aliases = []string{"claude"}
	claude.Command.Run = "claude"

	current := &session.Session{
		Project: project,
		Record:  record,
		BoxName: project.BoxName("prison"),
		Inmates: []*plugin.Inmate{claude},
	}
	result := &session.UpResult{
		Probe: session.ProbeResult{Commands: map[string]bool{"claude": true}},
	}
	var out bytes.Buffer
	writeSessionLines(&out, current, result)
	rendered := out.String()
	for _, want := range []string{
		"prison claude-code --box suspect",
		"prison claude --box suspect",
		"prison shell --box suspect",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("writeSessionLines output missing %q:\n%s", want, rendered)
		}
	}
}

func TestDescribeProjectOfHostlessAndHostBacked(t *testing.T) {
	root, err := state.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	withSource, err := root.NewHostlessProject("tool")
	if err != nil {
		t.Fatal(err)
	}
	if err := withSource.SaveRecord(&state.ProjectRecord{
		Slug:          "tool",
		Source:        "https://example.com/tool.tar.gz",
		WorkspaceMode: state.WorkspaceModeHostless,
		Created:       time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	wantURL := "https://example.com/tool.tar.gz"
	if got := describeProjectOf(withSource); got != wantURL {
		t.Fatalf("describeProjectOf(withSource) = %q", got)
	}

	emptyBox, err := root.NewHostlessProject("scratch")
	if err != nil {
		t.Fatal(err)
	}
	if err := emptyBox.SaveRecord(&state.ProjectRecord{
		Slug:          "scratch",
		WorkspaceMode: state.WorkspaceModeHostless,
		Created:       time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if got := describeProjectOf(emptyBox); got != "(empty workspace)" {
		t.Fatalf("describeProjectOf(emptyBox) = %q", got)
	}
}

func TestParseProcMount(t *testing.T) {
	mounts := strings.Join([]string{
		"/dev/vda / ext4 rw,relatime 0 0",
		"virtiofs /workspace virtiofs rw 0 0",
		"/dev/vdc /workspace ext4 rw,nosuid,nodev,noatime,discard 0 0",
	}, "\n")
	fsType, opts, found := parseProcMount(mounts, "/workspace")
	if !found || fsType != "ext4" {
		t.Fatalf("parseProcMount = %q, %v, %v; want ext4", fsType, opts, found)
	}
	if !strings.Contains(strings.Join(opts, ","), "nosuid,nodev") {
		t.Fatalf("opts = %v, want nosuid and nodev", opts)
	}
	if _, _, found := parseProcMount(mounts, "/missing"); found {
		t.Fatal("parseProcMount(/missing) = found, want false")
	}
}

func TestBoxFlagsRegisteredOnCommands(t *testing.T) {
	root := newRootCommand()
	if root.Flags().Lookup("box") == nil {
		t.Fatal("root command missing --box flag")
	}
	for _, name := range []string{
		"shell", "run", "up", "setup", "status", "ports", "verify", "egress",
	} {
		cmd, _, err := root.Find([]string{name})
		if err != nil || cmd == nil || cmd.Name() != name {
			t.Fatalf("Find(%q) = %v, %v", name, cmd, err)
		}
		if cmd.Flags().Lookup("box") == nil {
			t.Errorf("command %q missing --box flag", name)
		}
	}
	upCmd, _, _ := root.Find([]string{"up"})
	for _, flagName := range []string{
		"port", "allow-global-mcp", "clone", "empty", "name",
		"disk", "extract", "unwrap", "download", "recurse-submodules",
	} {
		if upCmd.Flags().Lookup(flagName) == nil {
			t.Errorf("up command missing --%s flag", flagName)
		}
	}
	if upCmd.Flags().Lookup("no-extract") != nil {
		t.Error("up command unexpectedly registered --no-extract flag")
	}
}

func TestUpCommandSourceAndFlagValidation(t *testing.T) {
	t.Setenv("PRISON_ROOT", t.TempDir())
	t.Chdir(t.TempDir())

	cases := []struct {
		name string
		args []string
		want string
	}{
		{
			name: "box with source",
			args: []string{"up", "--box", "existing", "https://example.com/a.tar.gz"},
			want: "cannot combine `--box` with a source argument",
		},
		{
			name: "box with empty",
			args: []string{"up", "--box", "existing", "--empty"},
			want: "cannot combine `--box` with `--empty`",
		},
		{
			name: "box with name",
			args: []string{"up", "--box", "existing", "--name", "foo"},
			want: "cannot combine `--box` with `--name`",
		},
		{
			name: "recreate with source",
			args: []string{"up", "--recreate", "https://example.com/a.tar.gz"},
			want: "cannot combine `--recreate` with a source argument",
		},
		{
			name: "recreate with empty",
			args: []string{"up", "--recreate", "--empty"},
			want: "cannot combine `--recreate` with `--empty`",
		},
		{
			name: "invalid disk size",
			args: []string{"up", "--empty", "--disk", "10M"},
			want: "at least 64M",
		},
		{
			name: "invalid port",
			args: []string{"up", "--empty", "--port", "99999"},
			want: "from 1 to 65535",
		},
		{
			name: "file scheme rejected",
			args: []string{"up", "file:///etc/passwd"},
			want: "unsupported URL scheme",
		},
		{
			name: "two positional sources rejected",
			args: []string{"up", "https://example.com/a", "https://example.com/b"},
			want: "accepts at most 1 arg",
		},
		{
			name: "empty and clone rejected",
			args: []string{"up", "--empty", "--clone"},
			want: "cannot combine `--empty` with `--clone`",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd := newRootCommand()
			cmd.SetArgs(tc.args)
			err := cmd.Execute()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Execute(%v) = %v, want substring %q",
					tc.args, err, tc.want)
			}
		})
	}
}

func TestStatusCommandTargetsHostlessBoxBySlugAndEnv(t *testing.T) {
	prisonRoot := t.TempDir()
	t.Setenv("PRISON_ROOT", prisonRoot)
	t.Chdir(t.TempDir())

	root, err := state.OpenRoot(prisonRoot)
	if err != nil {
		t.Fatal(err)
	}
	project, err := root.NewHostlessProject("inspect")
	if err != nil {
		t.Fatal(err)
	}
	if err := project.SaveRecord(&state.ProjectRecord{
		Slug:          "inspect",
		Source:        "https://example.com/archive.zip",
		WorkspaceMode: state.WorkspaceModeHostless,
		Created:       time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		args []string
		env  string
	}{
		{name: "flag", args: []string{"status", "--box", "inspect"}},
		{name: "root flag before subcommand", args: []string{"--box", "inspect", "status"}},
		{name: "env", args: []string{"status"}, env: "inspect"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PRISON_BOX", tc.env)
			cmd := newRootCommand()
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetArgs(tc.args)
			if err := cmd.Execute(); err != nil {
				t.Fatalf("Execute(%v) = %v", tc.args, err)
			}
			got := out.String()
			for _, want := range []string{
				"https://example.com/archive.zip",
				"hostless (64G)",
				project.BoxName("prison"),
				filepath.Base(project.Dir),
			} {
				if !strings.Contains(got, want) {
					t.Fatalf("status output missing %q:\n%s", want, got)
				}
			}
		})
	}
}
