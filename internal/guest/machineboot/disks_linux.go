//go:build linux

package machineboot

import (
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"unsafe"

	"golang.org/x/sys/unix"

	"prison/internal/guest/procrun"
	"prison/internal/machine"
)

// fitrimIoctl is Linux `_IOWR('X', 121, struct fstrim_range)`.
const fitrimIoctl = 0xC0185879

type fstrimRange struct {
	Start  uint64
	Len    uint64
	MinLen uint64
}

func mountDisks(
	disks []machine.Disk, runner *procrun.Runner, logger *log.Logger,
) ([]machine.Disk, error) {
	if len(disks) == 0 {
		return nil, nil
	}
	dev := procrun.LookupDev()
	mounted := make([]machine.Disk, 0, len(disks))
	for _, disk := range disks {
		mountedDisk, err := mountOneDisk(disk, dev, runner, logger)
		if err != nil {
			return mounted, err
		}
		mounted = append(mounted, mountedDisk)
	}
	return mounted, nil
}

func mountOneDisk(
	disk machine.Disk, dev procrun.Identity, runner *procrun.Runner,
	logger *log.Logger,
) (machine.Disk, error) {
	if disk.Device == "" {
		return machine.Disk{}, errors.New("disk configuration has no device path")
	}
	target := filepath.Clean(disk.Target)
	if !filepath.IsAbs(disk.Target) || target == "/" {
		return machine.Disk{}, fmt.Errorf("disk target %q is not valid", disk.Target)
	}
	disk.Target = target
	header, deviceBytes, sizeErr, err := probeDiskDevice(disk.Device)
	if err != nil {
		return machine.Disk{}, err
	}

	fresh := false
	switch classifyDiskHeader(header) {
	case diskBlank:
		if disk.ReadOnly {
			return machine.Disk{}, fmt.Errorf(
				"%s is blank and cannot be mounted read-only", disk.Device)
		}
		if _, err := runner.Run(
			"mkfs.ext4", "-q", "-F", "-m", "0", disk.Device,
		); err != nil {
			return machine.Disk{}, fmt.Errorf("cannot format %s: %w", disk.Device, err)
		}
		fresh = true
	case diskExt4:
	default:
		return machine.Disk{}, fmt.Errorf(
			"%s has unrecognized data and will not be formatted", disk.Device)
	}

	if err := os.MkdirAll(target, 0o755); err != nil {
		return machine.Disk{}, fmt.Errorf("cannot create %s: %w", target, err)
	}
	flags := uintptr(unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOATIME)
	options := "discard"
	if disk.ReadOnly {
		flags |= unix.MS_RDONLY
		options = "noload"
	}
	if err := unix.Mount(
		disk.Device, target, "ext4", flags, options,
	); err != nil {
		return machine.Disk{}, fmt.Errorf(
			"cannot mount %s on %s: %w", disk.Device, target, err)
	}
	if disk.ReadOnly {
		return disk, nil
	}
	if fresh {
		_ = os.Remove(filepath.Join(target, "lost+found"))
	} else if sizeErr != nil || ext4NeedsResize(header, deviceBytes) {
		if _, err := runner.Run("resize2fs", disk.Device); err != nil {
			logger.Printf("disk resize %s: %v", disk.Device, err)
		}
	}
	if err := procrun.EnsureOwner(target, dev); err != nil {
		_ = unix.Unmount(target, 0)
		return machine.Disk{}, fmt.Errorf("cannot set ownership of %s: %w", target, err)
	}
	return disk, nil
}

func probeDiskDevice(device string) ([]byte, uint64, error, error) {
	file, err := os.Open(device)
	if err != nil {
		return nil, 0, nil, fmt.Errorf("cannot open %s: %w", device, err)
	}
	defer file.Close()

	header := make([]byte, diskProbeBytes)
	if _, err := io.ReadFull(file, header); err != nil {
		return nil, 0, nil, fmt.Errorf("cannot read %s: %w", device, err)
	}
	deviceBytes, sizeErr := blockDeviceSize(file)
	return header, deviceBytes, sizeErr, nil
}

func blockDeviceSize(file *os.File) (uint64, error) {
	raw, err := file.SyscallConn()
	if err != nil {
		return 0, err
	}
	var size uint64
	var ioctlErr error
	if err := raw.Control(func(fd uintptr) {
		_, _, errno := unix.Syscall(
			unix.SYS_IOCTL,
			fd,
			unix.BLKGETSIZE64,
			uintptr(unsafe.Pointer(&size)),
		)
		if errno != 0 {
			ioctlErr = errno
		}
	}); err != nil {
		return 0, err
	}
	if ioctlErr != nil {
		return 0, ioctlErr
	}
	return size, nil
}

// trimMount calls `FITRIM` directly from PID 1 because `PR_CAPBSET_DROP` drops
// `CAP_SYS_ADMIN` from child processes while PID 1 retains it.
func trimMount(target string) {
	dir, err := os.Open(target)
	if err != nil {
		return
	}
	defer dir.Close()

	raw, err := dir.SyscallConn()
	if err != nil {
		return
	}
	trim := fstrimRange{
		Start:  0,
		Len:    math.MaxUint64,
		MinLen: 0,
	}
	_ = raw.Control(func(fd uintptr) {
		_, _, _ = unix.Syscall(
			unix.SYS_IOCTL,
			fd,
			fitrimIoctl,
			uintptr(unsafe.Pointer(&trim)),
		)
	})
}

func unmountDisk(target string, logger *log.Logger) {
	err := unix.Unmount(target, 0)
	if err == nil || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOENT) {
		return
	}
	remountFlags := uintptr(
		unix.MS_REMOUNT | unix.MS_RDONLY |
			unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOATIME,
	)
	if remountErr := unix.Mount(
		"", target, "", remountFlags, "",
	); remountErr != nil {
		logger.Printf("unmount %s: %v (remount read-only: %v)",
			target, err, remountErr)
		return
	}
	logger.Printf("unmount %s: %v (remounted read-only)", target, err)
}
