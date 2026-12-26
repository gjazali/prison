// Package agent serves host-to-guest vsock RPCs for exec, port forwarding,
// ping, and shutdown, and dials host vsock listeners from inside a microVM.
package agent

import (
	"bufio"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"prison/internal/guest/procrun"
	"prison/internal/machine"
)

const maxAgentRequestBytes = 1 << 16

func readRequestLine(reader *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		fragment, err := reader.ReadSlice('\n')
		if err == nil {
			fragment = fragment[:len(fragment)-1]
			if len(line)+len(fragment) > maxAgentRequestBytes {
				return nil, errors.New("the request line is too long")
			}
			return append(line, fragment...), nil
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			if len(line)+len(fragment) > maxAgentRequestBytes {
				return nil, errors.New("the request line is too long")
			}
			line = append(line, fragment...)
			continue
		}
		return nil, err
	}
}

func execEnvironment(base []string, request machine.ExecRequest) []string {
	values := map[string]string{}
	var order []string
	set := func(assignment string) {
		name, value, found := strings.Cut(assignment, "=")
		if !found || name == "PRISON_TOKEN" {
			return
		}
		if _, seen := values[name]; !seen {
			order = append(order, name)
		}
		values[name] = value
	}
	for _, assignment := range base {
		set(assignment)
	}
	for _, assignment := range request.Environment {
		set(assignment)
	}
	explicit := map[string]bool{}
	for _, assignment := range request.Environment {
		name, _, _ := strings.Cut(assignment, "=")
		explicit[name] = true
	}
	if identity, found := procrun.LookupByUID(request.UID); found {
		for _, pair := range []struct{ name, value string }{
			{"HOME", identity.Home},
			{"USER", identity.Name},
			{"LOGNAME", identity.Name},
		} {
			if !explicit[pair.name] {
				set(pair.name + "=" + pair.value)
			}
		}
	}
	result := make([]string, 0, len(order))
	for _, name := range order {
		result = append(result, name+"="+values[name])
	}
	return result
}

func environmentValue(environment []string, name string) string {
	value := ""
	for _, assignment := range environment {
		if found, ok := strings.CutPrefix(assignment, name+"="); ok {
			value = found
		}
	}
	return value
}

// lookPathIn uses the PATH of the request because the PATH of the agent can
// differ.
func lookPathIn(name, path string) (string, error) {
	if strings.Contains(name, "/") {
		return name, nil
	}
	for _, directory := range filepath.SplitList(path) {
		candidate := filepath.Join(directory, name)
		info, err := os.Stat(candidate)
		if err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", errors.New(name + ": command not found")
}
