// Package ocilayout reads OCI image layouts stored by microVM isolators.
package ocilayout

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	LayoutDirectory = "oci"
	TagFileName     = "tag"
)

var TagCharacters = strings.NewReplacer("/", "_", ":", "_", "@", "_")

type ImageConfig struct {
	Environment []string `json:"Env"`
}

// EscapeTag turns an OCI image tag into a filesystem-safe directory name.
func EscapeTag(tag string) string {
	return TagCharacters.Replace(tag)
}

// LayoutDigest reads the first manifest digest from `<layout>/index.json`.
func LayoutDigest(layout string) (string, error) {
	content, err := os.ReadFile(filepath.Join(layout, "index.json"))
	if err != nil {
		return "", fmt.Errorf("cannot read the image index: %w", err)
	}
	var index struct {
		Manifests []struct {
			Digest string `json:"digest"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(content, &index); err != nil {
		return "", fmt.Errorf("the image index in %s is not valid: %w",
			layout, err)
	}
	if len(index.Manifests) == 0 || index.Manifests[0].Digest == "" {
		return "", fmt.Errorf("the image index in %s is empty", layout)
	}
	return index.Manifests[0].Digest, nil
}

// ReadImageConfig reads `Env` from the OCI layout because the ext4 disk image
// keeps only the files.
func ReadImageConfig(layout string) (ImageConfig, error) {
	digest, err := LayoutDigest(layout)
	if err != nil {
		return ImageConfig{}, err
	}
	var manifest struct {
		Config struct {
			Digest string `json:"digest"`
		} `json:"config"`
	}
	if err := readBlob(layout, digest, &manifest); err != nil {
		return ImageConfig{}, err
	}
	var document struct {
		Config ImageConfig `json:"config"`
	}
	if err := readBlob(layout, manifest.Config.Digest, &document); err != nil {
		return ImageConfig{}, err
	}
	return document.Config, nil
}

func readBlob(layout, digest string, target any) error {
	algorithm, hexadecimal, found := strings.Cut(digest, ":")
	if !found {
		return fmt.Errorf("digest %q is not valid", digest)
	}
	path := filepath.Join(layout, "blobs", algorithm, hexadecimal)
	content, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("cannot read the image blob %s: %w", digest, err)
	}
	if err := json.Unmarshal(content, target); err != nil {
		return fmt.Errorf("the image blob %s is not valid: %w", digest, err)
	}
	return nil
}

// StoredImageTag recovers the human-readable OCI tag for an image directory.
func StoredImageTag(directory, fallbackName string) string {
	if data, err := os.ReadFile(filepath.Join(directory, TagFileName)); err == nil {
		if tag := strings.TrimSpace(string(data)); tag != "" {
			return tag
		}
	}
	if content, err := os.ReadFile(filepath.Join(directory, LayoutDirectory, "index.json")); err == nil {
		var index struct {
			Manifests []struct {
				Annotations map[string]string `json:"annotations"`
			} `json:"manifests"`
		}
		if json.Unmarshal(content, &index) == nil && len(index.Manifests) > 0 {
			if annotated := strings.TrimSpace(index.Manifests[0].Annotations["io.containerd.image.name"]); annotated != "" {
				return annotated
			}
		}
	}
	for _, prefix := range [][2]string{
		{"prison_base_", "prison/base:"},
		{"prison_box_", "prison/box:"},
	} {
		if rest, ok := strings.CutPrefix(fallbackName, prefix[0]); ok && rest != "" {
			return prefix[1] + rest
		}
	}
	return ""
}
