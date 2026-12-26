package checkpoint

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mustBlobPath(t *testing.T, store *Store, digest string) string {
	t.Helper()
	path, err := store.BlobPath(digest)
	if err != nil {
		t.Fatalf("BlobPath(%q): %v", digest, err)
	}
	return path
}

func TestBlobPathShards(t *testing.T) {
	store := newTestStore(t)
	digest := strings.Repeat("a", 64)
	want := filepath.Join(
		store.Dir, "objects", "aa", strings.Repeat("a", 62))
	got, err := store.BlobPath(digest)
	if err != nil {
		t.Fatalf("BlobPath: %v", err)
	}
	if got != want {
		t.Errorf("BlobPath = %q, want %q", got, want)
	}
}

func TestBlobPathRejectsInvalidAndTraversalDigests(t *testing.T) {
	store := newTestStore(t)
	sentinel := filepath.Join(store.Dir, "sentinel.txt")
	if err := os.WriteFile(sentinel, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	badDigests := []string{
		"",
		"aa",
		"..",
		"../sentinel.txt",
		"../../sentinel.txt",
		"aa/../../sentinel.txt",
		strings.Repeat("A", 64),
		strings.Repeat("g", 64),
		strings.Repeat("a", 63),
		strings.Repeat("a", 65),
		strings.Repeat("a", 62) + "/.",
	}
	for _, digest := range badDigests {
		if path, err := store.BlobPath(digest); err == nil {
			t.Errorf("BlobPath(%q) = %q, want error", digest, path)
		}
		if store.hasBlob(digest) {
			t.Errorf("hasBlob(%q) = true, want false", digest)
		}
		if _, err := store.OpenBlobReader(digest); err == nil {
			t.Errorf("OpenBlobReader(%q) = nil, want error", digest)
		}
		if err := store.writeBlobBytes(digest, []byte("x")); err == nil {
			t.Errorf("writeBlobBytes(%q) = nil, want error", digest)
		}
	}
	if got, err := os.ReadFile(sentinel); err != nil || string(got) != "secret" {
		t.Fatalf("sentinel modified: %q, %v", got, err)
	}
}

func TestHashAndStoreRegularFileHashesTheCopiedBytes(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "a.txt", "before", 0o644)
	manifest, _, err := store.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	stale := manifest[0]
	mustTake(t, store, "")
	writeProjectFile(t, store, "a.txt", "after", 0o644)

	project, err := store.openProject()
	if err != nil {
		t.Fatalf("openProject: %v", err)
	}
	defer project.Close()
	digest, _, err := store.hashAndStoreRegularFile(project, stale.Path)
	if err != nil {
		t.Fatalf("hashAndStoreRegularFile: %v", err)
	}
	data, err := store.Blob(digest)
	if err != nil {
		t.Fatalf("Blob: %v", err)
	}
	if string(data) != "after" {
		t.Errorf("Blob(%s) = %q, want %q", digest, data, "after")
	}
}

func TestBlobCompressionAndMagicCollisionSafety(t *testing.T) {
	store := newTestStore(t)
	repetitive := strings.Repeat("func example() { return 42 }\n", 200)
	magicPrefixed := string(compressedBlobMagic) +
		"raw payload starting with magic\x00\xff"
	writeProjectFile(t, store, "large.go", repetitive, 0o644)
	writeProjectFile(t, store, "tricky.bin", magicPrefixed, 0o644)

	taken := mustTake(t, store, "compressed")
	byPath := mustManifest(t, store, taken.ID).Index()

	largeBlobPath := mustBlobPath(t, store, byPath["large.go"].Digest)
	info, err := os.Stat(largeBlobPath)
	if err != nil {
		t.Fatalf("Stat(large.go blob): %v", err)
	}
	if info.Size() >= int64(len(repetitive)) {
		t.Errorf("compressed blob size = %d, want < %d",
			info.Size(), len(repetitive))
	}

	gotLarge, err := store.Blob(byPath["large.go"].Digest)
	if err != nil || string(gotLarge) != repetitive {
		t.Errorf("Blob(large.go) mismatch: err=%v, len=%d",
			err, len(gotLarge))
	}
	if !store.sniffStoredIsText(byPath["large.go"].Digest) {
		t.Error("sniffStoredIsText(large.go) = false, want true")
	}

	gotMagic, err := store.Blob(byPath["tricky.bin"].Digest)
	if err != nil || string(gotMagic) != magicPrefixed {
		t.Errorf("Blob(tricky.bin) = %q, %v, want exact magic payload",
			gotMagic, err)
	}
	if store.sniffStoredIsText(byPath["tricky.bin"].Digest) {
		t.Error("sniffStoredIsText(tricky.bin) = true, want false")
	}

	streamDigest, err := store.writeObject(
		strings.NewReader(magicPrefixed + "stream"))
	if err != nil {
		t.Fatalf("writeObject: %v", err)
	}
	gotStream, err := store.Blob(streamDigest)
	if err != nil || string(gotStream) != magicPrefixed+"stream" {
		t.Errorf("Blob(stream) = %q, %v", gotStream, err)
	}
}

