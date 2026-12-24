//go:build linux

package guest

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"

	"prison/internal/machine"
)

const (
	switchedRootEnv = "PRISON_SWITCHED_ROOT"
	switchRootStage = "/newroot"
)

// maybeSwitchInitramfsRoot moves PID 1 off the kernel's initial `rootfs`
// (initramfs) onto a mounted `tmpfs` root and re-execs `prison-guest`.
//
// Linux's `pivot_root(2)` rejects a root mount that has no parent mount
// (`!mnt_has_parent(root_mnt)`), which causes OCI runtimes (`runc` under
// `buildkitd`) to fail with `pivot_root .: invalid argument` when PID 1 runs
// directly on raw initramfs. Moving a `tmpfs` mount onto `/` gives `/` a valid
// parent mount (`rootfs`) while freeing the original initramfs entries.
func maybeSwitchInitramfsRoot() error {
	if os.Getpid() != 1 || os.Getenv(switchedRootEnv) == "1" {
		return nil
	}
	var fsStat unix.Statfs_t
	if err := unix.Statfs("/", &fsStat); err != nil {
		return fmt.Errorf("statfs /: %w", err)
	}
	fsType := int64(fsStat.Type)
	if fsType != int64(unix.RAMFS_MAGIC) && fsType != int64(unix.TMPFS_MAGIC) {
		return nil
	}

	var rootStat unix.Stat_t
	if err := unix.Lstat("/", &rootStat); err != nil {
		return fmt.Errorf("lstat /: %w", err)
	}

	if err := os.MkdirAll(switchRootStage, 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", switchRootStage, err)
	}
	if err := unix.Mount("tmpfs", switchRootStage, "tmpfs", 0, "mode=0755"); err != nil {
		return fmt.Errorf("mount tmpfs on %s: %w", switchRootStage, err)
	}

	entries, err := os.ReadDir("/")
	if err != nil {
		return fmt.Errorf("readdir /: %w", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == "newroot" || name == "." || name == ".." {
			continue
		}
		src := "/" + name
		dst := filepath.Join(switchRootStage, name)
		if err := copyInitramfsEntry(src, dst, uint64(rootStat.Dev)); err != nil {
			return fmt.Errorf("copy %s: %w", src, err)
		}
		deleteInitramfsEntry(src, uint64(rootStat.Dev))
	}

	if err := unix.Chdir(switchRootStage); err != nil {
		return fmt.Errorf("chdir %s: %w", switchRootStage, err)
	}
	if err := unix.Mount(".", "/", "", unix.MS_MOVE, ""); err != nil {
		return fmt.Errorf("move mount to /: %w", err)
	}
	if err := unix.Chroot("."); err != nil {
		return fmt.Errorf("chroot: %w", err)
	}
	if err := unix.Chdir("/"); err != nil {
		return fmt.Errorf("chdir /: %w", err)
	}

	env := append(os.Environ(), switchedRootEnv+"=1")
	return unix.Exec(machine.GuestBinary, os.Args, env)
}

func copyInitramfsEntry(src, dst string, rootDev uint64) error {
	var st unix.Stat_t
	if err := unix.Lstat(src, &st); err != nil {
		return err
	}
	fileType := st.Mode & unix.S_IFMT
	if uint64(st.Dev) != rootDev {
		if fileType == unix.S_IFDIR {
			_ = os.MkdirAll(dst, 0o755)
		}
		return nil
	}

	switch fileType {
	case unix.S_IFDIR:
		if err := os.MkdirAll(dst, 0o755); err != nil {
			return err
		}
		children, err := os.ReadDir(src)
		if err != nil {
			return err
		}
		for _, child := range children {
			if err := copyInitramfsEntry(
				filepath.Join(src, child.Name()),
				filepath.Join(dst, child.Name()),
				rootDev,
			); err != nil {
				return err
			}
		}
		_ = unix.Chown(dst, int(st.Uid), int(st.Gid))
		return unix.Chmod(dst, uint32(st.Mode&0o7777))

	case unix.S_IFLNK:
		target, err := os.Readlink(src)
		if err != nil {
			return err
		}
		if err := os.Symlink(target, dst); err != nil {
			return err
		}
		_ = unix.Lchown(dst, int(st.Uid), int(st.Gid))
		return nil

	case unix.S_IFREG:
		in, err := os.Open(src)
		if err != nil {
			return err
		}
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			in.Close()
			return err
		}
		_, copyErr := io.Copy(out, in)
		in.Close()
		closeErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		_ = unix.Chown(dst, int(st.Uid), int(st.Gid))
		return unix.Chmod(dst, uint32(st.Mode&0o7777))

	case unix.S_IFCHR, unix.S_IFBLK, unix.S_IFIFO, unix.S_IFSOCK:
		if err := unix.Mknod(dst, uint32(st.Mode), int(st.Rdev)); err != nil {
			return err
		}
		_ = unix.Chown(dst, int(st.Uid), int(st.Gid))
		return unix.Chmod(dst, uint32(st.Mode&0o7777))
	}
	return nil
}

func deleteInitramfsEntry(path string, rootDev uint64) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil || uint64(st.Dev) != rootDev {
		return
	}
	if st.Mode&unix.S_IFMT == unix.S_IFDIR {
		children, _ := os.ReadDir(path)
		for _, child := range children {
			deleteInitramfsEntry(filepath.Join(path, child.Name()), rootDev)
		}
		_ = unix.Rmdir(path)
		return
	}
	_ = unix.Unlink(path)
}
