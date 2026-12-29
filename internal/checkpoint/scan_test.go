package checkpoint

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestScanIgnoresAndPrunes(t *testing.T) {
	store := newTestStore(t, ".git/", "build/", "*.pyc", "docs/private")
	writeProjectFile(t, store, "keep.txt", "keep\n", 0o644)
	writeProjectFile(t, store, ".git/config", "junk\n", 0o644)
	writeProjectFile(t, store, "build/artifact.bin", "junk\n", 0o644)
	writeProjectFile(t, store, "src/build/dropped.txt", "junk\n", 0o644)
	writeProjectFile(t, store, "pkg/module.pyc", "junk\n", 0o644)
	writeProjectFile(t, store, "docs/private/secret.txt", "junk\n", 0o644)
	writeProjectFile(t, store, "docs/public.md", "public\n", 0o644)
	writeProjectFile(t, store, "nested/docs/private/kept.txt", "kept\n", 0o644)

	manifest, skipped, err := store.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(skipped) != 0 {
		t.Errorf("Scan skipped = %+v, want none", skipped)
	}
	want := []string{
		"docs", "docs/public.md", "keep.txt", "nested", "nested/docs",
		"nested/docs/private", "nested/docs/private/kept.txt", "pkg", "src",
	}
	if got := manifestPaths(manifest); !slices.Equal(got, want) {
		t.Errorf("Scan = %v, want %v", got, want)
	}
}

