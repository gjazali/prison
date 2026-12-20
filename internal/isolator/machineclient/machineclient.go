// Package machineclient connects to `prison-guest` inside a microVM through
// a host Unix socket that speaks the vsock `CONNECT <port>` handshake.
package machineclient

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"

	"prison/internal/isolator"
	"prison/internal/machine"
)

const agentReplyLimit = 64 << 10

// DialPort connects to `port` inside the microVM through `socket`. The socket
// takes a `CONNECT <port>` line first and replies with `OK ...`.
func DialPort(ctx context.Context, socket string, port int) (net.Conn, error) {
	var dialer net.Dialer
	connection, err := dialer.DialContext(ctx, "unix", socket)
	if err != nil {
		return nil, err
	}
	if deadline, found := ctx.Deadline(); found {
		_ = connection.SetDeadline(deadline)
	}
	_, err = fmt.Fprintf(connection, "CONNECT %d\n", port)
	if err != nil {
		connection.Close()
		return nil, err
	}
	reply, err := readLine(connection)
	if err != nil {
		connection.Close()
		return nil, err
	}
	if !strings.HasPrefix(reply, "OK ") && reply != "OK" {
		connection.Close()
		return nil, fmt.Errorf("unexpected vsock reply %q", reply)
	}
	_ = connection.SetDeadline(time.Time{})
	return connection, nil
}

// DialAgent connects to `prison-guest` on `machine.AgentPort`.
func DialAgent(ctx context.Context, socket string) (net.Conn, error) {
	return DialPort(ctx, socket, machine.AgentPort)
}

// readLine reads one byte at a time so that no byte after the line is lost to
// a buffer.
func readLine(connection io.Reader) (string, error) {
	var line []byte
	buffer := make([]byte, 1)
	for {
		if _, err := connection.Read(buffer); err != nil {
			return "", err
		}
		if buffer[0] == '\n' {
			return strings.TrimRight(string(line), "\r"), nil
		}
		if len(line) >= agentReplyLimit {
			return "", errors.New("the vsock reply is too long")
		}
		line = append(line, buffer[0])
	}
}

// Ask sends a simple no-stream operation (`ping`, `shutdown`) to the guest
// agent and waits for its response.
func Ask(ctx context.Context, socket, operation string) error {
	connection, err := DialAgent(ctx, socket)
	if err != nil {
		return err
	}
	defer connection.Close()
	if deadline, found := ctx.Deadline(); found {
		_ = connection.SetDeadline(deadline)
	}
	request, _ := json.Marshal(machine.Request{Operation: operation})
	if _, err := connection.Write(append(request, '\n')); err != nil {
		return err
	}
	line, err := bufio.NewReader(
		io.LimitReader(connection, agentReplyLimit)).ReadBytes('\n')
	if err != nil {
		return err
	}
	var response machine.Response
	if err := json.Unmarshal(line, &response); err != nil {
		return fmt.Errorf("the agent reply is not valid: %w", err)
	}
	if response.Error != "" {
		return errors.New(response.Error)
	}
	return nil
}

// DialForward asks the guest agent to connect to `127.0.0.1:<guestPort>`
// inside the microVM and returns the connected stream.
func DialForward(ctx context.Context, socket string, guestPort int) (net.Conn, error) {
	connection, err := DialAgent(ctx, socket)
	if err != nil {
		return nil, err
	}
	if deadline, found := ctx.Deadline(); found {
		_ = connection.SetDeadline(deadline)
	}
	request, _ := json.Marshal(machine.Request{
		Operation: machine.OperationForward,
		Forward:   &machine.ForwardRequest{Port: guestPort},
	})
	if _, err := connection.Write(append(request, '\n')); err != nil {
		connection.Close()
		return nil, err
	}
	line, err := readLine(connection)
	if err != nil {
		connection.Close()
		return nil, err
	}
	var response machine.Response
	if err := json.Unmarshal([]byte(line), &response); err != nil {
		connection.Close()
		return nil, fmt.Errorf("the agent reply is not valid: %w", err)
	}
	if response.Error != "" {
		connection.Close()
		return nil, errors.New(response.Error)
	}
	_ = connection.SetDeadline(time.Time{})
	return connection, nil
}

