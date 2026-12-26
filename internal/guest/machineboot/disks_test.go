package machineboot

import (
	"encoding/binary"
	"testing"
)

func makeExt4Header(
	logBlockSize uint32, blocksCount uint64, incompat uint32,
) []byte {
	header := make([]byte, diskProbeBytes)
	binary.LittleEndian.PutUint16(
		header[ext4MagicOffset:ext4MagicOffset+2], ext4SuperblockMagic,
	)
	binary.LittleEndian.PutUint32(
		header[ext4LogBlockSizeOffset:ext4LogBlockSizeOffset+4], logBlockSize,
	)
	binary.LittleEndian.PutUint32(
		header[ext4BlocksCountLoOffset:ext4BlocksCountLoOffset+4],
		uint32(blocksCount),
	)
	binary.LittleEndian.PutUint32(
		header[ext4FeatureIncompatOffset:ext4FeatureIncompatOffset+4], incompat,
	)
	binary.LittleEndian.PutUint32(
		header[ext4BlocksCountHiOffset:ext4BlocksCountHiOffset+4],
		uint32(blocksCount>>32),
	)
	return header
}

func TestClassifyDiskHeader(t *testing.T) {
	if got := classifyDiskHeader(make([]byte, diskProbeBytes)); got != diskBlank {
		t.Errorf("all-zero header = %v, want diskBlank", got)
	}
	if got := classifyDiskHeader(makeExt4Header(2, 1024, 0)); got != diskExt4 {
		t.Errorf("ext4 header = %v, want diskExt4", got)
	}
	for _, short := range [][]byte{nil, make([]byte, 1082), make([]byte, diskProbeBytes-1)} {
		if got := classifyDiskHeader(short); got != diskUnknown {
			t.Errorf("short header len %d = %v, want diskUnknown", len(short), got)
		}
	}
	foreign := make([]byte, diskProbeBytes)
	foreign[510] = 0x55
	foreign[511] = 0xAA
	if got := classifyDiskHeader(foreign); got != diskUnknown {
		t.Errorf("MBR header = %v, want diskUnknown", got)
	}
	tailByte := make([]byte, diskProbeBytes)
	tailByte[diskProbeBytes-1] = 1
	if got := classifyDiskHeader(tailByte); got != diskUnknown {
		t.Errorf("non-zero tail header = %v, want diskUnknown", got)
	}
}

func TestExt4FilesystemBytesAndNeedsResize(t *testing.T) {
	const gib64 = uint64(64) << 30
	header64G := makeExt4Header(2, gib64/4096, 0)
	fsBytes, blockSize, ok := ext4FilesystemBytes(header64G)
	if !ok || fsBytes != gib64 || blockSize != 4096 {
		t.Fatalf("ext4FilesystemBytes(64G) = %d, %d, %v, want %d, 4096, true",
			fsBytes, blockSize, ok, gib64)
	}
	if ext4NeedsResize(header64G, gib64) {
		t.Error("ext4NeedsResize(exact 64G) = true, want false")
	}
	if ext4NeedsResize(header64G, gib64+2048) {
		t.Error("ext4NeedsResize(sub-block growth) = true, want false")
	}
	if !ext4NeedsResize(header64G, gib64+4096) {
		t.Error("ext4NeedsResize(+1 block) = false, want true")
	}
	if !ext4NeedsResize(header64G, uint64(128)<<30) {
		t.Error("ext4NeedsResize(128G) = false, want true")
	}
	if ext4NeedsResize(header64G, uint64(32)<<30) {
		t.Error("ext4NeedsResize(smaller) = true, want false")
	}
	if ext4NeedsResize(header64G, 0) {
		t.Error("ext4NeedsResize(0) = true, want false")
	}

	// High block bits count only when `EXT4_FEATURE_INCOMPAT_64BIT` is set.
	highBlocks := (uint64(1) << 32) + 1024
	headerNo64Bit := makeExt4Header(2, highBlocks, 0)
	fsBytes, _, ok = ext4FilesystemBytes(headerNo64Bit)
	if !ok || fsBytes != 1024*4096 {
		t.Fatalf("without 64-bit flag: fsBytes = %d, %v, want %d, true",
			fsBytes, ok, 1024*4096)
	}
	header64Bit := makeExt4Header(2, highBlocks, ext4FeatureIncompat64Bit)
	fsBytes, _, ok = ext4FilesystemBytes(header64Bit)
	if !ok || fsBytes != highBlocks*4096 {
		t.Fatalf("with 64-bit flag: fsBytes = %d, %v, want %d, true",
			fsBytes, ok, highBlocks*4096)
	}

	badBlockSize := makeExt4Header(ext4MaxLogBlockSize+1, 1024, 0)
	if _, _, ok := ext4FilesystemBytes(badBlockSize); ok {
		t.Error("ext4FilesystemBytes(bad logBlockSize) = ok, want false")
	}
	if !ext4NeedsResize(badBlockSize, gib64) {
		t.Error("ext4NeedsResize(bad logBlockSize) = false, want true")
	}
}