func TestLargeBlobSinglePassCompressesAndDeduplicates(t *testing.T) {
	store := newTestStore(t)
	payload := bytes.Repeat(
		[]byte("repetitive log line for compression\n"),
		(inMemoryBlobThreshold/36)+100)
	if len(payload) <= inMemoryBlobThreshold {
		t.Fatalf("payload len = %d, want > %d",
			len(payload), inMemoryBlobThreshold)
	}
	writeProjectFile(t, store, "big.log", string(payload), 0o644)

	taken := mustTake(t, store, "big")
	entry := mustManifest(t, store, taken.ID).Index()["big.log"]
	sum := sha256.Sum256(payload)
	wantDigest := hex.EncodeToString(sum[:])
	if entry.Digest != wantDigest {
		t.Fatalf("digest = %s, want %s", entry.Digest, wantDigest)
	}

	info, err := os.Stat(mustBlobPath(t, store, entry.Digest))
	if err != nil {
		t.Fatalf("Stat(big.log blob): %v", err)
	}
	if info.Size() >= int64(len(payload))/2 {
		t.Errorf("stored size = %d, want compressed << %d",
			info.Size(), len(payload))
	}

	reader, err := store.OpenBlobReader(entry.Digest)
	if err != nil {
		t.Fatalf("OpenBlobReader: %v", err)
	}
	decoded, readErr := io.ReadAll(reader)
	closeErr := reader.Close()
	if readErr != nil || closeErr != nil {
		t.Fatalf("read/close = %v, %v", readErr, closeErr)
	}
	if !bytes.Equal(decoded, payload) {
		t.Fatalf("decoded len = %d, want %d matching bytes",
			len(decoded), len(payload))
	}
	if !store.sniffStoredIsText(entry.Digest) {
		t.Error("sniffStoredIsText(big.log) = false, want true")
	}

	// Re-storing the same large file discards its temporary file cleanly.
	project, err := store.openProject()
	if err != nil {
		t.Fatalf("openProject: %v", err)
	}
	defer project.Close()
	dupDigest, skipped, err := store.hashAndStoreRegularFile(project, "big.log")
	if err != nil || skipped || dupDigest != wantDigest {
		t.Fatalf("second hashAndStoreRegularFile = %q, %v, %v",
			dupDigest, skipped, err)
	}
	objectEntries, err := os.ReadDir(filepath.Join(store.Dir, objectsDirectory))
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range objectEntries {
		if strings.HasPrefix(item.Name(), "partial-") {
			t.Errorf("leftover temp file in object store: %s", item.Name())
		}
	}
}

func TestLargeBlobIncompressibleAndMagicPrefixed(t *testing.T) {
	store := newTestStore(t)
	size := inMemoryBlobThreshold + 1024
	rng := rand.New(rand.NewPCG(1, 2))
	randomData := make([]byte, size)
	for offset := 0; offset < len(randomData); offset += 8 {
		value := rng.Uint64()
		for i := range 8 {
			if offset+i < len(randomData) {
				randomData[offset+i] = byte(value >> (8 * i))
			}
		}
	}

	rawPath := filepath.Join(store.Project, "random.bin")
	if err := os.WriteFile(rawPath, randomData, 0o644); err != nil {
		t.Fatal(err)
	}
	magicData := append([]byte(nil), randomData...)
	copy(magicData, compressedBlobMagic)
	magicPath := filepath.Join(store.Project, "magic.bin")
	if err := os.WriteFile(magicPath, magicData, 0o644); err != nil {
		t.Fatal(err)
	}

	taken := mustTake(t, store, "random")
	byPath := mustManifest(t, store, taken.ID).Index()

	rawInfo, err := os.Stat(mustBlobPath(t, store, byPath["random.bin"].Digest))
	if err != nil {
		t.Fatal(err)
	}
	if rawInfo.Size() != int64(len(randomData)) {
		t.Errorf("incompressible stored size = %d, want raw %d",
			rawInfo.Size(), len(randomData))
	}
	gotRaw, err := store.Blob(byPath["random.bin"].Digest)
	if err != nil || !bytes.Equal(gotRaw, randomData) {
		t.Fatalf("Blob(random.bin) mismatch: err=%v, len=%d",
			err, len(gotRaw))
	}

	gotMagic, err := store.Blob(byPath["magic.bin"].Digest)
	if err != nil || !bytes.Equal(gotMagic, magicData) {
		t.Fatalf("Blob(magic.bin) mismatch: err=%v, len=%d",
			err, len(gotMagic))
	}
}