// Exec runs a command inside the microVM over the guest agent's frame stream.
func Exec(ctx context.Context, socket string, spec isolator.ExecSpec) (int, error) {
	connection, err := DialAgent(ctx, socket)
	if err != nil {
		return 0, fmt.Errorf("cannot reach box %s: %w", spec.Box, err)
	}
	defer connection.Close()
	forwardInput := spec.Interactive || spec.TTY || spec.Stdin != nil
	stdin, stdout, stderr := spec.Stdin, spec.Stdout, spec.Stderr
	if stdin == nil {
		stdin = os.Stdin
	}
	if stdout == nil {
		stdout = os.Stdout
	}
	if stderr == nil {
		stderr = os.Stderr
	}
	request := machine.ExecRequest{
		Command:     spec.Command,
		TTY:         spec.TTY,
		WorkDir:     spec.WorkDir,
		UID:         spec.UID,
		GID:         spec.GID,
		Environment: spec.Environment,
	}
	if spec.TTY {
		request.Rows, request.Columns = terminalSize(stdin)
	}
	line, _ := json.Marshal(machine.Request{
		Operation: machine.OperationExec,
		Exec:      &request,
	})
	if _, err := connection.Write(append(line, '\n')); err != nil {
		return 0, fmt.Errorf("cannot reach box %s: %w", spec.Box, err)
	}
	session := &hostExecSession{connection: connection}
	if forwardInput {
		go session.forwardStdin(stdin)
	} else {
		_ = session.send(machine.FrameStdinClose, nil)
	}
	if spec.TTY {
		stopResizing := session.forwardResizes(stdin, spec.Resizes)
		defer stopResizing()
	}
	finished := make(chan struct{})
	defer close(finished)
	go func() {
		select {
		case <-ctx.Done():
			connection.Close()
		case <-finished:
		}
	}()
	return session.receive(ctx, spec.Box, stdout, stderr)
}

type hostExecSession struct {
	connection net.Conn
	writeLock  sync.Mutex
}

func (session *hostExecSession) send(kind byte, payload []byte) error {
	session.writeLock.Lock()
	defer session.writeLock.Unlock()
	return machine.WriteFrame(session.connection, kind, payload)
}

func (session *hostExecSession) forwardStdin(stdin io.Reader) {
	buffer := make([]byte, 32*1024)
	for {
		count, err := stdin.Read(buffer)
		if count > 0 {
			if session.send(machine.FrameStdin, buffer[:count]) != nil {
				return
			}
		}
		if err != nil {
			_ = session.send(machine.FrameStdinClose, nil)
			return
		}
	}
}

func (session *hostExecSession) forwardResizes(
	stdin io.Reader, resizes <-chan struct{},
) func() {
	changes := make(chan os.Signal, 1)
	signal.Notify(changes, unix.SIGWINCH)
	stop := make(chan struct{})
	sendSize := func() {
		rows, columns := terminalSize(stdin)
		if rows > 0 && columns > 0 {
			_ = session.send(machine.FrameResize,
				machine.ResizePayload(rows, columns))
		}
	}
	go func() {
		for {
			select {
			case <-changes:
				sendSize()
			case _, ok := <-resizes:
				if !ok {
					resizes = nil
					continue
				}
				sendSize()
			case <-stop:
				return
			}
		}
	}()
	return func() {
		signal.Stop(changes)
		close(stop)
	}
}

func (session *hostExecSession) receive(ctx context.Context, box string,
	stdout, stderr io.Writer) (int, error) {
	for {
		kind, payload, err := machine.ReadFrame(session.connection)
		if err != nil {
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			return 0, fmt.Errorf("the connection to box %s ended: %w",
				box, err)
		}
		switch kind {
		case machine.FrameStdout:
			_, _ = stdout.Write(payload)
		case machine.FrameStderr:
			_, _ = stderr.Write(payload)
		case machine.FrameExit:
			status, valid := machine.ParseExit(payload)
			if !valid {
				return 0, errors.New("the exit frame is not valid")
			}
			return status, nil
		case machine.FrameFailure:
			return 0, fmt.Errorf("cannot run the command in box %s: %s",
				box, payload)
		}
	}
}

func terminalSize(stdin io.Reader) (int, int) {
	// Prefer stdout because stdin may be a lent pty or non-terminal stream.
	candidates := []*os.File{os.Stdout}
	if file, isFile := stdin.(*os.File); isFile {
		candidates = append(candidates, file)
	}
	for _, file := range candidates {
		columns, rows, err := term.GetSize(int(file.Fd()))
		if err == nil && rows > 0 && columns > 0 {
			return rows, columns
		}
	}
	return 0, 0
}
