package guest

import (
	"fmt"
	"os/exec"
	"strings"
)

func (r *commandRunner) run(name string, arguments ...string) (string, error) {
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
