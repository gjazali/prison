//go:build linux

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
	return int64(st.Ctim.Sec)*1e9 + int64(st.Ctim.Nsec), uint64(st.Dev), uint64(st.Ino), true
}
