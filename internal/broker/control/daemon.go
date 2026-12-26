package control

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

const (
	pollInterval   = 100 * time.Millisecond
	startupTimeout = 5 * time.Second
)

type EnsureOptions struct {
	SocketPath   string
	LogDirectory string
	Version      string
	Spawn        func() error
}

// EnsureRunning reuses a live broker of the same version. It stops a
// broker of another version and calls `options.Spawn` to start a new one.
func EnsureRunning(
	ctx context.Context, options EnsureOptions,
) (*Client, error) {
	client := NewClient(options.SocketPath)
	statusCtx, cancelStatus := context.WithTimeout(ctx, aliveTimeout)
	status, err := client.Status(statusCtx)
	cancelStatus()
	if err == nil {
		if status.Version == options.Version {
			return client, nil
		}
		if err := client.Shutdown(ctx); err != nil {
			return nil, fmt.Errorf("a broker from another prison version "+
				"did not stop: %w. Run `prison broker stop`", err)
		}
		if !waitUntil(ctx, startupTimeout, func() bool { return !client.Alive(ctx) }) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, fmt.Errorf("a broker from another prison version "+
				"did not stop on %s. Run `prison broker stop`",
				options.SocketPath)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if options.Spawn == nil {
		return nil, errors.New("broker spawn function is not configured")
	}
	if err := os.Remove(options.SocketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("cannot remove the stale broker socket %s: %w",
			options.SocketPath, err)
	}
	if err := options.Spawn(); err != nil {
		return nil, fmt.Errorf("cannot start the broker: %w", err)
	}
	if !waitUntil(ctx, startupTimeout, func() bool { return client.Alive(ctx) }) {
		if options.LogDirectory != "" {
			return nil, fmt.Errorf("the broker did not start on %s in %s. "+
				"Read the broker log in %s",
				options.SocketPath, startupTimeout, options.LogDirectory)
		}
		return nil, fmt.Errorf("the broker did not start on %s in %s",
			options.SocketPath, startupTimeout)
	}
	return client, nil
}

func waitUntil(
	ctx context.Context, timeout time.Duration, condition func() bool,
) bool {
	if ctx.Err() != nil {
		return false
	}
	if condition() {
		return true
	}
	deadline := time.Now().Add(timeout)
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		if time.Now().After(deadline) || ctx.Err() != nil {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
			if ctx.Err() != nil {
				return false
			}
			if condition() {
				return true
			}
		}
	}
}
