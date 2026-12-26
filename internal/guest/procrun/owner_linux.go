//go:build linux

package procrun

import (
	"os"

	"golang.org/x/sys/unix"
)

// EnsureOwner skips a path that `id` owns because `chown` fails on an NFS
// share, where the files belong to the host user.
func EnsureOwner(path string, id Identity) error {
	var status unix.Stat_t
	if err := unix.Stat(path, &status); err != nil {
		return err
	}
	if int(status.Uid) == id.UID && int(status.Gid) == id.GID {
		return nil
	}
	return os.Chown(path, id.UID, id.GID)
}
