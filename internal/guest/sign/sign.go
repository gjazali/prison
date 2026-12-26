// Package sign runs the `sign` and `ssh-sign` guest subcommands against the
// broker signing API.
package sign

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"prison/internal/guest/boxapi"
)

func Run(arguments []string, client *boxapi.Client, stdin io.Reader,
	stdout, stderr io.Writer) int {
	if len(arguments) < 1 || len(arguments) > 2 {
		fmt.Fprintln(stderr, "usage: prison-sign <secret> [file]")
		return 2
	}
	secret := arguments[0]
	var payload []byte
	var err error
	if len(arguments) == 2 {
		payload, err = os.ReadFile(arguments[1])
	} else {
		payload, err = io.ReadAll(stdin)
	}
	if err != nil {
		fmt.Fprintf(stderr, "prison-sign: %v\n", err)
		return 1
	}
	signature, err := client.Sign(context.Background(), secret, payload,
		os.Getenv("PRISON_SIGN_NAMESPACE"))
	if err != nil {
		fmt.Fprintf(stderr, "prison-sign: %v\n", err)
		return 1
	}
	fmt.Fprint(stdout, withTrailingNewline(signature))
	return 0
}

func withTrailingNewline(text string) string {
	return strings.TrimRight(text, "\n") + "\n"
}
