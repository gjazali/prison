package ocilayout

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestReadImageConfigAndTag(t *testing.T) {
	dir := t.TempDir()
	layout := filepath.Join(dir, LayoutDirectory)
	blobs := filepath.Join(layout, "blobs", "sha256")
	if err := os.MkdirAll(blobs, 0o755); err != nil {
		t.Fatal(err)
	}
	manifestHash := "1111111111111111111111111111111111111111111111111111111111111111"
	configHash := "2222222222222222222222222222222222222222222222222222222222222222"

	if err := os.WriteFile(filepath.Join(layout, "index.json"),
		[]byte(`{"manifests":[{"digest":"sha256:`+manifestHash+`"}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blobs, manifestHash),
		[]byte(`{"config":{"digest":"sha256:`+configHash+`"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(blobs, configHash),
		[]byte(`{"config":{"Env":["PATH=/usr/bin","LANG=C.UTF-8"]}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg, err := ReadImageConfig(layout)
	if err != nil {
		t.Fatalf("ReadImageConfig: %v", err)
	}
	if len(cfg.Environment) != 2 || cfg.Environment[0] != "PATH=/usr/bin" {
		t.Errorf("Environment = %v, want [PATH=/usr/bin LANG=C.UTF-8]", cfg.Environment)
	}

	if got := StoredImageTag(dir, "prison_box_abc123"); got != "prison/box:abc123" {
		t.Errorf("StoredImageTag fallback = %q, want prison/box:abc123", got)
	}
	if err := os.WriteFile(filepath.Join(dir, TagFileName), []byte("prison/box:exact\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := StoredImageTag(dir, "prison_box_abc123"); got != "prison/box:exact" {
		t.Errorf("StoredImageTag file = %q, want prison/box:exact", got)
	}
	if got := StoredImageTag(t.TempDir(), "prison_inmate_xyz789"); got != "prison/inmate:xyz789" {
		t.Errorf("StoredImageTag inmate fallback = %q, want prison/inmate:xyz789", got)
	}
}

func makeSyntheticLayout(t *testing.T, dir, tag string, layerContents [][]byte, env []string, nestedIndex bool) {
	t.Helper()
	var layers []Descriptor
	var diffIDs []string
	for _, content := range layerContents {
		digest, err := writeDigestBlob(dir, content)
		if err != nil {
			t.Fatal(err)
		}
		layers = append(layers, Descriptor{
			MediaType: "application/vnd.oci.image.layer.v1.tar",
			Digest:    digest,
			Size:      int64(len(content)),
		})
		diffIDs = append(diffIDs, digest)
	}
	cfg := map[string]any{
		"architecture": "arm64",
		"os":           "linux",
		"config": map[string]any{
			"Env":        env,
			"WorkingDir": "/workspace",
		},
		"rootfs": map[string]any{
			"type":     "layers",
			"diff_ids": diffIDs,
		},
	}
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfgDigest, err := writeDigestBlob(dir, cfgBytes)
	if err != nil {
		t.Fatal(err)
	}
	manifest := Manifest{
		SchemaVersion: 2,
		MediaType:     mediaTypeOCIImageManifest,
		Config: Descriptor{
			MediaType: mediaTypeOCIImageConfig,
			Digest:    cfgDigest,
			Size:      int64(len(cfgBytes)),
		},
		Layers: layers,
	}
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	manifestDigest, err := writeDigestBlob(dir, manifestBytes)
	if err != nil {
		t.Fatal(err)
	}
	topDesc := Descriptor{
		MediaType: mediaTypeOCIImageManifest,
		Digest:    manifestDigest,
		Size:      int64(len(manifestBytes)),
		Annotations: map[string]string{
			"io.containerd.image.name": tag,
		},
	}
	if nestedIndex {
		nested := Index{
			SchemaVersion: 2,
			MediaType:     mediaTypeOCIImageIndex,
			Manifests: []Descriptor{
				{
					MediaType:   mediaTypeOCIImageManifest,
					Digest:      "sha256:0000",
					Annotations: map[string]string{"vnd.docker.reference.type": "attestation-manifest"},
				},
				topDesc,
			},
		}
		nestedBytes, err := json.Marshal(nested)
		if err != nil {
			t.Fatal(err)
		}
		nestedDigest, err := writeDigestBlob(dir, nestedBytes)
		if err != nil {
			t.Fatal(err)
		}
		topDesc = Descriptor{
			MediaType: mediaTypeOCIImageIndex,
			Digest:    nestedDigest,
			Size:      int64(len(nestedBytes)),
		}
	}
	indexBytes, err := json.Marshal(Index{
		SchemaVersion: 2,
		MediaType:     mediaTypeOCIImageIndex,
		Manifests:     []Descriptor{topDesc},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.json"), indexBytes, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestComposeStacksDeltaLayersAndMergesEnv(t *testing.T) {
	root := t.TempDir()
	baseDir := filepath.Join(root, "base")
	inmateADir := filepath.Join(root, "inmate-a")
	inmateBDir := filepath.Join(root, "inmate-b")
	destDir := filepath.Join(root, "box")

	baseL1 := []byte("base-layer-1")
	baseL2 := []byte("base-layer-2")
	inmateAL := []byte("inmate-a-layer")
	inmateBL1 := []byte("inmate-b-layer-1")
	inmateBL2 := []byte("inmate-b-layer-2")

	baseEnv := []string{"PATH=/usr/local/bin:/usr/bin:/bin", "LANG=C.UTF-8"}
	makeSyntheticLayout(t, baseDir, "prison/base:111", [][]byte{baseL1, baseL2}, baseEnv, true)
	makeSyntheticLayout(t, inmateADir, "prison/inmate:aaa", [][]byte{baseL1, baseL2, inmateAL},
		[]string{"PATH=/opt/a/bin:/usr/local/bin:/usr/bin:/bin", "LANG=C.UTF-8", "FOO=a"}, false)
	makeSyntheticLayout(t, inmateBDir, "prison/inmate:bbb", [][]byte{baseL1, baseL2, inmateBL1, inmateBL2},
		[]string{"PATH=/usr/local/bin:/usr/bin:/bin:/opt/b/bin", "LANG=C.UTF-8", "BAR=b"}, false)

	if err := Compose(destDir, "prison/box:final", baseDir, []string{inmateADir, inmateBDir}); err != nil {
		t.Fatalf("Compose: %v", err)
	}

	manifest, err := ReadManifest(destDir)
	if err != nil {
		t.Fatalf("ReadManifest(composed): %v", err)
	}
	if len(manifest.Layers) != 5 {
		t.Fatalf("len(Layers) = %d, want 5 (2 base + 1 A + 2 B)", len(manifest.Layers))
	}
	for _, layer := range manifest.Layers {
		p, err := BlobPath(destDir, layer.Digest)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(p); err != nil {
			t.Errorf("missing composed blob %s: %v", layer.Digest, err)
		}
	}

	cfg, err := ReadImageConfig(destDir)
	if err != nil {
		t.Fatalf("ReadImageConfig(composed): %v", err)
	}
	wantEnv := map[string]string{
		"PATH": "/opt/a/bin:/usr/local/bin:/usr/bin:/bin:/opt/b/bin",
		"LANG": "C.UTF-8",
		"FOO":  "a",
		"BAR":  "b",
	}
	gotEnv := envToMap(cfg.Environment)
	for k, want := range wantEnv {
		if gotEnv[k] != want {
			t.Errorf("Env[%s] = %q, want %q (all=%v)", k, gotEnv[k], want, cfg.Environment)
		}
	}

	// Verify mismatched base layout is rejected.
	badInmate := filepath.Join(root, "bad-inmate")
	makeSyntheticLayout(t, badInmate, "prison/inmate:bad", [][]byte{[]byte("other-base"), inmateAL}, baseEnv, false)
	if err := Compose(filepath.Join(root, "box-bad"), "prison/box:bad", baseDir, []string{badInmate}); err == nil {
		t.Fatal("Compose with mismatched base layers succeeded, want error")
	}
}

func TestBlobPathRejectsTraversalDigests(t *testing.T) {
	layout := t.TempDir()
	for _, digest := range []string{
		"",
		"sha256:",
		":abcd",
		"..:..",
		".:abcd",
		"sha256:..",
		"sha256:../secret",
		"sha256:sub/blob",
		`sha256:sub\blob`,
	} {
		if _, err := BlobPath(layout, digest); err == nil {
			t.Errorf("BlobPath(%q) = nil error, want rejection", digest)
		}
		var target map[string]any
		if err := readBlob(layout, digest, &target); err == nil {
			t.Errorf("readBlob(%q) = nil error, want rejection", digest)
		}
	}
}

func TestCommitLayoutReplacesLayoutWritesTagAndRemovesDisk(t *testing.T) {
	store := Store{Root: t.TempDir()}
	tag := "prison/test:v1"
	imageDir := store.ImageDir(tag)
	existing := store.LayoutPath(tag)
	if err := os.MkdirAll(existing, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(existing, "index.json"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	diskPath := store.DiskPath(tag, "rootfs.ext4")
	if err := os.WriteFile(diskPath, []byte("stale-disk"), 0o600); err != nil {
		t.Fatal(err)
	}
	partial := store.LayoutPath(tag) + ".partial"
	if err := os.MkdirAll(partial, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(partial, "index.json"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := store.CommitLayout(tag, partial, "rootfs.ext4"); err != nil {
		t.Fatalf("CommitLayout: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(existing, "index.json"))
	if err != nil || string(got) != "new" {
		t.Fatalf("layout index.json = %q, %v, want new", got, err)
	}
	tagData, err := os.ReadFile(filepath.Join(imageDir, TagFileName))
	if err != nil || string(tagData) != tag+"\n" {
		t.Fatalf("tag file = %q, %v, want %q", tagData, err, tag+"\n")
	}
	if _, err := os.Stat(existing + ".previous"); !os.IsNotExist(err) {
		t.Errorf("backup directory still exists: %v", err)
	}
	if _, err := os.Stat(diskPath); !os.IsNotExist(err) {
		t.Errorf("stale disk still exists: %v", err)
	}
}

func TestCommitLayoutRestoresBackupOnFailure(t *testing.T) {
	store := Store{Root: t.TempDir()}
	tag := "prison/test:v1"
	imageDir := store.ImageDir(tag)
	if err := os.MkdirAll(imageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	existing := store.LayoutPath(tag)
	if err := os.MkdirAll(existing, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(existing, "index.json")
	if err := os.WriteFile(marker, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}

	missingPartial := filepath.Join(imageDir, "oci.partial-missing")
	if err := store.CommitLayout(tag, missingPartial, ""); err == nil {
		t.Fatal("CommitLayout(missing partial) = nil, want an error")
	}
	got, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("existing layout was lost after missing partial: %v", err)
	}
	if string(got) != "original" {
		t.Errorf("existing layout content = %q, want original", got)
	}

	if os.Geteuid() == 0 {
		return
	}
	lockedParent := filepath.Join(t.TempDir(), "locked")
	partial := filepath.Join(lockedParent, "partial")
	if err := os.MkdirAll(partial, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(lockedParent, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(lockedParent, 0o700) })

	if err := store.CommitLayout(tag, partial, ""); err == nil {
		t.Fatal("CommitLayout(unmovable partial) = nil, want an error")
	}
	got, err = os.ReadFile(marker)
	if err != nil {
		t.Fatalf("existing layout was lost after failed rename: %v", err)
	}
	if string(got) != "original" {
		t.Errorf("existing layout content = %q, want original", got)
	}
}

func TestCommitLayoutReturnsTagWriteError(t *testing.T) {
	store := Store{Root: t.TempDir()}
	tag := "prison/test:v2"
	imageDir := store.ImageDir(tag)
	existing := store.LayoutPath(tag)
	if err := os.MkdirAll(existing, 0o700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(existing, "index.json")
	if err := os.WriteFile(marker, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	diskPath := store.DiskPath(tag, "rootfs.ext4")
	if err := os.WriteFile(diskPath, []byte("existing-disk"), 0o600); err != nil {
		t.Fatal(err)
	}
	partial := store.LayoutPath(tag) + ".partial"
	if err := os.MkdirAll(partial, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(partial, "index.json"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(imageDir, TagFileName), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store.CommitLayout(tag, partial, "rootfs.ext4"); err == nil {
		t.Fatal("CommitLayout with directory at TagFileName = nil, want an error")
	}
	got, err := os.ReadFile(marker)
	if err != nil || string(got) != "original" {
		t.Fatalf("existing layout = %q, %v, want original", got, err)
	}
	if _, err := os.Stat(diskPath); err != nil {
		t.Errorf("existing disk was removed on tag write failure: %v", err)
	}
}

func TestStoreComposeConcurrentSameTag(t *testing.T) {
	root := t.TempDir()
	store := Store{Root: root}
	baseTag := "prison/base:conc"
	inmateTag := "prison/inmate:conc"
	targetTag := "prison/box:conc"

	baseL1 := []byte("base-layer-1")
	inmateL1 := []byte("inmate-layer-1")
	baseEnv := []string{"PATH=/usr/bin"}
	if err := os.MkdirAll(store.LayoutPath(baseTag), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(store.LayoutPath(inmateTag), 0o700); err != nil {
		t.Fatal(err)
	}
	makeSyntheticLayout(t, store.LayoutPath(baseTag), baseTag, [][]byte{baseL1}, baseEnv, false)
	makeSyntheticLayout(t, store.LayoutPath(inmateTag), inmateTag, [][]byte{baseL1, inmateL1}, baseEnv, false)

	const workers = 6
	errs := make(chan error, workers)
	for range workers {
		go func() {
			errs <- store.Compose(targetTag, baseTag, []string{inmateTag}, "rootfs.ext4")
		}()
	}
	for range workers {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent Compose failed: %v", err)
		}
	}
	manifest, err := ReadManifest(store.LayoutPath(targetTag))
	if err != nil {
		t.Fatalf("ReadManifest after concurrent Compose: %v", err)
	}
	if len(manifest.Layers) != 2 {
		t.Fatalf("len(Layers) = %d, want 2", len(manifest.Layers))
	}
}

func TestStoreRejectsInvalidTags(t *testing.T) {
	parent := t.TempDir()
	sentinel := filepath.Join(parent, "keep.txt")
	if err := os.WriteFile(sentinel, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideIndex := filepath.Join(parent, LayoutDirectory, "index.json")
	if err := os.MkdirAll(filepath.Dir(outsideIndex), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outsideIndex, []byte(`{"manifests":[{"digest":"sha256:aaaa"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	store := Store{Root: filepath.Join(parent, "images")}
	if err := os.MkdirAll(store.Root, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", ".", "..", locksDirectory, `a\b`} {
		if _, err := store.Exists(bad); err == nil {
			t.Errorf("Exists(%q) = nil error, want rejection", bad)
		}
		if err := store.Delete(bad); err == nil {
			t.Errorf("Delete(%q) = nil error, want rejection", bad)
		}
		if _, err := store.LockImage(bad); err == nil {
			t.Errorf("LockImage(%q) = nil error, want rejection", bad)
		}
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("sentinel in parent directory was removed: %v", err)
	}
	contexts, err := store.NamedImageContexts([]string{"..", ".", ""}, nil)
	if err != nil {
		t.Fatalf("NamedImageContexts = %v, want nil", err)
	}
	if len(contexts) != 0 {
		t.Fatalf("NamedImageContexts = %v, want empty", contexts)
	}
}

func TestLayoutDigestSkipsAttestationManifest(t *testing.T) {
	layout := t.TempDir()
	index := `{
  "schemaVersion": 2,
  "manifests": [
    {
      "mediaType": "application/vnd.oci.image.manifest.v1+json",
      "digest": "sha256:attestation",
      "annotations": {"vnd.docker.reference.type": "attestation-manifest"}
    },
    {
      "mediaType": "application/vnd.oci.image.manifest.v1+json",
      "digest": "sha256:realimage"
    }
  ]
}`
	if err := os.WriteFile(filepath.Join(layout, "index.json"), []byte(index), 0o644); err != nil {
		t.Fatal(err)
	}
	digest, err := LayoutDigest(layout)
	if err != nil {
		t.Fatalf("LayoutDigest: %v", err)
	}
	if digest != "sha256:realimage" {
		t.Fatalf("LayoutDigest = %q, want sha256:realimage", digest)
	}
}

func TestStoreComposeLocksAllTagsInSortedOrder(t *testing.T) {
	store := Store{Root: t.TempDir()}
	baseTag := "prison/base:lock"
	inmateA := "prison/inmate:alpha"
	inmateB := "prison/inmate:beta"
	box1 := "prison/box:one"
	box2 := "prison/box:two"

	baseLayer := []byte("base-layer")
	inmateALayer := []byte("inmate-a-layer")
	inmateBLayer := []byte("inmate-b-layer")
	baseEnv := []string{"PATH=/usr/bin"}

	for _, tag := range []string{baseTag, inmateA, inmateB} {
		if err := os.MkdirAll(store.LayoutPath(tag), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	makeSyntheticLayout(t, store.LayoutPath(baseTag), baseTag, [][]byte{baseLayer}, baseEnv, false)
	makeSyntheticLayout(t, store.LayoutPath(inmateA), inmateA, [][]byte{baseLayer, inmateALayer}, baseEnv, false)
	makeSyntheticLayout(t, store.LayoutPath(inmateB), inmateB, [][]byte{baseLayer, inmateBLayer}, baseEnv, false)

	// Holding the base image lock blocks Compose until released.
	unlockBase, err := store.LockImage(baseTag)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- store.Compose(box1, baseTag, []string{inmateB, inmateA, inmateA}, "rootfs.ext4")
	}()
	select {
	case err := <-done:
		unlockBase()
		t.Fatalf("Compose finished while base lock was held: %v", err)
	case <-time.After(60 * time.Millisecond):
	}
	unlockBase()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Compose after base unlock = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Compose did not finish after base lock release")
	}

	// Concurrent compositions with opposite argument orders do not deadlock.
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 2 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			errs <- store.Compose(box1, baseTag, []string{inmateB, inmateA}, "rootfs.ext4")
		}()
		go func() {
			defer wg.Done()
			errs <- store.Compose(box2, baseTag, []string{inmateA, inmateB}, "rootfs.ext4")
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Compose = %v", err)
		}
	}
}
