package plugin

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"prison/internal/config"
	"prison/internal/state"
)

type Inmate struct {
	Manifest
	Name    string
	Version string
	Dir     string
	FS      fs.FS
	Bundled bool
	Trusted bool
	Trust   *TrustRecord
	Problem error
}

type TrustRecord = state.TrustRecord

type Registry struct {
	bundled fs.FS
	root    *state.Root
}

func NewRegistry(bundled fs.FS, root *state.Root) *Registry {
	return &Registry{bundled: bundled, root: root}
}

func (r *Registry) List() ([]*Inmate, error) {
	inmates, err := r.bundledInmates()
	if err != nil {
		return nil, err
	}
	shipped := make(map[string]bool, len(inmates))
	for _, inmate := range inmates {
		shipped[inmate.Name] = true
	}
	installed, err := r.installedInmates()
	if err != nil {
		return nil, err
	}
	for _, inmate := range installed {
		if shipped[inmate.Name] {
			inmate.Problem = fmt.Errorf(
				"%q is taken by a bundled inmate, so %s is ignored. "+
					"Run `prison inmate remove %s`",
				inmate.Name, inmate.Dir, inmate.Name)
		}
		inmates = append(inmates, inmate)
	}
	sort.SliceStable(inmates, func(first, second int) bool {
		if inmates[first].Name != inmates[second].Name {
			return inmates[first].Name < inmates[second].Name
		}
		return inmates[first].Bundled && !inmates[second].Bundled
	})
	return inmates, nil
}

func (r *Registry) Get(name string) (*Inmate, error) {
	inmates, err := r.List()
	if err != nil {
		return nil, err
	}
	var available []string
	var claiming []*Inmate
	for _, inmate := range inmates {
		if inmate.Name == name {
			return inmate, nil
		}
		if inmate.HasAlias(name) {
			claiming = append(claiming, inmate)
		}
		if len(available) == 0 || available[len(available)-1] != inmate.Name {
			available = append(available, inmate.Name)
		}
	}
	if len(claiming) > 0 {
		return inmateClaimingAlias(name, claiming)
	}
	listed := strings.Join(available, ", ")
	if listed == "" {
		listed = "none"
	}
	return nil, fmt.Errorf(
		"no inmate called %q. Installed inmates: %s", name, listed)
}

// inmateClaimingAlias relies on `List` to sort the bundled copy of a name
// first.
func inmateClaimingAlias(alias string, claiming []*Inmate) (*Inmate, error) {
	contested := []string{claiming[0].Name}
	for _, inmate := range claiming[1:] {
		if inmate.Name != claiming[0].Name {
			contested = append(contested, inmate.Name)
		}
	}
	if len(contested) == 1 {
		return claiming[0], nil
	}
	return nil, fmt.Errorf("%q is an alias of %s. Use the full name",
		alias, strings.Join(contested, " and "))
}

func (r *Registry) Load(specs []string) ([]*Inmate, error) {
	loaded := make([]*Inmate, 0, len(specs))
	seen := make(map[string]*Inmate, len(specs))
	for _, spec := range specs {
		name, version := config.SplitInmateSpec(spec)
		inmate, err := r.Get(name)
		if err != nil {
			return nil, err
		}
		if existing := seen[inmate.Name]; existing != nil {
			if existing.Version != version {
				return nil, fmt.Errorf(
					"the %s inmate is listed with two versions: %q and %q",
					inmate.Name, existing.Version, version)
			}
			continue
		}
		if inmate.Problem != nil {
			return nil, fmt.Errorf("the %s inmate cannot be used: %w",
				inmate.Name, inmate.Problem)
		}
		if !inmate.Trusted {
			return nil, fmt.Errorf("the %s inmate changed after approval. "+
				"Run `prison inmate trust %s`", inmate.Name, inmate.Name)
		}
		if version != "" {
			if inmate.Image.VersionArg == "" {
				return nil, fmt.Errorf(
					"the %s inmate does not support version pinning", inmate.Name)
			}
			inmate.Version = version
		}
		seen[inmate.Name] = inmate
		loaded = append(loaded, inmate)
	}
	return loaded, nil
}

func (r *Registry) bundledInmates() ([]*Inmate, error) {
	if r.bundled == nil {
		return nil, nil
	}
	entries, err := fs.ReadDir(r.bundled, ".")
	if err != nil {
		return nil, fmt.Errorf("cannot read the bundled inmates: %w", err)
	}
	var inmates []*Inmate
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		directory, err := fs.Sub(r.bundled, entry.Name())
		if err != nil {
			return nil, fmt.Errorf("cannot read the bundled %s inmate: %w", entry.Name(), err)
		}
		if _, err := fs.Stat(directory, ManifestFileName); err != nil {
			continue
		}
		inmate := newInmate(entry.Name(), "", directory)
		inmate.Bundled = true
		inmate.Trusted = true
		inmates = append(inmates, inmate)
	}
	return inmates, nil
}

func (r *Registry) installedInmates() ([]*Inmate, error) {
	if r.root == nil {
		return nil, nil
	}
	installDir := r.root.InmatesDir()
	entries, err := os.ReadDir(installDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", installDir, err)
	}
	var inmates []*Inmate
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		directory := filepath.Join(installDir, entry.Name())
		if _, err := os.Stat(filepath.Join(directory, ManifestFileName)); err != nil {
			continue
		}
		inmate := newInmate(entry.Name(), directory, os.DirFS(directory))
		record, err := r.root.TrustRecord("inmate", entry.Name())
		if err != nil {
			return nil, err
		}
		inmate.Trust = record
		matched, err := r.hashMatchesRecord(inmate, record)
		if err != nil {
			if inmate.Problem == nil {
				inmate.Problem = err
			}
		} else {
			inmate.Trusted = matched
		}
		inmates = append(inmates, inmate)
	}
	return inmates, nil
}

func newInmate(name, directory string, fsys fs.FS) *Inmate {
	inmate := &Inmate{Name: name, Dir: directory, FS: fsys}
	data, err := fs.ReadFile(fsys, ManifestFileName)
	if err != nil {
		inmate.Problem = fmt.Errorf("cannot read its %s: %w", ManifestFileName, err)
		return inmate
	}
	manifest, err := ParseManifest(data)
	if err != nil {
		inmate.Problem = err
		return inmate
	}
	if manifest.Inmate.Name != name {
		inmate.Problem = fmt.Errorf(
			"its %s names the inmate %q but the directory is %q",
			ManifestFileName, manifest.Inmate.Name, name)
		return inmate
	}
	inmate.Manifest = *manifest
	return inmate
}

func (r *Registry) hashMatchesRecord(
	inmate *Inmate, record *TrustRecord,
) (bool, error) {
	if record == nil || record.Hash == "" {
		return false, nil
	}
	hash, err := TreeHash(inmate.FS)
	if err != nil {
		return false, err
	}
	return hash == record.Hash, nil
}

func (i *Inmate) HasAlias(name string) bool {
	for _, alias := range i.Inmate.Aliases {
		if alias == name {
			return true
		}
	}
	return false
}

// IsPinnedVersion reports whether the inmate is pinned to a fixed version
// rather than unpinned, `latest`, or a declared moving tag.
func (i *Inmate) IsPinnedVersion() bool {
	if i == nil || i.Version == "" || i.Version == "latest" {
		return false
	}
	return !slices.Contains(i.Image.MovingTags, i.Version)
}

func (i *Inmate) Origin() (string, string) {
	if i.Trust == nil {
		return "", ""
	}
	return i.Trust.OriginURL, i.Trust.OriginRef
}