func TestScanSymlinksAndModes(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "run.sh", "#!/bin/sh\necho hi\n", 0o755)
	writeProjectFile(t, store, "plain.txt", "plain\n", 0o644)
	writeProjectFile(t, store, "outside/deep.txt", "deep\n", 0o644)
	if err := os.Symlink("plain.txt",
		filepath.Join(store.Project, "alias.txt")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	if err := os.Symlink("outside",
		filepath.Join(store.Project, "shortcut")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	manifest, _, err := store.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	byPath := manifest.Index()
	if entry := byPath["shortcut"]; entry.Kind != KindLink {
		t.Errorf("shortcut = %q, want link", entry.Kind)
	}
	if _, descended := byPath["shortcut/deep.txt"]; descended {
		t.Error("Scan = shortcut/deep.txt, want no entries under a symlink")
	}
	if entry := byPath["run.sh"]; entry.Mode != 0o755 {
		t.Errorf("run.sh mode = %v, want 0755", entry.Mode)
	}
	if entry := byPath["alias.txt"]; entry.Kind != KindLink ||
		entry.Mode != 0 || entry.Digest == "" {
		t.Errorf("alias.txt = %+v, want a link with a digest", entry)
	}
	if byPath["outside"].Kind != KindDirectory {
		t.Errorf("outside = %q, want dir", byPath["outside"].Kind)
	}

	mustTake(t, store, "with links")
	target, err := store.Blob(byPath["alias.txt"].Digest)
	if err != nil {
		t.Fatalf("Blob: %v", err)
	}
	if string(target) != "plain.txt" {
		t.Errorf("Blob = %q, want plain.txt", target)
	}
}

func TestScanBinaryAndTextBlobs(t *testing.T) {
	store := newTestStore(t)
	binary := string([]byte{0x89, 'P', 'N', 'G', 0x00, 0x1a, 0x0a})
	writeProjectFile(t, store, "image.png", binary, 0o644)
	writeProjectFile(t, store, "notes.txt", "some text\n", 0o644)

	mustTake(t, store, "mixed")
	manifest := mustManifest(t, store, "0001").Index()
	stored, err := store.Blob(manifest["image.png"].Digest)
	if err != nil {
		t.Fatalf("Blob: %v", err)
	}
	if string(stored) != binary {
		t.Errorf("Blob = %q, want %q", stored, binary)
	}
	if IsText(stored) {
		t.Error("IsText(PNG header) = true, want false")
	}
	text, err := store.Blob(manifest["notes.txt"].Digest)
	if err != nil {
		t.Fatalf("Blob: %v", err)
	}
	if !IsText(text) {
		t.Error("IsText(text) = false, want true")
	}
}

func TestScanReportsSkipped(t *testing.T) {
	store := newTestStore(t, "*.ignored")
	writeProjectFile(t, store, "kept.txt", "kept\n", 0o644)
	pipe := filepath.Join(store.Project, "channel")
	if err := syscall.Mkfifo(pipe, 0o644); err != nil {
		t.Skipf("Mkfifo: %v", err)
	}
	if err := syscall.Mkfifo(
		filepath.Join(store.Project, "quiet.ignored"), 0o644); err != nil {
		t.Skipf("Mkfifo: %v", err)
	}

	manifest, skipped, err := store.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(skipped) != 1 || skipped[0].Path != "channel" {
		t.Fatalf("Scan skipped = %+v, want channel", skipped)
	}
	if !strings.Contains(skipped[0].Reason, "regular") {
		t.Errorf("Reason = %q, want it to name regular files",
			skipped[0].Reason)
	}
	if got := manifestPaths(manifest); !slices.Equal(
		got, []string{"kept.txt"}) {
		t.Errorf("Scan = %v, want kept.txt", got)
	}
}

func TestScanRefusesAnOversizedTree(t *testing.T) {
	store := newTestStore(t)
	huge := filepath.Join(store.Project, "huge.bin")
	handle, err := os.Create(huge)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := handle.Truncate(maximumTotalBytes + 1); err != nil {
		handle.Close()
		t.Skipf("Truncate: %v", err)
	}
	if err := handle.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	_, _, err = store.Scan()
	if err == nil || !strings.Contains(err.Error(), "2GB") {
		t.Errorf("Scan = %v, want a 2GB error", err)
	}
}

func TestScanRefusesTooManyEntries(t *testing.T) {
	state := &scanState{store: newTestStore(t), entries: Manifest{}}
	for count := range maximumEntryCount {
		if err := state.append(Entry{Kind: KindFile}); err != nil {
			t.Fatalf("append(entry %d) = %v, want nil", count, err)
		}
	}
	err := state.append(Entry{Kind: KindFile})
	if err == nil || !strings.Contains(err.Error(), "100000 entries") {
		t.Errorf("append past the limit = %v, want an error", err)
	}
}

func TestScanSkipsLineBreakNames(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "a\ndir\t0\t\t..", "x\n", 0o644)
	writeProjectFile(t, store, "b\r.txt", "x\n", 0o644)
	manifest, skipped, err := store.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(manifest) != 0 {
		t.Errorf("Scan = %+v, want no entries", manifest)
	}
	if len(skipped) != 2 {
		t.Errorf("Scan skipped = %+v, want both names", skipped)
	}
}

func TestTakeReportsSkippedFiles(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "line\nbreak", "x", 0o644)
	taken := mustTake(t, store, "")
	if len(taken.Skipped) != 1 || taken.Skipped[0].Path != "line\nbreak" {
		t.Errorf("Take().Skipped = %v, want [line\\nbreak]", taken.Skipped)
	}
}

func TestTakeDoesNotOpenFIFO(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "pipe", "x", 0o644)
	manifest, _, err := store.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	pipe := filepath.Join(store.Project, "pipe")
	if err := os.Remove(pipe); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := unix.Mkfifo(pipe, 0o644); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}

	taken := mustTake(t, store, "")
	if len(taken.Skipped) != 1 || taken.Skipped[0].Path != "pipe" {
		t.Errorf("Take().Skipped = %v, want [pipe]", taken.Skipped)
	}
	project, err := store.openProject()
	if err != nil {
		t.Fatalf("openProject: %v", err)
	}
	defer project.Close()
	if _, err := hashFile(project, "pipe"); err == nil {
		t.Errorf("hashFile(pipe) = nil error, want an error")
	}
	if _, _, err := store.hashAndStoreRegularFile(
		project, manifest[0].Path); err == nil {
		t.Errorf("hashAndStoreRegularFile(pipe) = nil error, want an error")
	}
}

