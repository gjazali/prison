package cli

import (
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"prison/internal/ui"
)

type linePrompter struct {
	console *ui.Console
}

func newLinePrompter(console *ui.Console) *linePrompter {
	return &linePrompter{console: console}
}

func (p *linePrompter) writer() io.Writer {
	return p.console.ErrWriter()
}

func (p *linePrompter) line(prompt string) (string, error) {
	return p.console.ReadLine(prompt)
}

func (p *linePrompter) confirm(question string, defaultYes bool) (bool, error) {
	hint := "[y/N]"
	if defaultYes {
		hint = "[Y/n]"
	}
	for {
		answer, err := p.line(fmt.Sprintf("%s %s ", question, hint))
		if err != nil {
			if errors.Is(err, io.EOF) {
				return defaultYes, nil
			}
			return false, err
		}
		switch strings.ToLower(answer) {
		case "":
			return defaultYes, nil
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		default:
			fmt.Fprintln(p.writer(), "answer y or n")
		}
	}
}

func (p *linePrompter) choose(header string, choices []string) (string, error) {
	fmt.Fprintln(p.writer(), header)
	for index, choice := range choices {
		fmt.Fprintf(p.writer(), "  %d) %s\n", index+1, choice)
	}
	answer, err := p.line(fmt.Sprintf("choose [1-%d]: ", len(choices)))
	if err != nil {
		return "", fmt.Errorf("cannot read selection: %w", err)
	}
	number, err := strconv.Atoi(answer)
	if err != nil || number < 1 || number > len(choices) {
		return "", fmt.Errorf("choose a number from 1 to %d", len(choices))
	}
	return choices[number-1], nil
}

func inmateApprovalFunction(
	console *ui.Console, question string, assumeYes bool,
) func(string) bool {
	return func(description string) bool {
		fmt.Fprint(console.OutWriter(), description)
		if assumeYes {
			return true
		}
		return console.Confirm(question)
	}
}