func TestOpenBlobReaderEdgeCases(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "empty.txt", "", 0o644)
	writeProjectFile(t, store, "short.txt", "hi", 0o644)
	taken := mustTake(t, store, "small")
	byPath := mustManifest(t, store, taken.ID).Index()

	for name, want := range map[string]string{
		"empty.txt": "",
		"short.txt": "hi",
	} {
		reader, err := store.OpenBlobReader(byPath[name].Digest)
		if err != nil {
			t.Fatalf("OpenBlobReader(%s): %v", name, err)
		}
		got, err := io.ReadAll(reader)
		closeErr := reader.Close()
		if err != nil || closeErr != nil || string(got) != want {
			t.Errorf("%s = %q, %v, %v; want %q",
				name, got, err, closeErr, want)
		}
	}

	if _, err := store.OpenBlobReader(""); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("OpenBlobReader(\"\") = %v, want ErrNotExist", err)
	}
	if err := store.checkEntryBlob("empty.txt", ""); err == nil ||
		!strings.Contains(err.Error(), "missing") {
		t.Errorf("checkEntryBlob(empty) = %v, want missing error", err)
	}

	if _, err := store.OpenBlobReader(strings.Repeat("0", 64)); err == nil {
		t.Error("OpenBlobReader(missing) = nil, want an error")
	}

	corruptDigest := strings.Repeat("f", 64)
	corruptPath := mustBlobPath(t, store, corruptDigest)
	if err := os.MkdirAll(filepath.Dir(corruptPath), 0o755); err != nil {
		t.Fatal(err)
	}
	corrupt := append([]byte(nil), compressedBlobMagic...)
	corrupt = append(corrupt, []byte("not-valid-zlib")...)
	if err := os.WriteFile(corruptPath, corrupt, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OpenBlobReader(corruptDigest); err == nil {
		t.Error("OpenBlobReader(corrupt zlib) = nil, want an error")
	}
}

type failingReader struct {
	remaining []byte
	err       error
}

func (reader *failingReader) Read(buffer []byte) (int, error) {
	if len(reader.remaining) > 0 {
		count := copy(buffer, reader.remaining)
		reader.remaining = reader.remaining[count:]
		return count, nil
	}
	return 0, reader.err
}

func TestStreamRegularFileSeparatesReadAndStoreErrors(t *testing.T) {
	store := newTestStore(t)
	readBoom := errors.New("source read failed")

	for name, prefixBytes := range map[string]int{
		"during sample": 0,
		"during copy":   streamCompressSampleBytes + 1024,
	} {
		source := &failingReader{
			remaining: bytes.Repeat([]byte("a"), prefixBytes),
			err:       readBoom,
		}
		_, skipped, err := store.streamRegularFile(nil, source)
		if !skipped || !errors.Is(err, readBoom) {
			t.Errorf("%s: skipped=%v, err=%v; want skipped=true, %v",
				name, skipped, err, readBoom)
		}
	}

	payload := []byte("store write payload")
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	shardBlocker := filepath.Join(store.Dir, objectsDirectory, digest[:2])
	if err := os.WriteFile(shardBlocker, []byte("block"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, skipped, err := store.streamRegularFile(nil, bytes.NewReader(payload))
	if skipped || err == nil {
		t.Fatalf("store error: skipped=%v, err=%v; want skipped=false, err",
			skipped, err)
	}

	entries, err := os.ReadDir(filepath.Join(store.Dir, objectsDirectory))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "partial-") {
			t.Errorf("leftover temp file in object store: %s", entry.Name())
		}
	}
}
