//go:build e2e && darwin

package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func tempBaseDir() string {
	// Keep Unix domain socket paths inside PRISON_ROOT well below macOS's
	// 104-byte sockaddr_un.sun_path limit.
	return "/tmp"
}

func systemCABundlePath() string {
	return "/etc/ssl/cert.pem"
}

func requirePlatformPrereqs(t *testing.T) {
	t.Helper()
	helper := os.Getenv("PRISON_VZ_HELPER")
	if helper == "" {
		prisonBin := resolvePrisonBinary(t)
		sibling := filepath.Join(filepath.Dir(prisonBin), "prison-vz")
		if _, err := os.Stat(sibling); err == nil {
			helper = sibling
		} else if found, err := exec.LookPath("prison-vz"); err == nil {
			helper = found
		}
	}
	if helper == "" {
		skipOutsideCI(t, "`prison-vz` helper not found; run `make build`")
	}
	out, err := exec.Command(helper, "check").CombinedOutput()
	if err != nil {
		skipOutsideCI(t, "Virtualization.framework is not ready: "+strings.TrimSpace(string(out)))
	}
}

func cleanupTestNetwork(string) {}

func saveHostFirewall(*testing.T) func() {
	return func() {}
}
