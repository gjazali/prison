// Package procrun runs guest helper commands under a PID 1 reap lock and
// parses `/etc/passwd` identities.
package procrun

import (
	"fmt"
	"os/exec"
	"strings"
)

func (r *Runner) Run(name string, arguments ...string) (string, error) {
	r.reapLock.RLock()
	defer r.reapLock.RUnlock()
	output, err := exec.Command(name, arguments...).CombinedOutput()
	text := strings.TrimSpace(string(output))
	if err != nil {
		return text, fmt.Errorf("%s %s: %w: %s", name,
			strings.Join(arguments, " "), err, text)
	}
	return text, nil
}
