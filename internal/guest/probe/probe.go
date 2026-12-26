// Package probe reports which commands and terminfo entries exist inside a box.
package probe

import (
	"flag"
	"fmt"
	"io"
	"os/exec"
	"strings"

	"prison/internal/unixrpc"
)

type report struct {
	Commands map[string]bool `json:"commands"`
	Terminfo bool            `json:"terminfo"`
}

func Run(arguments []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("probe", flag.ContinueOnError)
	flags.SetOutput(stderr)
	commandList := flags.String("command", "",
		"comma-separated commands to look up on PATH")
	terminal := flags.String("term", "",
		"terminal name whose terminfo entry to check")
	if err := flags.Parse(arguments); err != nil {
		return 2
	}
	result := probe(splitCommaList(*commandList), *terminal, exec.LookPath,
		terminfoPresent)
	if err := unixrpc.WriteJSONLine(stdout, result); err != nil {
		fmt.Fprintf(stderr, "prison-guest: %v\n", err)
		return 1
	}
	return 0
}

func probe(commands []string, terminal string,
	lookPath func(string) (string, error),
	hasTerminfo func(string) bool) report {
	result := report{Commands: map[string]bool{}}
	for _, command := range commands {
		_, err := lookPath(command)
		result.Commands[command] = err == nil
	}
	if terminal != "" {
		result.Terminfo = hasTerminfo(terminal)
	}
	return result
}

func terminfoPresent(name string) bool {
	return exec.Command("infocmp", name).Run() == nil
}

func splitCommaList(text string) []string {
	var items []string
	for _, item := range strings.Split(text, ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}
	return items
}
