//go:build linux

package rootfs

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type layerEntry struct {
	name     string
	typeflag byte
	body     string
	linkname string
	mode     int64
	modTime  time.Time
}

func makeLayerTar(t *testing.T, entries []layerEntry, compress bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, entry := range entries {
		typeflag := entry.typeflag
		if typeflag == 0 {
			typeflag = tar.TypeReg
		}
		mode := entry.mode
		if mode == 0 {
			if typeflag == tar.TypeDir {
				mode = 0o755
			} else {
				mode = 0o644
			}
		}
		hdr := &tar.Header{
			Name:     entry.name,
			Typeflag: typeflag,
			Mode:     mode,
			Linkname: entry.linkname,
			ModTime:  entry.modTime,
		}
		if typeflag == tar.TypeReg {
			hdr.Size = int64(len(entry.body))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(entry.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if !compress {
		return buf.Bytes()
	}
	var gz bytes.Buffer
	gw := gzip.NewWriter(&gz)
	if _, err := gw.Write(buf.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return gz.Bytes()
}

func writeOCIBlob(t *testing.T, layoutDir string, data []byte) string {
	t.Helper()
	sum := sha256.Sum256(data)
	digest := "sha256:" + hex.EncodeToString(sum[:])
	blobDir := filepath.Join(layoutDir, "blobs", "sha256")
	if err := os.MkdirAll(blobDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blobDir, hex.EncodeToString(sum[:])),
		data, 0o644); err != nil {
		t.Fatal(err)
	}
	return digest
}

func writeTestOCILayout(t *testing.T, layers [][]byte) string {
	t.Helper()
	layoutDir := t.TempDir()
	type desc struct {
		MediaType string `json:"mediaType"`
		Digest    string `json:"digest"`
		Size      int64  `json:"size"`
	}
	var layerDescs []desc
	for _, layer := range layers {
		digest := writeOCIBlob(t, layoutDir, layer)
		layerDescs = append(layerDescs, desc{
			MediaType: "application/vnd.oci.image.layer.v1.tar+gzip",
			Digest:    digest,
			Size:      int64(len(layer)),
		})
	}
	cfgDigest := writeOCIBlob(t, layoutDir, []byte(`{}`))
	manifestBytes, err := json.Marshal(struct {
		SchemaVersion int    `json:"schemaVersion"`
		Config        desc   `json:"config"`
		Layers        []desc `json:"layers"`
	}{
		SchemaVersion: 2,
		Config: desc{
			MediaType: "application/vnd.oci.image.config.v1+json",
			Digest:    cfgDigest,
			Size:      2,
		},
		Layers: layerDescs,
	})
	if err != nil {
		t.Fatal(err)
	}
	manifestDigest := writeOCIBlob(t, layoutDir, manifestBytes)
	indexBytes, err := json.Marshal(struct {
		SchemaVersion int    `json:"schemaVersion"`
		Manifests     []desc `json:"manifests"`
	}{
		SchemaVersion: 2,
		Manifests: []desc{{
			MediaType: "application/vnd.oci.image.manifest.v1+json",
			Digest:    manifestDigest,
			Size:      int64(len(manifestBytes)),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(layoutDir, "index.json"),
		indexBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	return layoutDir
}

func TestUnpackOCILayoutLayersWhiteoutsAndUsrMerge(t *testing.T) {
	baseLayer := makeLayerTar(t, []layerEntry{
		{name: "usr/bin/", typeflag: tar.TypeDir, mode: 0o755},
		{name: "bin", typeflag: tar.TypeSymlink, linkname: "usr/bin"},
		{name: "usr/bin/sh", body: "shell-v1", mode: 0o755},
		{name: "etc/old.conf", body: "old"},
		{name: "etc/keep.conf", body: "keep"},
		{name: "var/cache/a.txt", body: "a"},
		{name: "var/cache/b.txt", body: "b"},
		{name: "ro/", typeflag: tar.TypeDir, mode: 0o555},
		{name: "ro/item.txt", body: "readonly-child", mode: 0o444},
	}, true)

	toolBody := strings.Repeat("t", 1024)
	upperLayer := makeLayerTar(t, []layerEntry{
		// Emit `bin/` as a directory to make sure the usr-merge symlink stays intact.
		{name: "bin/", typeflag: tar.TypeDir, mode: 0o755},
		{name: "bin/tool", body: toolBody, mode: 0o755},
		{name: "usr/bin/tool-hard", typeflag: tar.TypeLink, linkname: "bin/tool"},
		{name: "etc/.wh.old.conf", body: ""},
		{name: "var/cache/.wh..wh..opq", body: ""},
		{name: "var/cache/fresh.txt", body: "fresh"},
	}, false)

	layoutDir := writeTestOCILayout(t, [][]byte{baseLayer, upperLayer})
	rootfsDir := t.TempDir()
	t.Cleanup(func() {
		_ = filepath.WalkDir(rootfsDir, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				_ = os.Chmod(p, 0o700)
			}
			return nil
		})
	})

	if err := unpackOCILayout(layoutDir, rootfsDir); err != nil {
		t.Fatalf("unpackOCILayout() = %v", err)
	}

	linkTarget, err := os.Readlink(filepath.Join(rootfsDir, "bin"))
	if err != nil || linkTarget != "usr/bin" {
		t.Fatalf("bin symlink = %q, %v, want usr/bin", linkTarget, err)
	}
	gotTool, err := os.ReadFile(filepath.Join(rootfsDir, "usr/bin/tool"))
	if err != nil || string(gotTool) != toolBody {
		t.Fatalf("usr/bin/tool len = %d, %v, want %d", len(gotTool), err,
			len(toolBody))
	}
	toolInfo, _ := os.Stat(filepath.Join(rootfsDir, "usr/bin/tool"))
	hardInfo, err := os.Stat(filepath.Join(rootfsDir, "usr/bin/tool-hard"))
	if err != nil || !os.SameFile(toolInfo, hardInfo) {
		t.Fatalf("usr/bin/tool-hard is not hardlinked: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rootfsDir, "etc/old.conf")); !os.IsNotExist(err) {
		t.Fatalf("etc/old.conf survived whiteout: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rootfsDir, "etc/keep.conf")); err != nil {
		t.Fatalf("etc/keep.conf missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(rootfsDir, "var/cache/a.txt")); !os.IsNotExist(err) {
		t.Fatalf("var/cache/a.txt survived opaque whiteout: %v", err)
	}
	gotFresh, err := os.ReadFile(filepath.Join(rootfsDir, "var/cache/fresh.txt"))
	if err != nil || string(gotFresh) != "fresh" {
		t.Fatalf("var/cache/fresh.txt = %q, %v, want fresh", gotFresh, err)
	}
	roInfo, err := os.Stat(filepath.Join(rootfsDir, "ro"))
	if err != nil || roInfo.Mode().Perm() != 0o555 {
		t.Fatalf("ro dir mode = %o, %v, want 555", roInfo.Mode().Perm(), err)
	}

	// Hardlinks count once in measureDirectoryBytes.
	size, err := measureDirectoryBytes(rootfsDir)
	if err != nil {
		t.Fatalf("measureDirectoryBytes() = %v", err)
	}
	wantBytes := int64(len("shell-v1") + len(toolBody) + len("keep") +
		len("fresh") + len("readonly-child") + len("usr/bin"))
	if size != wantBytes {
		t.Fatalf("measureDirectoryBytes() = %d, want %d", size, wantBytes)
	}
}

func TestCopySparseFilePreservesDataAndCleansOnError(t *testing.T) {
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "src.img")
	dstPath := filepath.Join(dir, "dst.img")

	const totalSize = 4 << 20
	src, err := os.Create(srcPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := src.Truncate(totalSize); err != nil {
		t.Fatal(err)
	}
	if _, err := src.WriteAt([]byte("head-block"), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := src.WriteAt([]byte("tail-block"), totalSize-10); err != nil {
		t.Fatal(err)
	}
	if err := src.Close(); err != nil {
		t.Fatal(err)
	}

	if err := copySparseFile(srcPath, dstPath, totalSize); err != nil {
		t.Fatalf("copySparseFile() = %v", err)
	}
	dst, err := os.Open(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	info, err := dst.Stat()
	if err != nil || info.Size() != totalSize {
		t.Fatalf("dst size = %d, %v, want %d", info.Size(), err, totalSize)
	}
	head := make([]byte, 10)
	if _, err := dst.ReadAt(head, 0); err != nil || string(head) != "head-block" {
		t.Fatalf("head = %q, %v, want head-block", head, err)
	}
	mid := make([]byte, 16)
	if _, err := dst.ReadAt(mid, 2<<20); err != nil ||
		!bytes.Equal(mid, make([]byte, 16)) {
		t.Fatalf("mid = %x, %v, want zeros", mid, err)
	}
	tail := make([]byte, 10)
	if _, err := dst.ReadAt(tail, totalSize-10); err != nil ||
		string(tail) != "tail-block" {
		t.Fatalf("tail = %q, %v, want tail-block", tail, err)
	}

	// Missing source fails without creating destination.
	missingDst := filepath.Join(dir, "absent.img")
	if err := copySparseFile(filepath.Join(dir, "missing"), missingDst,
		totalSize); err == nil {
		t.Fatal("copySparseFile(missing) = nil, want error")
	}
	if _, err := os.Stat(missingDst); !os.IsNotExist(err) {
		t.Fatalf("destination left behind after error: %v", err)
	}
}

func TestExtractTarLinkSelfHardlinkAndReadOnlyTargetResolution(t *testing.T) {
	root := t.TempDir()
	usrBin := filepath.Join(root, "usr", "bin")
	if err := os.MkdirAll(usrBin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("usr/bin", filepath.Join(root, "bin")); err != nil {
		t.Fatal(err)
	}
	toolPath := filepath.Join(usrBin, "tool")
	if err := os.WriteFile(toolPath, []byte("payload"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Linking a path to itself through a usr-merge symlink keeps the file intact.
	if err := extractTarLink(root, toolPath, "bin/tool"); err != nil {
		t.Fatalf("extractTarLink(self via symlink) = %v", err)
	}
	got, err := os.ReadFile(toolPath)
	if err != nil || string(got) != "payload" {
		t.Fatalf("usr/bin/tool after self-hardlink = %q, %v", got, err)
	}

	// Re-applying an existing hardlink is a no-op.
	aliasPath := filepath.Join(usrBin, "alias")
	if err := extractTarLink(root, aliasPath, "usr/bin/tool"); err != nil {
		t.Fatalf("extractTarLink(alias) = %v", err)
	}
	if err := extractTarLink(root, aliasPath, "usr/bin/tool"); err != nil {
		t.Fatalf("extractTarLink(existing alias) = %v", err)
	}
	toolInfo, err := os.Lstat(toolPath)
	if err != nil {
		t.Fatal(err)
	}
	aliasInfo, err := os.Lstat(aliasPath)
	if err != nil || !os.SameFile(toolInfo, aliasInfo) {
		t.Fatalf("alias is not hardlinked to tool: %v", err)
	}

	// A symlink pointing at the target is replaced by a real hardlink.
	symPath := filepath.Join(usrBin, "sym")
	if err := os.Symlink("tool", symPath); err != nil {
		t.Fatal(err)
	}
	if err := extractTarLink(root, symPath, "usr/bin/tool"); err != nil {
		t.Fatalf("extractTarLink(replace symlink) = %v", err)
	}
	symInfo, err := os.Lstat(symPath)
	if err != nil || symInfo.Mode()&fs.ModeSymlink != 0 ||
		!os.SameFile(toolInfo, symInfo) {
		t.Fatalf("sym after extractTarLink = mode %v, err %v, want hardlink",
			symInfo.Mode(), err)
	}

	// Missing or non-directory link parents fail without mutating rootfs.
	if err := extractTarLink(root, filepath.Join(usrBin, "bad1"),
		"nonexistent/dir/file"); err == nil {
		t.Fatal("extractTarLink(missing parent) = nil, want error")
	}
	if _, err := os.Lstat(filepath.Join(root, "nonexistent")); !os.IsNotExist(err) {
		t.Fatalf("extractTarLink created missing parent directory: %v", err)
	}
	if err := extractTarLink(root, filepath.Join(usrBin, "bad2"),
		"usr/bin/tool/sub"); err == nil {
		t.Fatal("extractTarLink(file as parent) = nil, want error")
	}
	got, err = os.ReadFile(toolPath)
	if err != nil || string(got) != "payload" {
		t.Fatalf("usr/bin/tool altered by invalid hardlink target: %q, %v",
			got, err)
	}
}

func TestExtractTarDeviceIgnoresEPERM(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can create character device nodes")
	}
	dst := filepath.Join(t.TempDir(), "null")
	hdr := &tar.Header{
		Name:     "dev/null",
		Typeflag: tar.TypeChar,
		Mode:     0o666,
		Devmajor: 1,
		Devminor: 3,
	}
	if err := extractTarDevice(dst, hdr, 0o666); err != nil {
		t.Fatalf("extractTarDevice(EPERM) = %v, want nil", err)
	}
	if _, err := os.Lstat(dst); !os.IsNotExist(err) {
		t.Fatalf("dst exists after EPERM mknod: %v", err)
	}
}
