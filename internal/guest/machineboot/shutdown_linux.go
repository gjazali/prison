//go:build linux

package machineboot

import (
	"log"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/sys/unix"

	"prison/internal/guest/procrun"
	"prison/internal/machine"
)

const (
	shutdownTermTimeout = 2 * time.Second
	shutdownKillTimeout = 500 * time.Millisecond
)

// PowerOff ends the microVM because Firecracker exits when the guest powers
// off.
func PowerOff(mountedDisks []machine.Disk, logger *log.Logger) {
	if len(mountedDisks) > 0 {
		terminateRemainingProcesses()
		_ = unix.Chdir("/")
		for _, disk := range mountedDisks {
			if !disk.ReadOnly {
				trimMount(disk.Target)
			}
		}
		unix.Sync()
		for index := len(mountedDisks) - 1; index >= 0; index-- {
			unmountDisk(mountedDisks[index].Target, logger)
		}
	}
	unix.Sync()
	if err := unix.Reboot(unix.LINUX_REBOOT_CMD_POWER_OFF); err != nil {
		logger.Printf("power off: %v", err)
	}
}

func terminateRemainingProcesses() {
	if os.Getpid() != 1 {
		return
	}
	procrun.ReapAll(nil)
	if !hasOtherUserProcesses(1) {
		return
	}
	_ = unix.Kill(-1, unix.SIGTERM)
	if waitForNoOtherUserProcesses(shutdownTermTimeout, 50*time.Millisecond) {
		return
	}
	_ = unix.Kill(-1, unix.SIGKILL)
	_ = waitForNoOtherUserProcesses(shutdownKillTimeout, 25*time.Millisecond)
}

func waitForNoOtherUserProcesses(timeout, interval time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		procrun.ReapAll(nil)
		if !hasOtherUserProcesses(1) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(interval)
	}
}

func hasOtherUserProcesses(selfPID int) bool {
	return hasOtherUserProcessesIn("/proc", selfPID)
}

// hasOtherUserProcessesIn skips kernel threads and zombies, which have an
// empty `<procDir>/<pid>/cmdline`.
func hasOtherUserProcessesIn(procDir string, selfPID int) bool {
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 || pid == selfPID {
			continue
		}
		cmdline, err := os.ReadFile(filepath.Join(procDir, entry.Name(), "cmdline"))
		if err == nil && len(cmdline) > 0 {
			return true
		}
	}
	return false
}