func TestParallelScanStoresBlobsDeterministically(t *testing.T) {
	store := newTestStore(t)
	expected := map[string]string{}
	const totalFiles = 240
	for index := range totalFiles {
		name := fmt.Sprintf("dir-%02d/file-%03d.txt", index%16, index)
		var content string
		switch index % 4 {
		case 0:
			content = "shared duplicate content across workers\n"
		case 1:
			content = strings.Repeat(fmt.Sprintf("line %d\n", index), 40)
		case 2:
			content = fmt.Sprintf("tiny-%d", index)
		default:
			content = string(compressedBlobMagic) + fmt.Sprintf("raw-%d", index)
		}
		writeProjectFile(t, store, name, content, 0o644)
		expected[name] = content
	}
	if err := os.Symlink("dir-00/file-000.txt",
		filepath.Join(store.Project, "link.txt")); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	for _, pipeName := range []string{"z-pipe", "a-pipe"} {
		if err := unix.Mkfifo(
			filepath.Join(store.Project, pipeName), 0o644); err != nil {
			t.Fatalf("Mkfifo(%s): %v", pipeName, err)
		}
	}

	taken := mustTake(t, store, "parallel")
	if len(taken.Skipped) != 2 ||
		taken.Skipped[0].Path != "a-pipe" ||
		taken.Skipped[1].Path != "z-pipe" {
		t.Fatalf("Skipped = %+v, want [a-pipe z-pipe]", taken.Skipped)
	}

	manifest := mustManifest(t, store, taken.ID)
	paths := manifestPaths(manifest)
	if !slices.IsSorted(paths) {
		t.Fatal("manifest paths are not sorted")
	}
	byPath := manifest.Index()
	for name, want := range expected {
		entry, ok := byPath[name]
		if !ok {
			t.Fatalf("missing manifest entry for %s", name)
		}
		got, err := store.Blob(entry.Digest)
		if err != nil {
			t.Fatalf("Blob(%s): %v", name, err)
		}
		if string(got) != want {
			t.Fatalf("Blob(%s) = %q, want %q", name, got, want)
		}
	}
	linkData, err := store.Blob(byPath["link.txt"].Digest)
	if err != nil || string(linkData) != "dir-00/file-000.txt" {
		t.Fatalf("link blob = %q, %v", linkData, err)
	}

	scanManifest, scanSkipped, err := store.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if !Compare(manifest, scanManifest).Empty() {
		t.Fatalf("Scan differed from Take manifest: %+v",
			Compare(manifest, scanManifest))
	}
	if len(scanSkipped) != 2 ||
		scanSkipped[0].Path != "a-pipe" ||
		scanSkipped[1].Path != "z-pipe" {
		t.Fatalf("Scan skipped = %+v, want [a-pipe z-pipe]", scanSkipped)
	}
}

func TestParallelScanStopsOnStoreWriteError(t *testing.T) {
	store := newTestStore(t)
	blockedPayload := "blocked-shard-content\n"
	sum := sha256.Sum256([]byte(blockedPayload))
	digest := hex.EncodeToString(sum[:])
	shardBlocker := filepath.Join(store.Dir, objectsDirectory, digest[:2])
	if err := os.WriteFile(shardBlocker, []byte("block"), 0o644); err != nil {
		t.Fatal(err)
	}
	for index := range 120 {
		name := fmt.Sprintf("f-%03d.txt", index)
		content := fmt.Sprintf("payload-%03d\n", index)
		if index == 10 {
			content = blockedPayload
		}
		writeProjectFile(t, store, name, content, 0o644)
	}

	if _, _, err := store.TakeWithOptions("fail", TakeOptions{}); err == nil {
		t.Fatal("TakeWithOptions = nil error, want a store write error")
	}
}

