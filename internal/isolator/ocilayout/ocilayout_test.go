package ocilayout

import (
	"os"
	"path/filepath"
	"testing"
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
}
