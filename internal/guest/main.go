// Package guest routes `prison-guest` subcommands and runs PID 1 inside a box.
package guest

import (
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"

	"prison/internal/guest/boxapi"
	"prison/internal/guest/egress"
	"prison/internal/guest/ingest"
	"prison/internal/guest/probe"
	"prison/internal/guest/rootfs"
	"prison/internal/guest/sign"
)

type dispatchHandlers struct {
	init       func([]string, *log.Logger) int
	ready      func([]string, *log.Logger) int
	probe      func([]string, io.Writer, io.Writer) int
	ingest     func([]string, io.Reader, io.Writer, io.Writer) int
	sign       func([]string, *boxapi.Client, io.Reader, io.Writer, io.Writer) int
	sshSign    func([]string, *boxapi.Client, io.Reader, io.Writer, io.Writer) int
	packRootfs func([]string, io.Writer) int
}

func defaultHandlers() dispatchHandlers {
	return dispatchHandlers{
		init:       runInit,
		ready:      egress.RunReady,
		probe:      probe.Run,
		ingest:     ingest.Run,
		sign:       sign.Run,
		sshSign:    sign.RunSSH,
		packRootfs: rootfs.Run,
	}
}

// Main runs the `prison-guest` binary. A symlink named `prison-sign` or
// `prison-ssh-sign` runs that subcommand.
func Main(arguments []string) int {
	logger := log.New(os.Stderr, "prison-guest: ", 0)
	client := boxapi.New(boxapi.DefaultTimeout)
	return dispatch(os.Args[0], arguments, defaultHandlers(), client,
		os.Stdin, os.Stdout, os.Stderr, logger)
}

func dispatch(program string, arguments []string, handlers dispatchHandlers,
	client *boxapi.Client, stdin io.Reader, stdout, stderr io.Writer,
	logger *log.Logger) int {
	switch filepath.Base(program) {
	case "prison-sign":
		return handlers.sign(arguments, client, stdin, stdout, stderr)
	case "prison-ssh-sign":
		return handlers.sshSign(arguments, client, stdin, stdout, stderr)
	}
	if len(arguments) == 0 {
		printUsage(stderr)
		return 2
	}
	switch arguments[0] {
	case "init":
		return handlers.init(arguments[1:], logger)
	case "ready":
		return handlers.ready(arguments[1:], logger)
	case "probe":
		return handlers.probe(arguments[1:], stdout, stderr)
	case "ingest":
		return handlers.ingest(arguments[1:], stdin, stdout, stderr)
	case "sign":
		return handlers.sign(arguments[1:], client, stdin, stdout, stderr)
	case "ssh-sign":
		return handlers.sshSign(arguments[1:], client, stdin, stdout, stderr)
	case "pack-rootfs":
		return handlers.packRootfs(arguments[1:], stderr)
	case "help", "-h", "--help":
		printUsage(stdout)
		return 0
	}
	fmt.Fprintf(stderr, "prison-guest: %q is not a subcommand\n",
		arguments[0])
	printUsage(stderr)
	return 2
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, `usage: prison-guest <subcommand> [arguments]

  init <command...>                   run as PID 1 and confine the box
  ready                               exit 0 when the resolver is ready
  probe --command a,b [--term NAME]   report which tools the box has
  ingest [flags]                      extract or save a stream into a directory
  sign <secret> [file]                sign a payload with the broker
  ssh-sign -Y sign -n NS -f KEY FILE  replace ssh-keygen -Y sign
  pack-rootfs <oci> <work> <out>      pack an OCI layout into an ext4 disk
`)
}
