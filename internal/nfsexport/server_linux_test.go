//go:build linux

package nfsexport

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"prison/internal/unixrpc"
)

func TestServerExportsForTheUser(t *testing.T) {
	folder := t.TempDir()
	socket := filepath.Join(t.TempDir(), "helper.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	policy := testPolicy()
	policy.UID = os.Getuid()
	var calls []string
	server := helperServer{
		policy: policy,
		exportfs: func(ctx context.Context, arguments ...string) (string,
			error) {
			calls = append(calls, strings.Join(arguments, " "))
			return "", nil
		},
		ownerOf: ownerOfPath,
		logger:  log.New(io.Discard, "", 0),
	}
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			server.handle(connection)
		}
	}()
	ctx := context.Background()
	err = Ask(ctx, socket, Request{Operation: OperationExport, Path: folder,
		Client: "192.168.150.10", ReadOnly: true})
	if err != nil {
		t.Fatalf("Ask(export) = %v, want nil", err)
	}
	err = Ask(ctx, socket, Request{Operation: OperationExport, Path: "/etc",
		Client: "192.168.150.10"})
	if err == nil || !strings.Contains(err.Error(), "does not belong") {
		t.Errorf("Ask(export /etc) = %v, want \"does not belong\"", err)
	}
	if len(calls) != 1 || !strings.HasPrefix(calls[0], "-o ro,") ||
		!strings.HasSuffix(calls[0], "192.168.150.10:"+folder) {
		t.Errorf("exportfs calls = %q, want one read-only export", calls)
	}
}

func TestCheckPeerReturnsControlErrorOnClosedSocket(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "closed.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	conn, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}

	server := helperServer{
		policy: testPolicy(),
		logger: log.New(io.Discard, "", 0),
	}
	if err := server.checkPeer(conn); err == nil {
		t.Fatal("checkPeer(closed) = nil error, want error")
	}
}

func TestServerRejectsOversizedRequest(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "oversized.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	policy := testPolicy()
	policy.UID = os.Getuid()
	server := helperServer{
		policy: policy,
		logger: log.New(io.Discard, "", 0),
	}
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		server.handle(conn)
	}()

	conn, err := net.Dial("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	oversized := strings.Repeat("a", maxMessageBytes+1) + "\n"
	if _, err := io.WriteString(conn, oversized); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		t.Fatalf("ReadBytes: %v", err)
	}
	var response Response
	if err := json.Unmarshal(line, &response); err != nil {
		t.Fatalf("Unmarshal(%q): %v", line, err)
	}
	if !strings.Contains(response.Error, unixrpc.ErrMessageTooLarge.Error()) {
		t.Fatalf("response.Error = %q, want %q", response.Error,
			unixrpc.ErrMessageTooLarge.Error())
	}
}

func TestResolveExportfsPath(t *testing.T) {
	notFound := func(string) (string, error) {
		return "", errors.New("not found")
	}
	if got := resolveExportfsPathWith(
		func(string) (string, error) { return "/sbin/exportfs", nil },
		func(string) bool { return false },
	); got != "/sbin/exportfs" {
		t.Errorf("resolveExportfsPathWith(PATH) = %q, want /sbin/exportfs", got)
	}
	if got := resolveExportfsPathWith(
		notFound,
		func(path string) bool { return path == defaultExportfsPath },
	); got != defaultExportfsPath {
		t.Errorf("resolveExportfsPathWith(fallback) = %q, want %s",
			got, defaultExportfsPath)
	}
	if got := resolveExportfsPathWith(
		notFound,
		func(string) bool { return false },
	); got != "exportfs" {
		t.Errorf("resolveExportfsPathWith(missing) = %q, want exportfs", got)
	}
}
