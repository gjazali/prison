// Package machineboot initializes microVM mounts, extra disks, initramfs
// switch-root, and clean power-off for `prison-guest`.
package machineboot

import (
	"encoding/binary"
	"math"
)

const (
	diskProbeBytes            = 4096
	ext4BlocksCountLoOffset   = 1028
	ext4LogBlockSizeOffset    = 1048
	ext4MagicOffset           = 1080
	ext4FeatureIncompatOffset = 1120
	ext4BlocksCountHiOffset   = 1360
	ext4SuperblockMagic       = 0xEF53
	ext4FeatureIncompat64Bit  = 0x0080
	ext4MaxLogBlockSize       = 6
)

type diskState int

const (
	diskBlank diskState = iota
	diskExt4
	diskUnknown
)

func classifyDiskHeader(header []byte) diskState {
	if len(header) < diskProbeBytes {
		return diskUnknown
	}
	if binary.LittleEndian.Uint16(
		header[ext4MagicOffset:ext4MagicOffset+2],
	) == ext4SuperblockMagic {
		return diskExt4
	}
	for _, value := range header {
		if value != 0 {
			return diskUnknown
		}
	}
	return diskBlank
}

// ext4FilesystemBytes returns the filesystem size and block size recorded in
// an ext4 superblock inside the first 4096 bytes of a disk.
func ext4FilesystemBytes(header []byte) (uint64, uint64, bool) {
	if classifyDiskHeader(header) != diskExt4 {
		return 0, 0, false
	}
	logBlockSize := binary.LittleEndian.Uint32(
		header[ext4LogBlockSizeOffset : ext4LogBlockSizeOffset+4],
	)
	if logBlockSize > ext4MaxLogBlockSize {
		return 0, 0, false
	}
	blockSize := uint64(1024) << logBlockSize
	blocksCount := uint64(binary.LittleEndian.Uint32(
		header[ext4BlocksCountLoOffset : ext4BlocksCountLoOffset+4],
	))
	incompat := binary.LittleEndian.Uint32(
		header[ext4FeatureIncompatOffset : ext4FeatureIncompatOffset+4],
	)
	if incompat&ext4FeatureIncompat64Bit != 0 {
		blocksHi := uint64(binary.LittleEndian.Uint32(
			header[ext4BlocksCountHiOffset : ext4BlocksCountHiOffset+4],
		))
		blocksCount |= blocksHi << 32
	}
	if blocksCount == 0 || blocksCount > math.MaxUint64/blockSize {
		return 0, 0, false
	}
	return blocksCount * blockSize, blockSize, true
}

func ext4NeedsResize(header []byte, deviceBytes uint64) bool {
	if deviceBytes == 0 {
		return false
	}
	fsBytes, blockSize, ok := ext4FilesystemBytes(header)
	if !ok {
		return true
	}
	if deviceBytes <= fsBytes {
		return false
	}
	return deviceBytes-fsBytes >= blockSize
}
