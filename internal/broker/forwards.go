package broker

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"time"

	"prison/internal/broker/control"
	"prison/internal/splice"
)

const forwardDialTimeout = 5 * time.Second

// forwardTable publishes box ports on the host loopback (because microVM
// isolators do not publish them).
type forwardTable struct {
	mutex       sync.Mutex
	closed      bool
	byBox       map[string][]net.Listener
	dialForward func(ctx context.Context, socketPath string, guestPort int) (net.Conn, error)
	logger      *log.Logger
}

func validatePublishPorts(ports []control.PortForward) error {
	seenHost := make(map[int]bool, len(ports))
	for _, port := range ports {
		if port.Host < 1 || port.Host > 65535 {
			return fmt.Errorf("host port %d must be between 1 and 65535",
				port.Host)
		}
		if port.Guest < 1 || port.Guest > 65535 {
			return fmt.Errorf("guest port %d must be between 1 and 65535",
				port.Guest)
		}
		if seenHost[port.Host] {
			return fmt.Errorf("host port %d is listed more than once",
				port.Host)
		}
		seenHost[port.Host] = true
	}
	return nil
}

// publish replaces the forwards of a box. On failure after validation,
// the box has no forwards.
func (table *forwardTable) publish(box string,
	request control.PublishRequest) error {
	var target netip.Addr
	if request.VsockSocket != "" {
		if table.dialForward == nil {
			return errors.New("vsock port forwarding is not configured")
		}
	} else {
		var err error
		target, err = netip.ParseAddr(request.Address)
		if err != nil {
			return fmt.Errorf("box address %q is not valid", request.Address)
		}
	}
	if err := validatePublishPorts(request.Ports); err != nil {
		return err
	}

	table.mutex.Lock()
	defer table.mutex.Unlock()
	if table.closed {
		return errors.New("port forwarding is closed")
	}
	table.unpublishLocked(box)
	listeners := make([]net.Listener, 0, len(request.Ports))
	for _, port := range request.Ports {
		listener, err := net.Listen("tcp",
			net.JoinHostPort("127.0.0.1", strconv.Itoa(port.Host)))
		if err != nil {
			for _, opened := range listeners {
				opened.Close()
			}
			return fmt.Errorf("cannot publish port %d: %w", port.Host, err)
		}
		listeners = append(listeners, listener)
	}
	if table.byBox == nil {
		table.byBox = map[string][]net.Listener{}
	}
	table.byBox[box] = listeners
	for index, port := range request.Ports {
		listener := listeners[index]
		guestPort := port.Guest
		if request.VsockSocket != "" {
			vsockSocket := request.VsockSocket
			dialForward := table.dialForward
			label := fmt.Sprintf("vsock:%s:%d", vsockSocket, guestPort)
			go table.serve(listener, label, func() (net.Conn, error) {
				ctx, cancel := context.WithTimeout(context.Background(),
					forwardDialTimeout)
				defer cancel()
				return dialForward(ctx, vsockSocket, guestPort)
			})
			continue
		}
		destination := net.JoinHostPort(target.String(),
			strconv.Itoa(guestPort))
		go table.serve(listener, destination, func() (net.Conn, error) {
			return net.DialTimeout("tcp", destination, forwardDialTimeout)
		})
	}
	return nil
}

func (table *forwardTable) unpublishLocked(box string) {
	listeners := table.byBox[box]
	delete(table.byBox, box)
	for _, listener := range listeners {
		listener.Close()
	}
}

func (table *forwardTable) unpublish(box string) {
	table.mutex.Lock()
	defer table.mutex.Unlock()
	table.unpublishLocked(box)
}

func (table *forwardTable) closeAll() {
	table.mutex.Lock()
	defer table.mutex.Unlock()
	table.closed = true
	for box, listeners := range table.byBox {
		for _, listener := range listeners {
			listener.Close()
		}
		delete(table.byBox, box)
	}
}

func (table *forwardTable) serve(
	listener net.Listener,
	destination string,
	dial func() (net.Conn, error),
) {
	for {
		client, err := listener.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			table.logf("forward %s: %v", destination, err)
			return
		}
		go table.forward(client, dial)
	}
}

func (table *forwardTable) forward(client net.Conn, dial func() (net.Conn, error)) {
	defer client.Close()
	box, err := dial()
	if err != nil {
		return
	}
	splice.Streams(client, box, tunnelIdleTimeout)
}

func (table *forwardTable) logf(format string, arguments ...any) {
	if table.logger != nil {
		table.logger.Printf(format, arguments...)
	}
}
