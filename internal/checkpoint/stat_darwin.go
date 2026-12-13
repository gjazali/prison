//go:build darwin

package checkpoint

import (
	"io/fs"
	"syscall"
)

func fileStatIdentity(info fs.FileInfo) (ctimeNano int64, dev, ino uint64, ok bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, 0, false
	}
	return st.Ctimespec.Nano(), uint64(st.Dev), st.Ino, true
}
