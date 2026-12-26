package guest

import (
	"bytes"
	"io"
	"log"
	"reflect"
	"strings"
	"testing"

	"prison/internal/guest/boxapi"
)

func TestDispatchAliasesAndSubcommands(t *testing.T) {
	var called string
	var gotArgs []string
	handlers := dispatchHandlers{
		init: func(args []string, _ *log.Logger) int {
			called, gotArgs = "init", args
			return 11
		},
		ready: func(args []string, _ *log.Logger) int {
			called, gotArgs = "ready", args
			return 12
		},
		probe: func(args []string, _, _ io.Writer) int {
			called, gotArgs = "probe", args
			return 13
		},
		ingest: func(args []string, _ io.Reader, _, _ io.Writer) int {
			called, gotArgs = "ingest", args
			return 14
		},
		sign: func(args []string, _ *boxapi.Client, _ io.Reader, _, _ io.Writer) int {
			called, gotArgs = "sign", args
			return 15
		},
		sshSign: func(args []string, _ *boxapi.Client, _ io.Reader, _, _ io.Writer) int {
			called, gotArgs = "ssh-sign", args
			return 16
		},
		packRootfs: func(args []string, _ io.Writer) int {
			called, gotArgs = "pack-rootfs", args
			return 17
		},
	}

	cases := []struct {
		name     string
		program  string
		args     []string
		wantCall string
		wantArgs []string
		wantCode int
	}{
		{
			name:     "prison-sign symlink basename",
			program:  "prison-sign",
			args:     []string{"my-secret", "payload.bin"},
			wantCall: "sign",
			wantArgs: []string{"my-secret", "payload.bin"},
			wantCode: 15,
		},
		{
			name:     "prison-sign full symlink path",
			program:  "/home/dev/.prison/bin/prison-sign",
			args:     []string{"hmac"},
			wantCall: "sign",
			wantArgs: []string{"hmac"},
			wantCode: 15,
		},
		{
			name:     "prison-ssh-sign full symlink path",
			program:  "/home/dev/.prison/bin/prison-ssh-sign",
			args:     []string{"-Y", "sign", "-n", "git"},
			wantCall: "ssh-sign",
			wantArgs: []string{"-Y", "sign", "-n", "git"},
			wantCode: 16,
		},
		{
			name:     "init subcommand",
			program:  "/usr/local/bin/prison-guest",
			args:     []string{"init", "--machine"},
			wantCall: "init",
			wantArgs: []string{"--machine"},
			wantCode: 11,
		},
		{
			name:     "ready subcommand",
			program:  "prison-guest",
			args:     []string{"ready"},
			wantCall: "ready",
			wantArgs: []string{},
			wantCode: 12,
		},
		{
			name:     "probe subcommand",
			program:  "prison-guest",
			args:     []string{"probe", "--command", "git"},
			wantCall: "probe",
			wantArgs: []string{"--command", "git"},
			wantCode: 13,
		},
		{
			name:     "ingest subcommand",
			program:  "prison-guest",
			args:     []string{"ingest", "--dir", "/tmp"},
			wantCall: "ingest",
			wantArgs: []string{"--dir", "/tmp"},
			wantCode: 14,
		},
		{
			name:     "sign subcommand",
			program:  "prison-guest",
			args:     []string{"sign", "key"},
			wantCall: "sign",
			wantArgs: []string{"key"},
			wantCode: 15,
		},
		{
			name:     "ssh-sign subcommand",
			program:  "prison-guest",
			args:     []string{"ssh-sign", "--print-public-key"},
			wantCall: "ssh-sign",
			wantArgs: []string{"--print-public-key"},
			wantCode: 16,
		},
		{
			name:     "pack-rootfs subcommand",
			program:  "prison-guest",
			args:     []string{"pack-rootfs", "/oci", "/work", "/out.ext4"},
			wantCall: "pack-rootfs",
			wantArgs: []string{"/oci", "/work", "/out.ext4"},
			wantCode: 17,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			called, gotArgs = "", nil
			var stdout, stderr bytes.Buffer
			logger := log.New(&stderr, "", 0)
			code := dispatch(tc.program, tc.args, handlers, nil,
				strings.NewReader(""), &stdout, &stderr, logger)
			if code != tc.wantCode {
				t.Fatalf("dispatch() = %d, want %d", code, tc.wantCode)
			}
			if called != tc.wantCall || !reflect.DeepEqual(gotArgs, tc.wantArgs) {
				t.Fatalf("dispatched (%q, %v), want (%q, %v)",
					called, gotArgs, tc.wantCall, tc.wantArgs)
			}
		})
	}
}

func TestDispatchHelpAndErrors(t *testing.T) {
	handlers := dispatchHandlers{}
	logger := log.New(io.Discard, "", 0)

	for _, arg := range []string{"help", "-h", "--help"} {
		var stdout, stderr bytes.Buffer
		code := dispatch("prison-guest", []string{arg}, handlers, nil,
			strings.NewReader(""), &stdout, &stderr, logger)
		if code != 0 {
			t.Fatalf("dispatch(%q) = %d, want 0", arg, code)
		}
		if !strings.Contains(stdout.String(), "pack-rootfs") {
			t.Fatalf("usage missing pack-rootfs: %q", stdout.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("unexpected stderr for %q: %q", arg, stderr.String())
		}
	}

	var stdout, stderr bytes.Buffer
	if code := dispatch("prison-guest", nil, handlers, nil,
		strings.NewReader(""), &stdout, &stderr, logger); code != 2 {
		t.Fatalf("dispatch(empty) = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), "usage: prison-guest") {
		t.Fatalf("empty args stderr = %q, want usage", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := dispatch("prison-guest", []string{"bogus"}, handlers, nil,
		strings.NewReader(""), &stdout, &stderr, logger); code != 2 {
		t.Fatalf("dispatch(bogus) = %d, want 2", code)
	}
	if !strings.Contains(stderr.String(), `"bogus" is not a subcommand`) {
		t.Fatalf("unknown subcommand stderr = %q", stderr.String())
	}
}
