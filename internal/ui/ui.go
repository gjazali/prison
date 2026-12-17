package ui

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"text/tabwriter"

	"golang.org/x/term"
)

// ExitError carries an exit status. An empty `Message` means that the caller
// printed the reason.
type ExitError struct {
	Status  int
	Message string
}

func (e *ExitError) Error() string { return e.Message }

func Exit(status int, format string, arguments ...any) error {
	return &ExitError{Status: status, Message: fmt.Sprintf(format, arguments...)}
}

// Console binds user-facing output, prompts, and terminal checks to injectable
// streams. Nil stream fields fall back to os.Stdin, os.Stdout, and os.Stderr.
type Console struct {
	In            io.Reader
	Out           io.Writer
	Err           io.Writer
	InIsTerminal  func() bool
	OutIsTerminal func() bool
	ConfirmPrompt func(question string) bool
	ReadPassword  func(prompt string) (string, error)

	readerMu sync.Mutex
	reader   *bufio.Reader
	readerIn io.Reader
}

// NewConsole creates a Console bound to in, out, and err.
func NewConsole(in io.Reader, out, err io.Writer) *Console {
	return &Console{In: in, Out: out, Err: err}
}

var (
	defaultMu      sync.RWMutex
	defaultConsole = &Console{}
)

// Default returns the process-wide default Console.
func Default() *Console {
	defaultMu.RLock()
	c := defaultConsole
	defaultMu.RUnlock()
	return c
}

// SetDefault replaces the default Console and returns a function that restores
// the previous default.
func SetDefault(c *Console) func() {
	if c == nil {
		c = &Console{}
	}
	defaultMu.Lock()
	previous := defaultConsole
	defaultConsole = c
	defaultMu.Unlock()
	return func() {
		defaultMu.Lock()
		defaultConsole = previous
		defaultMu.Unlock()
	}
}

func (c *Console) inReader() io.Reader {
	if c != nil && c.In != nil {
		return c.In
	}
	return os.Stdin
}

func (c *Console) outWriter() io.Writer {
	if c != nil && c.Out != nil {
		return c.Out
	}
	return os.Stdout
}

func (c *Console) errWriter() io.Writer {
	if c != nil && c.Err != nil {
		return c.Err
	}
	return os.Stderr
}

func (c *Console) bufferedIn() *bufio.Reader {
	in := c.inReader()
	c.readerMu.Lock()
	defer c.readerMu.Unlock()
	if c.reader == nil || c.readerIn != in {
		c.reader = bufio.NewReader(in)
		c.readerIn = in
	}
	return c.reader
}

func (c *Console) Warn(format string, arguments ...any) {
	fmt.Fprintf(c.errWriter(), "warn: "+format+"\n", arguments...)
}

func (c *Console) Progress(format string, arguments ...any) {
	fmt.Fprintf(c.errWriter(), "==> "+format+"\n", arguments...)
}

func (c *Console) Summary(key string, format string, arguments ...any) {
	fmt.Fprintf(c.outWriter(), "==> %-9s %s\n", key, fmt.Sprintf(format, arguments...))
}

func (c *Console) StdinIsTerminal() bool {
	if c != nil && c.InIsTerminal != nil {
		return c.InIsTerminal()
	}
	file, ok := c.inReader().(*os.File)
	return ok && term.IsTerminal(int(file.Fd()))
}

func (c *Console) StdoutIsTerminal() bool {
	if c != nil && c.OutIsTerminal != nil {
		return c.OutIsTerminal()
	}
	file, ok := c.outWriter().(*os.File)
	return ok && term.IsTerminal(int(file.Fd()))
}

func (c *Console) Confirm(question string) bool {
	if c != nil && c.ConfirmPrompt != nil {
		return c.ConfirmPrompt(question)
	}
	if !c.StdinIsTerminal() {
		return false
	}
	fmt.Fprintf(c.errWriter(), "%s [y/N] ", question)
	line, err := c.bufferedIn().ReadString('\n')
	if err != nil && line == "" {
		return false
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes"
}

func (c *Console) ReadSecret(prompt string) (string, error) {
	if c != nil && c.ReadPassword != nil {
		return c.ReadPassword(prompt)
	}
	if !c.StdinIsTerminal() {
		return "", fmt.Errorf("%s needs a terminal", strings.TrimSuffix(prompt, ": "))
	}
	file, ok := c.inReader().(*os.File)
	if !ok {
		return "", fmt.Errorf("%s needs a terminal", strings.TrimSuffix(prompt, ": "))
	}
	fmt.Fprint(c.errWriter(), prompt)
	value, err := term.ReadPassword(int(file.Fd()))
	fmt.Fprintln(c.errWriter())
	if err != nil {
		return "", err
	}
	return string(value), nil
}

func Warn(format string, arguments ...any) {
	Default().Warn(format, arguments...)
}

func Progress(format string, arguments ...any) {
	Default().Progress(format, arguments...)
}

func Summary(key string, format string, arguments ...any) {
	Default().Summary(key, format, arguments...)
}

func StdinIsTerminal() bool {
	return Default().StdinIsTerminal()
}

func StdoutIsTerminal() bool {
	return Default().StdoutIsTerminal()
}

func Confirm(question string) bool {
	return Default().Confirm(question)
}

func ReadSecret(prompt string) (string, error) {
	return Default().ReadSecret(prompt)
}

func TerminalSize() (rows, columns int) {
	columns, rows, err := term.GetSize(int(os.Stdout.Fd()))
	if err != nil || rows <= 0 || columns <= 0 {
		return 24, 80
	}
	return rows, columns
}

func Table(w io.Writer, rows [][]string) error {
	writer := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, row := range rows {
		if _, err := fmt.Fprintln(writer, strings.Join(row, "\t")); err != nil {
			return err
		}
	}
	return writer.Flush()
}

func Indent(text, prefix string) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	for i, line := range lines {
		lines[i] = prefix + line
	}
	return strings.Join(lines, "\n")
}
