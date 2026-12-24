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
	"prison/internal/broker/relay"
)

const forwardDialTimeout = 5 * time.Second

// forwardTable publishes box ports on the host loopback (because microVM
// isolators do not publish them).
type forwardTable struct {
	mutex       sync.Mutex
	byBox       map[string][]net.Listener
	dialForward func(ctx context.Context, socketPath string, guestPort int) (net.Conn, error)
	logger      *log.Logger
}

// publish replaces the forwards of a box. On failure, the box has no
// forwards.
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
	table.unpublish(box)
	var listeners []net.Listener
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
	table.mutex.Lock()
	if table.byBox == nil {
		table.byBox = map[string][]net.Listener{}
	}
	table.byBox[box] = listeners
	table.mutex.Unlock()
	return nil
}

func (table *forwardTable) unpublish(box string) {
	table.mutex.Lock()
	listeners := table.byBox[box]
	delete(table.byBox, box)
	table.mutex.Unlock()
	for _, listener := range listeners {
		listener.Close()
	}
}

func (table *forwardTable) closeAll() {
	table.mutex.Lock()
	boxes := make([]string, 0, len(table.byBox))
	for box := range table.byBox {
		boxes = append(boxes, box)
	}
	table.mutex.Unlock()
	for _, box := range boxes {
		table.unpublish(box)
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
	relay.Splice(client, box, tunnelIdleTimeout)
}

func (table *forwardTable) logf(format string, arguments ...any) {
	if table.logger != nil {
		table.logger.Printf(format, arguments...)
	}
}
