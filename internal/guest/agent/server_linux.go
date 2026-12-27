//go:build linux

package agent

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"

	"prison/internal/guest/procrun"
	"prison/internal/machine"
	"prison/internal/splice"
	"prison/internal/unixrpc"
)

const (
	agentRequestTimeout = 10 * time.Second
	maxAgentConnections = 256
	forwardIdleTimeout  = 300 * time.Second
)

// Serve does not authenticate requests because only the host can connect to a
// guest vsock port.
func Serve(runner *procrun.Runner, logger *log.Logger,
	shutdown func()) (func(), error) {
	listener, err := unix.Socket(unix.AF_VSOCK,
		unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("cannot create the agent socket: %w", err)
	}
	address := &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY,
		Port: machine.AgentPort}
	if err := unix.Bind(listener, address); err != nil {
		_ = unix.Close(listener)
		return nil, fmt.Errorf("cannot bind the agent port: %w", err)
	}
	if err := unix.Listen(listener, 16); err != nil {
		_ = unix.Close(listener)
		return nil, fmt.Errorf("cannot listen on the agent port: %w", err)
	}
	closeAgent, err := serveListener(listener, runner, logger, shutdown)
	if err != nil {
		_ = unix.Close(listener)
		return nil, err
	}
	return closeAgent, nil
}

func serveListener(listener int, runner *procrun.Runner, logger *log.Logger,
	shutdown func()) (func(), error) {
	var wakePipe [2]int
	if err := unix.Pipe2(wakePipe[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		return nil, fmt.Errorf("cannot create the agent wakeup pipe: %w", err)
	}
	wakeRead, wakeWrite := wakePipe[0], wakePipe[1]

	var closing atomic.Bool
	var closeOnce sync.Once
	closed := make(chan struct{})
	done := make(chan struct{})
	closeAgent := func() {
		closeOnce.Do(func() {
			closing.Store(true)
			close(closed)
			_ = unix.Close(wakeWrite)
		})
		<-done
	}
	slots := make(chan struct{}, maxAgentConnections)
	go func() {
		defer func() {
			_ = unix.Close(wakeRead)
			_ = unix.Close(listener)
			close(done)
		}()
		for {
			select {
			case slots <- struct{}{}:
			case <-closed:
				return
			}
			connection, ok, err := acceptNext(listener, wakeRead, &closing)
			if err != nil {
				<-slots
				if !closing.Load() {
					logger.Printf("agent: %v", err)
				}
				return
			}
			if !ok {
				<-slots
				return
			}
			go func(fd int) {
				defer func() { <-slots }()
				handleAgentConnection(os.NewFile(uintptr(fd), "vsock"),
					runner, logger, shutdown)
			}(connection)
		}
	}()
	return closeAgent, nil
}

func acceptNext(listener, wakeRead int,
	closing *atomic.Bool) (int, bool, error) {
	fds := []unix.PollFd{
		{Fd: int32(listener), Events: unix.POLLIN},
		{Fd: int32(wakeRead), Events: unix.POLLIN},
	}
	for {
		if closing.Load() {
			return -1, false, nil
		}
		fds[0].Revents = 0
		fds[1].Revents = 0
		_, err := unix.Poll(fds, -1)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return -1, false, err
		}
		if closing.Load() || fds[1].Revents != 0 {
			return -1, false, nil
		}
		if fds[0].Revents&unix.POLLNVAL != 0 {
			return -1, false, unix.EBADF
		}
		if fds[0].Revents == 0 {
			continue
		}
		connection, _, err := unix.Accept4(listener,
			unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK)
		if errors.Is(err, unix.EINTR) || errors.Is(err, unix.ECONNABORTED) {
			continue
		}
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EWOULDBLOCK) {
			if fds[0].Revents&(unix.POLLERR|unix.POLLHUP) != 0 {
				soErr, getErr := unix.GetsockoptInt(listener,
					unix.SOL_SOCKET, unix.SO_ERROR)
				if getErr == nil && soErr != 0 {
					return -1, false, unix.Errno(soErr)
				}
				return -1, false, errors.New("agent listener closed")
			}
			continue
		}
		if err != nil {
			return -1, false, err
		}
		return connection, true, nil
	}
}

func writeResponse(connection *os.File, response machine.Response) error {
	_ = connection.SetWriteDeadline(time.Now().Add(agentRequestTimeout))
	return unixrpc.WriteJSONLine(connection, response)
}

func handleAgentConnection(connection *os.File, runner *procrun.Runner,
	logger *log.Logger, shutdown func()) {
	defer connection.Close()
	reader := bufio.NewReaderSize(connection, 4096)
	_ = connection.SetReadDeadline(time.Now().Add(agentRequestTimeout))
	line, err := readRequestLine(reader)
	_ = connection.SetReadDeadline(time.Time{})
	if err != nil {
		return
	}
	var request machine.Request
	if err := json.Unmarshal(line, &request); err != nil {
		if writeErr := writeResponse(connection,
			machine.Response{Error: "the request is not valid JSON"}); writeErr != nil {
			logger.Printf("agent: %v", writeErr)
		}
		return
	}
	response := machine.Response{}
	switch request.Operation {
	case machine.OperationExec:
		if request.Exec != nil && len(request.Exec.Command) > 0 {
			serveExec(connection, reader, runner, *request.Exec, logger)
			return
		}
		response.Error = "the exec request has no command"
	case machine.OperationForward:
		if request.Forward != nil && request.Forward.Port >= 1 &&
			request.Forward.Port <= 65535 {
			serveForward(connection, reader, *request.Forward, logger)
			return
		}
		response.Error = "the forward request has no valid port"
	case machine.OperationPing:
	case machine.OperationShutdown:
		defer shutdown()
	default:
		response.Error = fmt.Sprintf("unknown operation %q",
			request.Operation)
	}
	if err := writeResponse(connection, response); err != nil {
		logger.Printf("agent: %v", err)
	}
}

func serveForward(connection *os.File, reader *bufio.Reader,
	request machine.ForwardRequest, logger *log.Logger) {
	targetAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(request.Port))
	target, err := net.DialTimeout("tcp4", targetAddr, 5*time.Second)
	if err != nil {
		if writeErr := writeResponse(connection,
			machine.Response{Error: err.Error()}); writeErr != nil {
			logger.Printf("agent forward: %v", writeErr)
		}
		return
	}
	if err := writeResponse(connection, machine.Response{}); err != nil {
		target.Close()
		logger.Printf("agent forward: %v", err)
		return
	}
	_ = connection.SetWriteDeadline(time.Time{})
	splice.Streams(&vsockConn{file: connection, reader: reader,
		port: machine.AgentPort}, target, forwardIdleTimeout)
}
