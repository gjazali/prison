package ocilayout

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

const (
	mediaTypeOCIImageIndex      = "application/vnd.oci.image.index.v1+json"
	mediaTypeOCIImageManifest   = "application/vnd.oci.image.manifest.v1+json"
	mediaTypeOCIImageConfig     = "application/vnd.oci.image.config.v1+json"
	mediaTypeDockerManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"
)

type Descriptor struct {
	MediaType   string            `json:"mediaType,omitempty"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Annotations map[string]string `json:"annotations,omitempty"`
	Platform    map[string]any    `json:"platform,omitempty"`
}

type Index struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType,omitempty"`
	Manifests     []Descriptor `json:"manifests"`
}

type Manifest struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType,omitempty"`
	Config        Descriptor        `json:"config"`
	Layers        []Descriptor      `json:"layers"`
	Annotations   map[string]string `json:"annotations,omitempty"`
}

var (
	digestAlgorithmPattern = regexp.MustCompile(`^[a-z0-9]+([+_-][a-z0-9]+)*$`)
	digestEncodedPattern   = regexp.MustCompile(`^[a-zA-Z0-9=_-]+$`)
)

// BlobPath returns the path of a content-addressed blob inside `layout`.
func BlobPath(layout, digest string) (string, error) {
	algorithm, encoded, found := strings.Cut(digest, ":")
	if !found || !digestAlgorithmPattern.MatchString(algorithm) ||
		!digestEncodedPattern.MatchString(encoded) {
		return "", fmt.Errorf("digest %q is not valid", digest)
	}
	return filepath.Join(layout, "blobs", algorithm, encoded), nil
}

// ReadManifest resolves the image manifest in `layout`, unwrapping an OCI
// image index (e.g. BuildKit's multi-platform wrapper) when present.
func ReadManifest(layout string) (Manifest, error) {
	content, err := os.ReadFile(filepath.Join(layout, "index.json"))
	if err != nil {
		return Manifest{}, fmt.Errorf("cannot read the image index: %w", err)
	}
	var index Index
	if err := json.Unmarshal(content, &index); err != nil {
		return Manifest{}, fmt.Errorf("the image index in %s is not valid: %w", layout, err)
	}
	desc, ok := selectManifestDescriptor(index.Manifests)
	if !ok {
		return Manifest{}, fmt.Errorf("the image index in %s has no image manifest", layout)
	}
	return resolveManifestDescriptor(layout, desc, 0)
}

func resolveManifestDescriptor(layout string, desc Descriptor, depth int) (Manifest, error) {
	if depth > 4 {
		return Manifest{}, fmt.Errorf("nested OCI index depth exceeded in %s", layout)
	}
	path, err := BlobPath(layout, desc.Digest)
	if err != nil {
		return Manifest{}, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return Manifest{}, fmt.Errorf("cannot read manifest blob %s: %w", desc.Digest, err)
	}
	if desc.MediaType == mediaTypeOCIImageIndex || desc.MediaType == mediaTypeDockerManifestList {
		var nested Index
		if err := json.Unmarshal(raw, &nested); err != nil {
			return Manifest{}, fmt.Errorf("cannot parse nested index %s: %w", desc.Digest, err)
		}
		inner, ok := selectManifestDescriptor(nested.Manifests)
		if !ok {
			return Manifest{}, fmt.Errorf("nested index %s in %s has no image manifest", desc.Digest, layout)
		}
		return resolveManifestDescriptor(layout, inner, depth+1)
	}
	var manifest Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return Manifest{}, fmt.Errorf("cannot parse manifest %s: %w", desc.Digest, err)
	}
	// Handle untyped nested index blobs that lack a MediaType on the outer descriptor.
	if manifest.Config.Digest == "" {
		var nested Index
		if json.Unmarshal(raw, &nested) == nil && len(nested.Manifests) > 0 {
			if inner, ok := selectManifestDescriptor(nested.Manifests); ok {
				return resolveManifestDescriptor(layout, inner, depth+1)
			}
		}
	}
	if manifest.Config.Digest == "" {
		return Manifest{}, fmt.Errorf("manifest %s in %s has no config digest", desc.Digest, layout)
	}
	return manifest, nil
}

func selectManifestDescriptor(manifests []Descriptor) (Descriptor, bool) {
	for _, desc := range manifests {
		if desc.Digest == "" {
			continue
		}
		if desc.Annotations["vnd.docker.reference.type"] == "attestation-manifest" {
			continue
		}
		return desc, true
	}
	return Descriptor{}, false
}

