//go:build !darwin && !linux

package checkpoint

import "io/fs"

func fileStatIdentity(fs.FileInfo) (int64, uint64, uint64, bool) {
	return 0, 0, 0, false
}