func TestParallelScanSkipsUnreadableRegularFiles(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read mode 000 files")
	}
	store := newTestStore(t)
	writeProjectFile(t, store, "ok.txt", "readable\n", 0o644)
	writeProjectFile(t, store, "m\nbreak.txt", "bad name\n", 0o644)
	if err := unix.Mkfifo(
		filepath.Join(store.Project, "a-pipe"), 0o644); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	unreadablePaths := []string{"z-unreadable.txt", "b-unreadable.txt"}
	for _, name := range unreadablePaths {
		writeProjectFile(t, store, name, "secret\n", 0o644)
		absolute := filepath.Join(store.Project, name)
		if err := os.Chmod(absolute, 0o000); err != nil {
			t.Fatalf("Chmod(%s): %v", name, err)
		}
		t.Cleanup(func() { _ = os.Chmod(absolute, 0o644) })
	}

	wantSkipped := []string{
		"a-pipe", "b-unreadable.txt", "m\nbreak.txt", "z-unreadable.txt",
	}
	taken := mustTake(t, store, "with unreadable")
	gotTake := make([]string, 0, len(taken.Skipped))
	for _, item := range taken.Skipped {
		gotTake = append(gotTake, item.Path)
	}
	if !slices.Equal(gotTake, wantSkipped) {
		t.Fatalf("Take skipped = %v, want %v", gotTake, wantSkipped)
	}

	_, scanSkipped, err := store.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	gotScan := make([]string, 0, len(scanSkipped))
	for _, item := range scanSkipped {
		gotScan = append(gotScan, item.Path)
	}
	if !slices.Equal(gotScan, wantSkipped) {
		t.Fatalf("Scan skipped = %v, want %v", gotScan, wantSkipped)
	}
}

func TestParallelScanEnforcesEntryLimit(t *testing.T) {
	previousLimit := scanEntryLimit
	scanEntryLimit = 25
	t.Cleanup(func() { scanEntryLimit = previousLimit })

	store := newTestStore(t)
	for index := range 80 {
		writeProjectFile(t, store,
			fmt.Sprintf("file-%03d.txt", index),
			fmt.Sprintf("content-%03d\n", index), 0o644)
	}
	_, _, err := store.TakeWithOptions("too many", TakeOptions{})
	if err == nil || !strings.Contains(err.Error(), "over 25 entries") {
		t.Fatalf("TakeWithOptions = %v, want over 25 entries error", err)
	}
}

