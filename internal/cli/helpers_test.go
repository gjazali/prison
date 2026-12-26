package cli

import (
	"bytes"
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"prison"
	"prison/internal/broker"
	"prison/internal/broker/control"
	"prison/internal/isolator"
	"prison/internal/session"
	"prison/internal/state"
	"prison/internal/ui"
)

type testCLIOptions struct {
	RootDir      string
	WorkDir      string
	HomeDir      string
	Env          map[string]string
	Isolator     isolator.Isolator
	BrokerClient control.BrokerControl
}

type testCLI struct {
	RootDir      string
	WorkDir      string
	HomeDir      string
	Env          map[string]string
	Isolator     isolator.Isolator
	BrokerClient control.BrokerControl
}

func newTestCLI(t *testing.T, opts testCLIOptions) *testCLI {
	t.Helper()
	rootDir := opts.RootDir
	if rootDir == "" {
		rootDir = t.TempDir()
	}
	workDir := opts.WorkDir
	if workDir == "" {
		workDir = t.TempDir()
	}
	homeDir := opts.HomeDir
	if homeDir == "" {
		homeDir = t.TempDir()
	}
	env := make(map[string]string, len(opts.Env)+2)
	maps.Copy(env, opts.Env)
	env["PRISON_ROOT"] = rootDir
	if _, ok := env["HOME"]; !ok {
		env["HOME"] = homeDir
	}
	return &testCLI{
		RootDir:      rootDir,
		WorkDir:      workDir,
		HomeDir:      homeDir,
		Env:          env,
		Isolator:     opts.Isolator,
		BrokerClient: opts.BrokerClient,
	}
}

func (c *testCLI) lookupEnv(name string) (string, bool) {
	value, ok := c.Env[name]
	return value, ok
}

func (c *testCLI) envList() []string {
	entries := make([]string, 0, len(c.Env))
	for name, value := range c.Env {
		entries = append(entries, name+"="+value)
	}
	return entries
}

func (c *testCLI) loadEnvironment(
	console *ui.Console,
) (*session.Environment, error) {
	return session.LoadWithOptions(session.LoadOptions{
		Assets:       prison.Assets,
		Version:      Version,
		WorkDir:      c.WorkDir,
		HomeDir:      c.HomeDir,
		LookupEnv:    c.lookupEnv,
		Environ:      c.envList,
		IO:           console,
		Isolator:     c.Isolator,
		BrokerClient: c.BrokerClient,
	})
}

func (c *testCLI) config(console *ui.Console) Config {
	return Config{
		Version:            Version,
		Console:            console,
		EnvironmentFactory: c.loadEnvironment,
	}
}

func (c *testCLI) run(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	var out, errBuf bytes.Buffer
	console := ui.NewConsole(bytes.NewReader(nil), &out, &errBuf)
	command := NewRootCommand(c.config(console))
	command.SetArgs(args)
	err := command.Execute()
	return out.String(), errBuf.String(), err
}

func (c *testCLI) runWithPassphrase(
	t *testing.T, passphrase string, args ...string,
) (string, string, error) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writer.WriteString(passphrase + "\n"); err != nil {
		writer.Close()
		reader.Close()
		t.Fatal(err)
	}
	writer.Close()
	duped, err := syscall.Dup(int(reader.Fd()))
	reader.Close()
	if err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	console := ui.NewConsole(bytes.NewReader(nil), &out, &errBuf)
	cmd, passphrases := newRootCommandWithConfig(c.config(console))
	cmd.SetArgs(slices.Concat(
		args, []string{"--passphrase-fd", strconv.Itoa(duped)}))
	err = cmd.Execute()
	if !passphrases.descriptorClosed {
		_ = syscall.Close(duped)
	}
	return out.String(), errBuf.String(), err
}

func startTestBroker(t *testing.T, rootPath string) (*control.Client, func()) {
	t.Helper()
	root, err := state.OpenRoot(rootPath)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- broker.Run(ctx, broker.Options{
			Root:    root,
			Version: Version,
		})
	}()
	client := control.NewClient(root.BrokerSocket())
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for !client.Alive(context.Background()) {
		select {
		case err := <-done:
			cancel()
			t.Fatalf("test broker exited before starting: %v", err)
		case <-deadline.C:
			cancel()
			t.Fatal("test broker did not start")
		case <-ticker.C:
		}
	}
	stop := func() {
		_ = client.Shutdown(context.Background())
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("test broker did not stop")
		}
	}
	return client, stop
}

// shortTestDir keeps Unix socket paths under macOS's 104-byte sun_path limit.
func shortTestDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "prison-cli-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func writeTestFile(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}
