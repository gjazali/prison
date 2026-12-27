//go:build linux

package agent

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"prison/internal/guest/procrun"
	"prison/internal/machine"
)

type execResult struct {
	stdout, stderr string
	status         int
	failure        string
}

// runTestExec reaps children like PID 1 so that the owned process gets its
// exit code.
func runTestExec(t *testing.T, request machine.ExecRequest,
	input func(host *os.File)) execResult {
	t.Helper()
	return runTestExecWithDeadline(t, request, input, 0)
}

func runTestExecWithDeadline(t *testing.T, request machine.ExecRequest,
	input func(host *os.File), timeout time.Duration) execResult {
	t.Helper()
	runner := &procrun.Runner{}
	children := make(chan os.Signal, 16)
	signal.Notify(children, unix.SIGCHLD)
	defer signal.Stop(children)
	stopReaping := make(chan struct{})
	defer close(stopReaping)
	go func() {
		for {
			select {
			case <-children:
				runner.ReapChildren(0)
			case <-stopReaping:
				return
			}
		}
	}()
	pair, err := unix.Socketpair(unix.AF_UNIX,
		unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	host := os.NewFile(uintptr(pair[0]), "host")
	guest := os.NewFile(uintptr(pair[1]), "guest")
	defer host.Close()
	go handleAgentConnection(guest, runner, log.New(io.Discard, "", 0),
		func() {})
	line, _ := json.Marshal(machine.Request{
		Operation: machine.OperationExec, Exec: &request})
	if _, err := host.Write(append(line, '\n')); err != nil {
		t.Fatal(err)
	}
	if input != nil {
		input(host)
	}
	if timeout > 0 {
		if err := host.SetReadDeadline(time.Now().Add(timeout)); err != nil {
			t.Fatal(err)
		}
	}
	var result execResult
	var stdout, stderr bytes.Buffer
	for {
		kind, payload, err := machine.ReadFrame(host)
		if err != nil {
			t.Fatalf("ReadFrame: %v", err)
		}
		switch kind {
		case machine.FrameStdout:
			stdout.Write(payload)
		case machine.FrameStderr:
			stderr.Write(payload)
		case machine.FrameFailure:
			result.failure = string(payload)
			return result
		case machine.FrameExit:
			result.status, _ = machine.ParseExit(payload)
			result.stdout, result.stderr = stdout.String(), stderr.String()
			return result
		}
	}
}

func TestExecStreamsAndStatus(t *testing.T) {
	result := runTestExec(t, machine.ExecRequest{
		Command:     []string{"sh", "-c", "echo out; echo err >&2; exit 3"},
		Environment: []string{"PATH=/usr/bin:/bin"},
	}, nil)
	if result.stdout != "out\n" || result.stderr != "err\n" ||
		result.status != 3 {
		t.Errorf("exec = %+v, want out, err, and status 3", result)
	}
}

func TestExecForwardsStdin(t *testing.T) {
	result := runTestExec(t, machine.ExecRequest{
		Command:     []string{"cat"},
		Environment: []string{"PATH=/usr/bin:/bin"},
	}, func(host *os.File) {
		machine.WriteFrame(host, machine.FrameStdin, []byte("hello"))
		machine.WriteFrame(host, machine.FrameStdinClose, nil)
	})
	if result.stdout != "hello" || result.status != 0 {
		t.Errorf("exec = %+v, want hello and status 0", result)
	}
}

func TestExecWithTerminal(t *testing.T) {
	result := runTestExec(t, machine.ExecRequest{
		Command:     []string{"sh", "-c", "stty size; test -t 0"},
		Environment: []string{"PATH=/usr/bin:/bin"},
		TTY:         true,
		Rows:        33,
		Columns:     99,
	}, nil)
	if !strings.Contains(result.stdout, "33 99") || result.status != 0 {
		t.Errorf("exec = %+v, want size 33 99 on a terminal", result)
	}
}

func TestExecReportsMissingCommands(t *testing.T) {
	result := runTestExec(t, machine.ExecRequest{
		Command:     []string{"no-such-command"},
		Environment: []string{"PATH=/usr/bin:/bin"},
	}, nil)
	if !strings.Contains(result.failure, "command not found") {
		t.Errorf("exec = %+v, want command not found", result)
	}
}

func TestExecKeepsBackgroundProcesses(t *testing.T) {
	marker := t.TempDir() + "/alive"
	result := runTestExec(t, machine.ExecRequest{
		Command: []string{"sh", "-c",
			"(sleep 1; touch " + marker + ") >/dev/null 2>&1 &"},
		Environment: []string{"PATH=/usr/bin:/bin"},
	}, nil)
	if result.status != 0 {
		t.Fatalf("exec = %+v, want status 0", result)
	}
	for range 30 {
		if _, err := os.Stat(marker); err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Error("background process = dead, want alive")
}

func TestExecWithTerminalClosesUnblockedWhenChildHoldsPTY(t *testing.T) {
	result := runTestExecWithDeadline(t, machine.ExecRequest{
		Command:     []string{"sh", "-c", "(sleep 30) & echo done"},
		Environment: []string{"PATH=/usr/bin:/bin"},
		TTY:         true,
		Rows:        24,
		Columns:     80,
	}, nil, outputDrainTimeout+3*time.Second)
	if result.status != 0 || !strings.Contains(result.stdout, "done") {
		t.Fatalf("exec = %+v, want status 0 with done", result)
	}
}