// Compose builds a new OCI image layout at `destLayout` by stacking the base
// image layers from `baseLayout` followed by each inmate layout's delta layers
// (layers added on top of `baseLayout`). Blobs are hardlinked when on the same
// filesystem so composition copies zero layer bytes.
func Compose(destLayout, tag, baseLayout string, inmateLayouts []string) error {
	baseManifest, err := ReadManifest(baseLayout)
	if err != nil {
		return fmt.Errorf("cannot read base image manifest: %w", err)
	}
	baseRawConfig, baseDiffIDs, baseEnv, err := readFullConfig(baseLayout, baseManifest.Config.Digest)
	if err != nil {
		return fmt.Errorf("cannot read base image config: %w", err)
	}
	if len(baseManifest.Layers) != len(baseDiffIDs) {
		return fmt.Errorf("base image layer count (%d) does not match diff_ids (%d)",
			len(baseManifest.Layers), len(baseDiffIDs))
	}

	layers := slices.Clone(baseManifest.Layers)
	diffIDs := slices.Clone(baseDiffIDs)
	composedEnv := slices.Clone(baseEnv)
	blobSources := make(map[string]string, len(layers)+len(inmateLayouts)*2)
	for _, layer := range baseManifest.Layers {
		src, err := BlobPath(baseLayout, layer.Digest)
		if err != nil {
			return err
		}
		blobSources[layer.Digest] = src
	}

	var composedHistory []any
	if existing, ok := baseRawConfig["history"].([]any); ok {
		composedHistory = slices.Clone(existing)
	}
	baseHistoryCount := len(composedHistory)

	for _, inmateLayout := range inmateLayouts {
		inmateManifest, err := ReadManifest(inmateLayout)
		if err != nil {
			return fmt.Errorf("cannot read inmate image manifest %s: %w", inmateLayout, err)
		}
		inmateRawConfig, inmateDiffIDs, inmateEnv, err := readFullConfig(inmateLayout, inmateManifest.Config.Digest)
		if err != nil {
			return fmt.Errorf("cannot read inmate image config %s: %w", inmateLayout, err)
		}
		if len(inmateManifest.Layers) != len(inmateDiffIDs) {
			return fmt.Errorf("inmate image %s layer count (%d) does not match diff_ids (%d)",
				inmateLayout, len(inmateManifest.Layers), len(inmateDiffIDs))
		}
		if len(inmateDiffIDs) < len(baseDiffIDs) || !slices.Equal(inmateDiffIDs[:len(baseDiffIDs)], baseDiffIDs) {
			return fmt.Errorf("inmate image %s does not share base image layers", inmateLayout)
		}

		deltaLayers := inmateManifest.Layers[len(baseDiffIDs):]
		deltaDiffIDs := inmateDiffIDs[len(baseDiffIDs):]
		for _, layer := range deltaLayers {
			src, err := BlobPath(inmateLayout, layer.Digest)
			if err != nil {
				return err
			}
			blobSources[layer.Digest] = src
		}
		layers = append(layers, deltaLayers...)
		diffIDs = append(diffIDs, deltaDiffIDs...)
		composedEnv = mergeEnvDelta(baseEnv, composedEnv, inmateEnv)

		if inmateHist, ok := inmateRawConfig["history"].([]any); ok && len(inmateHist) > baseHistoryCount {
			composedHistory = append(composedHistory, inmateHist[baseHistoryCount:]...)
		}
	}

	blobsDir := filepath.Join(destLayout, "blobs", "sha256")
	if err := os.MkdirAll(blobsDir, 0o755); err != nil {
		return fmt.Errorf("cannot create %s: %w", blobsDir, err)
	}

	for digest, srcPath := range blobSources {
		dstPath, err := BlobPath(destLayout, digest)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(dstPath), 0o755); err != nil {
			return err
		}
		if err := linkOrCopyFile(srcPath, dstPath); err != nil {
			return fmt.Errorf("cannot stage layer blob %s: %w", digest, err)
		}
	}

	// Update config JSON with merged Env, DiffIDs, and History while preserving
	// all other base config fields (Entrypoint, Cmd, WorkingDir, User, OS, Arch).
	cfgObj, _ := baseRawConfig["config"].(map[string]any)
	if cfgObj == nil {
		cfgObj = map[string]any{}
	}
	cfgObj["Env"] = composedEnv
	baseRawConfig["config"] = cfgObj

	rootfsObj, _ := baseRawConfig["rootfs"].(map[string]any)
	if rootfsObj == nil {
		rootfsObj = map[string]any{}
	}
	rootfsObj["type"] = "layers"
	rootfsObj["diff_ids"] = diffIDs
	baseRawConfig["rootfs"] = rootfsObj
	if len(composedHistory) > 0 {
		baseRawConfig["history"] = composedHistory
	}

	configBytes, err := json.Marshal(baseRawConfig)
	if err != nil {
		return fmt.Errorf("cannot encode composed image config: %w", err)
	}
	configDigest, err := writeDigestBlob(destLayout, configBytes)
	if err != nil {
		return err
	}

	configMediaType := baseManifest.Config.MediaType
	if configMediaType == "" {
		configMediaType = mediaTypeOCIImageConfig
	}
	composedManifest := Manifest{
		SchemaVersion: 2,
		MediaType:     mediaTypeOCIImageManifest,
		Config: Descriptor{
			MediaType: configMediaType,
			Digest:    configDigest,
			Size:      int64(len(configBytes)),
		},
		Layers: layers,
	}
	manifestBytes, err := json.Marshal(composedManifest)
	if err != nil {
		return fmt.Errorf("cannot encode composed image manifest: %w", err)
	}
	manifestDigest, err := writeDigestBlob(destLayout, manifestBytes)
	if err != nil {
		return err
	}

	if err := os.WriteFile(filepath.Join(destLayout, "oci-layout"),
		[]byte(`{"imageLayoutVersion":"1.0.0"}`+"\n"), 0o644); err != nil {
		return err
	}
	index := Index{
		SchemaVersion: 2,
		MediaType:     mediaTypeOCIImageIndex,
		Manifests: []Descriptor{{
			MediaType: mediaTypeOCIImageManifest,
			Digest:    manifestDigest,
			Size:      int64(len(manifestBytes)),
			Annotations: map[string]string{
				"io.containerd.image.name":          tag,
				"org.opencontainers.image.ref.name": tag,
			},
		}},
	}
	indexBytes, err := json.Marshal(index)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(destLayout, "index.json"), indexBytes, 0o644)
}

