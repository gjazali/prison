//go:build darwin

package vz

import "golang.org/x/sys/unix"

func processCommandLine(pid int) string {
	if pid <= 0 {
		return ""
	}
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return ""
	}
	return parseDarwinProcArgs2(raw)
}
