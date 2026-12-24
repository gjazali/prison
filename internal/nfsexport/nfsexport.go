// Package nfsexport lets an unprivileged prison export folders to boxes.
// A root helper owns the exports and makes sure that each request is
// allowed.
package nfsexport

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"strconv"

	"prison/internal/unixrpc"
)

const (
	OperationExport   = "export"
	OperationUnexport = "unexport"
	OperationPing     = "ping"
	maxMessageBytes   = 64 * 1024
)

type Request struct {
	Operation string `json:"operation"`
	Path      string `json:"path,omitempty"`
	Client    string `json:"client,omitempty"`
	ReadOnly  bool   `json:"read_only,omitempty"`
}

type Response struct {
	Error string `json:"error,omitempty"`
}

// SocketPath is the helper socket for one user. Only that user can open it.
func SocketPath(uid int) string {
	return "/run/prison/nfs-" + strconv.Itoa(uid) + ".sock"
}

func Ask(ctx context.Context, socket string, request Request) error {
	var response Response
	if err := unixrpc.DialAndExchange(ctx, socket, maxMessageBytes, request,
		&response); err != nil {
		return fmt.Errorf("NFS helper request failed: %w", err)
	}
	if response.Error != "" {
		return errors.New(response.Error)
	}
	return nil
}

type Policy struct {
	UID         int
	GID         int
	AllowClient func(netip.Addr) bool
}

// exportTarget makes sure that an export request is allowed. It returns the
// resolved path because the export must not follow a symlink that changes
// later.
func (policy Policy) exportTarget(request Request,
	ownerOf func(path string) (int, bool, error)) (string, error) {
	client, err := policy.client(request.Client)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(request.Path) {
		return "", fmt.Errorf("export path %q is not absolute", request.Path)
	}
	resolved, err := filepath.EvalSymlinks(request.Path)
	if err != nil {
		return "", fmt.Errorf("cannot resolve %s: %w", request.Path, err)
	}
	if resolved == "/" {
		return "", errors.New("cannot export the root folder")
	}
	owner, isDirectory, err := ownerOf(resolved)
	if err != nil {
		return "", err
	}
	if !isDirectory {
		return "", fmt.Errorf("%s is not a folder", resolved)
	}
	if owner != policy.UID {
		return "", fmt.Errorf("%s does not belong to user %d", resolved,
			policy.UID)
	}
	return client.String() + ":" + resolved, nil
}

func (policy Policy) unexportTarget(request Request) (string, error) {
	client, err := policy.client(request.Client)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(request.Path) {
		return "", fmt.Errorf("export path %q is not absolute", request.Path)
	}
	resolved, err := filepath.EvalSymlinks(request.Path)
	if err != nil {
		resolved = filepath.Clean(request.Path)
	}
	return client.String() + ":" + resolved, nil
}

func (policy Policy) client(text string) (netip.Addr, error) {
	client, err := netip.ParseAddr(text)
	if err != nil || !policy.AllowClient(client) {
		return netip.Addr{}, fmt.Errorf("%q is not a box address", text)
	}
	return client, nil
}

// exportOptions uses `all_squash` so that a box cannot create a file that
// root owns on the host.
func (policy Policy) exportOptions(readOnly bool) string {
	mode := "rw"
	if readOnly {
		mode = "ro"
	}
	return fmt.Sprintf("%s,sync,no_subtree_check,all_squash,anonuid=%d,"+
		"anongid=%d", mode, policy.UID, policy.GID)
}