func readFullConfig(layout, digest string) (map[string]any, []string, []string, error) {
	path, err := BlobPath(layout, digest)
	if err != nil {
		return nil, nil, nil, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("cannot read image config %s: %w", digest, err)
	}
	var generic map[string]any
	if err := json.Unmarshal(raw, &generic); err != nil {
		return nil, nil, nil, fmt.Errorf("cannot parse image config %s: %w", digest, err)
	}
	var typed struct {
		Config struct {
			Env []string `json:"Env"`
		} `json:"config"`
		RootFS struct {
			DiffIDs []string `json:"diff_ids"`
		} `json:"rootfs"`
	}
	if err := json.Unmarshal(raw, &typed); err != nil {
		return nil, nil, nil, fmt.Errorf("cannot parse image config fields %s: %w", digest, err)
	}
	return generic, typed.RootFS.DiffIDs, typed.Config.Env, nil
}

func writeDigestBlob(layout string, content []byte) (string, error) {
	sum := sha256.Sum256(content)
	hexSum := hex.EncodeToString(sum[:])
	digest := "sha256:" + hexSum
	path, err := BlobPath(layout, digest)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		return "", err
	}
	return digest, nil
}

func linkOrCopyFile(src, dst string) error {
	if _, err := os.Stat(dst); err == nil {
		return nil
	}
	if err := os.Link(src, dst); err == nil || errors.Is(err, os.ErrExist) {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	return out.Close()
}

func mergeEnvDelta(baseEnv, composedEnv, inmateEnv []string) []string {
	baseMap := envToMap(baseEnv)
	order, composedMap := envToOrderedMap(composedEnv)
	for _, entry := range inmateEnv {
		key, val, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if baseVal, existed := baseMap[key]; existed && baseVal == val {
			continue
		}
		if key == "PATH" {
			if basePath, hadBase := baseMap["PATH"]; hadBase {
				if merged, ok := mergePathDelta(basePath, composedMap["PATH"], val); ok {
					val = merged
				}
			}
		}
		if _, exists := composedMap[key]; !exists {
			order = append(order, key)
		}
		composedMap[key] = val
	}
	result := make([]string, 0, len(order))
	for _, key := range order {
		result = append(result, key+"="+composedMap[key])
	}
	return result
}

func mergePathDelta(basePath, currentPath, inmatePath string) (string, bool) {
	if currentPath == "" {
		return inmatePath, true
	}
	baseParts := map[string]bool{}
	for _, part := range strings.Split(basePath, ":") {
		if part != "" {
			baseParts[part] = true
		}
	}
	currentParts := strings.Split(currentPath, ":")
	seen := map[string]bool{}
	for _, part := range currentParts {
		if part != "" {
			seen[part] = true
		}
	}
	var prepends, appends []string
	beforeBase := true
	for _, part := range strings.Split(inmatePath, ":") {
		if part == "" {
			continue
		}
		if baseParts[part] {
			beforeBase = false
			continue
		}
		if seen[part] {
			continue
		}
		seen[part] = true
		if beforeBase {
			prepends = append(prepends, part)
		} else {
			appends = append(appends, part)
		}
	}
	if len(prepends) == 0 && len(appends) == 0 {
		return currentPath, true
	}
	out := make([]string, 0, len(prepends)+len(currentParts)+len(appends))
	out = append(out, prepends...)
	out = append(out, currentParts...)
	out = append(out, appends...)
	return strings.Join(out, ":"), true
}

func envToMap(entries []string) map[string]string {
	m := make(map[string]string, len(entries))
	for _, entry := range entries {
		if k, v, ok := strings.Cut(entry, "="); ok {
			m[k] = v
		}
	}
	return m
}

func envToOrderedMap(entries []string) ([]string, map[string]string) {
	order := make([]string, 0, len(entries))
	m := make(map[string]string, len(entries))
	for _, entry := range entries {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, exists := m[k]; !exists {
			order = append(order, k)
		}
		m[k] = v
	}
	return order, m
}