func TestParallelScanAbortsActiveWorkersOnWalkError(t *testing.T) {
	store := newTestStore(t)
	for index := range 80 {
		writeProjectFile(t, store,
			fmt.Sprintf("aaa/file-%03d.txt", index),
			strings.Repeat(fmt.Sprintf("data-%03d\n", index), 100), 0o644)
	}
	hugeDir := filepath.Join(store.Project, "zzz")
	if err := os.MkdirAll(hugeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	handle, err := os.Create(filepath.Join(hugeDir, "huge.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if err := handle.Truncate(maximumTotalBytes + 1); err != nil {
		handle.Close()
		t.Skipf("Truncate: %v", err)
	}
	if err := handle.Close(); err != nil {
		t.Fatal(err)
	}

	_, _, err = store.TakeWithOptions("oversized", TakeOptions{})
	if err == nil || !strings.Contains(err.Error(), "2GB") {
		t.Fatalf("TakeWithOptions = %v, want 2GB error", err)
	}
}

func TestParallelScanStreamsLargeDuplicateFiles(t *testing.T) {
	store := newTestStore(t)
	size := inMemoryBlobThreshold + 4096

	compressible := bytes.Repeat(
		[]byte("repetitive streaming line for parallel workers\n"),
		(size/45)+1)[:size]

	rng := rand.New(rand.NewPCG(19, 23))
	incompressible := make([]byte, size)
	for offset := 0; offset < len(incompressible); offset += 8 {
		value := rng.Uint64()
		for i := range 8 {
			if offset+i < len(incompressible) {
				incompressible[offset+i] = byte(value >> (8 * i))
			}
		}
	}

	files := map[string][]byte{
		"comp-a.log":   compressible,
		"comp-b.log":   compressible,
		"random-a.bin": incompressible,
		"random-b.bin": incompressible,
	}
	for name, data := range files {
		if err := os.WriteFile(
			filepath.Join(store.Project, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	taken := mustTake(t, store, "large parallel")
	byPath := mustManifest(t, store, taken.ID).Index()
	for name, want := range files {
		entry, ok := byPath[name]
		if !ok {
			t.Fatalf("missing entry %s", name)
		}
		got, err := store.Blob(entry.Digest)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("Blob(%s) mismatch: err=%v, len=%d", name, err, len(got))
		}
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

func TestParallelScanMergesStatCacheHitsAndMisses(t *testing.T) {
	store := newTestStore(t)
	expected := map[string]string{}
	for index := range 40 {
		name := fmt.Sprintf("f-%02d.txt", index)
		content := fmt.Sprintf("v1-%02d\n", index)
		writeProjectFile(t, store, name, content, 0o644)
		expected[name] = content
	}
	mustTake(t, store, "seed")

	// Advance statcache writtenNano so all seeded entries qualify as hits.
	cachePath := filepath.Join(store.Dir, statCacheFile)
	rawCache, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	header, rest, ok := strings.Cut(string(rawCache), "\n")
	if !ok || !strings.HasPrefix(header, statCacheHeader+"\t") {
		t.Fatalf("unexpected statcache header: %q", header)
	}
	futureNano := strconv.FormatInt(
		time.Now().Add(10*time.Second).UnixNano(), 10)
	updatedCache := statCacheHeader + "\t" + futureNano + "\n" + rest
	if err := os.WriteFile(cachePath, []byte(updatedCache), 0o644); err != nil {
		t.Fatal(err)
	}

	for index := range 10 {
		name := fmt.Sprintf("f-%02d.txt", index)
		content := fmt.Sprintf("v2-%02d-edited\n", index)
		writeProjectFile(t, store, name, content, 0o644)
		expected[name] = content
	}
	for index := 40; index < 50; index++ {
		name := fmt.Sprintf("f-%02d.txt", index)
		content := fmt.Sprintf("new-%02d\n", index)
		writeProjectFile(t, store, name, content, 0o644)
		expected[name] = content
	}

	second := mustTake(t, store, "mixed")
	manifest := mustManifest(t, store, second.ID)
	if !slices.IsSorted(manifestPaths(manifest)) {
		t.Fatal("mixed manifest is not sorted")
	}
	byPath := manifest.Index()
	if len(byPath) != len(expected) {
		t.Fatalf("manifest has %d entries, want %d", len(byPath), len(expected))
	}
	for name, want := range expected {
		got, err := store.Blob(byPath[name].Digest)
		if err != nil || string(got) != want {
			t.Fatalf("Blob(%s) = %q, %v; want %q", name, got, err, want)
		}
	}
}

func TestOpenRegularFileRejectsSymlink(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "secret.txt", "do not follow\n", 0o644)
	if err := os.Symlink("secret.txt",
		filepath.Join(store.Project, "swap.txt")); err != nil {
		t.Fatal(err)
	}
	project, err := store.openProject()
	if err != nil {
		t.Fatal(err)
	}
	defer project.Close()
	if handle, _, err := openRegularFileInfo(project, "swap.txt"); err == nil {
		handle.Close()
		t.Fatal("openRegularFileInfo(symlink) = nil error, want an error")
	}
}

func TestTakeIfChangedRewritesAndSyncsMissingSymlinkBlob(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "a.txt", "hello\n", 0o644)
	if err := os.Symlink("a.txt",
		filepath.Join(store.Project, "alias.txt")); err != nil {
		t.Fatal(err)
	}
	first := mustTake(t, store, "first")
	linkDigest := mustManifest(t, store, first.ID).Index()["alias.txt"].Digest
	if err := os.Remove(mustBlobPath(t, store, linkDigest)); err != nil {
		t.Fatal(err)
	}

	recorded, created, err := store.TakeWithOptions("dup", TakeOptions{
		IfChanged: true,
	})
	if err != nil || created || recorded.ID != first.ID {
		t.Fatalf("TakeWithOptions = %+v, created=%v, err=%v",
			recorded, created, err)
	}
	got, err := store.Blob(linkDigest)
	if err != nil || string(got) != "a.txt" {
		t.Fatalf("rewritten symlink Blob = %q, %v; want a.txt", got, err)
	}
}

func TestScanProgressDeterministicTicksAndStop(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "a.txt", "hello world\n", 0o644)
	writeProjectFile(t, store, "sub/b.txt", strings.Repeat("x", 1024), 0o644)
	if err := os.Symlink("a.txt",
		filepath.Join(store.Project, "link.txt")); err != nil {
		t.Fatal(err)
	}

	ticks := make(chan time.Time)
	received := make(chan Progress, 4)
	var (
		tickerStopped atomic.Bool
		afterStop     atomic.Bool
		lateCallback  atomic.Bool
		callbacks     int
	)
	progress := startScanProgressWithChannel(
		func(current Progress) {
			if afterStop.Load() {
				lateCallback.Store(true)
				return
			}
			// A plain counter makes sure that callbacks run serially under `-race`.
			callbacks++
			received <- current
		},
		ticks,
		func() { tickerStopped.Store(true) },
	)

	ticks <- time.Now()
	initial := <-received
	if initial.ScannedFiles != 0 || initial.TotalBytes != 0 {
		t.Fatalf("initial progress = %+v, want zeros", initial)
	}

	if _, _, err := store.scanWithProgress(true, progress); err != nil {
		t.Fatalf("scanWithProgress: %v", err)
	}
	ticks <- time.Now()
	final := <-received
	if final.ScannedFiles != 3 {
		t.Errorf("ScannedFiles = %d, want 3 (2 regular files and 1 symlink)",
			final.ScannedFiles)
	}
	wantBytes := int64(len("hello world\n") + 1024)
	if final.TotalBytes != wantBytes {
		t.Errorf("TotalBytes = %d, want %d", final.TotalBytes, wantBytes)
	}

	progress.stop()
	afterStop.Store(true)
	if !tickerStopped.Load() {
		t.Error("stop() did not call stopTicker")
	}
	if callbacks != 2 {
		t.Errorf("callbacks = %d, want 2", callbacks)
	}
	close(ticks)
	if lateCallback.Load() {
		t.Fatal("OnProgress fired after stop()")
	}
}

func TestTakeWithOptionsOnProgressStopsOnSuccessAndError(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "ok.txt", "content\n", 0o644)

	var returned atomic.Bool
	var late atomic.Bool
	taken, created, err := store.TakeWithOptions("ok", TakeOptions{
		OnProgress: func(_ Progress) {
			if returned.Load() {
				late.Store(true)
			}
		},
	})
	returned.Store(true)
	if err != nil || !created || taken.ID != "0001" {
		t.Fatalf("TakeWithOptions(ok) = %+v, created=%v, err=%v",
			taken, created, err)
	}
	if late.Load() {
		t.Fatal("OnProgress fired after successful TakeWithOptions returned")
	}

	blockedPayload := "blocked-progress-payload\n"
	sum := sha256.Sum256([]byte(blockedPayload))
	digest := hex.EncodeToString(sum[:])
	shardBlocker := filepath.Join(store.Dir, objectsDirectory, digest[:2])
	if err := os.WriteFile(shardBlocker, []byte("block"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeProjectFile(t, store, "fail.txt", blockedPayload, 0o644)

	var errReturned atomic.Bool
	var errLate atomic.Bool
	if _, _, err := store.TakeWithOptions("fail", TakeOptions{
		OnProgress: func(_ Progress) {
			if errReturned.Load() {
				errLate.Store(true)
			}
		},
	}); err == nil {
		t.Fatal("TakeWithOptions(blocked shard) = nil, want an error")
	}
	errReturned.Store(true)
	if errLate.Load() {
		t.Fatal("OnProgress fired after failed TakeWithOptions returned")
	}
}
