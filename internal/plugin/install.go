package plugin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"prison/internal/fstree"
	"prison/internal/gitfetch"
)

var ErrNotApproved = errors.New("the inmate was not approved")

var reservedNames = map[string]bool{
	"up": true, "down": true, "rm": true, "shell": true, "run": true,
	"trust": true, "checkpoint": true, "setup": true, "ports": true,
	"status": true, "list": true, "build": true, "doctor": true,
	"inmate": true, "ecosystem": true, "egress": true, "config": true,
	"prune": true, "verify": true, "broker": true, "host": true,
	"secret": true, "help": true, "version": true,
}

// IsReservedName reports whether name collides with a built-in CLI command.
func IsReservedName(name string) bool {
	return reservedNames[name]
}

func (r *Registry) Install(
	ctx context.Context, url, ref string,
	approve func(description string) bool, out io.Writer,
) (*Inmate, error) {
	work, err := os.MkdirTemp("", "prison-inmate-")
	if err != nil {
		return nil, fmt.Errorf("cannot create a working directory: %w", err)
	}
	defer os.RemoveAll(work)
	fetched := filepath.Join(work, "plugin")
	if err := gitfetch.CloneShallow(ctx, url, ref, fetched); err != nil {
		return nil, err
	}
	return r.installFetched(fetched, "", url, ref, approve, out)
}

func (r *Registry) Update(
	ctx context.Context, name, ref string,
	approve func(description string) bool, out io.Writer,
) (*Inmate, error) {
	out = writerOrDiscard(out)
	inmate, err := r.Get(name)
	if err != nil {
		return nil, err
	}
	if inmate.Bundled {
		return nil, fmt.Errorf(
			"the %s inmate is bundled. Update prison to update it", inmate.Name)
	}
	url, recordedRef := inmate.Origin()
	if url == "" {
		return nil, fmt.Errorf(
			"the source of the %s inmate is not recorded", inmate.Name)
	}
	if ref == "" {
		ref = recordedRef
	}
	work, err := os.MkdirTemp("", "prison-inmate-")
	if err != nil {
		return nil, fmt.Errorf("cannot create a working directory: %w", err)
	}
	defer os.RemoveAll(work)
	fetched := filepath.Join(work, "plugin")
	if err := gitfetch.CloneShallow(ctx, url, ref, fetched); err != nil {
		return nil, err
	}
	fetchedHash, err := TreeHash(os.DirFS(fetched))
	if err != nil {
		return nil, err
	}
	installedHash, err := TreeHash(inmate.FS)
	if err != nil {
		return nil, err
	}
	if fetchedHash == installedHash {
		fmt.Fprintf(out, "the %s inmate is up to date\n", inmate.Name)
		return inmate, nil
	}
	return r.installFetched(fetched, inmate.Name, url, ref, approve, out)
}

func (r *Registry) Remove(name string) error {
	inmate, err := r.Get(name)
	if err != nil {
		return err
	}
	if inmate.Bundled {
		return fmt.Errorf(
			"the %s inmate is bundled and cannot be removed", inmate.Name)
	}
	if err := os.RemoveAll(inmate.Dir); err != nil {
		return fmt.Errorf("cannot remove %s: %w", inmate.Dir, err)
	}
	return r.removeTrustRecord(inmate.Name)
}

func (r *Registry) Trust(
	name string, approve func(description string) bool, out io.Writer,
) (*Inmate, error) {
	out = writerOrDiscard(out)
	inmate, err := r.Get(name)
	if err != nil {
		return nil, err
	}
	if inmate.Bundled {
		fmt.Fprintf(out,
			"the %s inmate is bundled and needs no approval\n", inmate.Name)
		return inmate, nil
	}
	if inmate.Problem != nil {
		return nil, fmt.Errorf(
			"the %s inmate cannot be approved: %w", inmate.Name, inmate.Problem)
	}
	if inmate.Trusted {
		fmt.Fprintf(out, "the %s inmate is approved\n", inmate.Name)
		return inmate, nil
	}
	description, err := approvalDescription(&inmate.Manifest, inmate.FS)
	if err != nil {
		return nil, err
	}
	if approve == nil || !approve(description) {
		return nil, ErrNotApproved
	}
	hash, err := TreeHash(inmate.FS)
	if err != nil {
		return nil, err
	}
	url, ref := inmate.Origin()
	record := &TrustRecord{Hash: hash, OriginURL: url, OriginRef: ref}
	if err := r.writeTrustRecord(inmate.Name, record); err != nil {
		return nil, err
	}
	fmt.Fprintf(out, "approved the %s inmate\n", inmate.Name)
	return r.Get(inmate.Name)
}

func (r *Registry) installFetched(
	source, expectedName, url, ref string,
	approve func(description string) bool, out io.Writer,
) (*Inmate, error) {
	out = writerOrDiscard(out)
	if r.installDir == "" {
		return nil, errors.New("this registry has no install directory")
	}
	data, err := os.ReadFile(filepath.Join(source, ManifestFileName))
	if err != nil {
		return nil, fmt.Errorf(
			"the repository has no %s: %w", ManifestFileName, err)
	}
	manifest, err := ParseManifest(data)
	if err != nil {
		return nil, err
	}
	name := manifest.Inmate.Name
	if expectedName != "" && name != expectedName {
		return nil, fmt.Errorf("the inmate name changed to %q from %q. "+
			"Install it with the new name", name, expectedName)
	}
	if err := r.refuseUnusableNames(manifest); err != nil {
		return nil, err
	}
	description, err := approvalDescription(manifest, os.DirFS(source))
	if err != nil {
		return nil, err
	}
	if approve == nil || !approve(description) {
		return nil, ErrNotApproved
	}
	destination := filepath.Join(r.installDir, name)
	if err := copyPluginTree(source, destination); err != nil {
		return nil, err
	}
	hash, err := TreeHash(os.DirFS(destination))
	if err != nil {
		return nil, err
	}
	record := &TrustRecord{Hash: hash, OriginURL: url, OriginRef: ref}
	if err := r.writeTrustRecord(name, record); err != nil {
		return nil, err
	}
	fmt.Fprintf(out, "installed the %s inmate at %s\n", name, destination)
	fmt.Fprintf(out,
		"enable it with PRISON_INMATES=%q or in ~/.prison/config.toml\n", name)
	return r.Get(name)
}

func (r *Registry) refuseUnusableNames(manifest *Manifest) error {
	shipped, err := r.bundledInmates()
	if err != nil {
		return err
	}
	wanted := append([]string{manifest.Inmate.Name}, manifest.Inmate.Aliases...)
	for _, name := range wanted {
		if reservedNames[name] {
			return fmt.Errorf("%q is taken by a prison command", name)
		}
		for _, bundled := range shipped {
			if bundled.Name == name {
				return fmt.Errorf("%q is taken by a bundled inmate", name)
			}
			if bundled.HasAlias(name) {
				return fmt.Errorf("the bundled %s inmate uses the alias %q",
					bundled.Name, name)
			}
		}
	}
	return nil
}

// copyPluginTree stages the copy in a directory that the registry ignores if
// it is left over.
func copyPluginTree(source, destination string) error {
	return gitfetch.SwapDirectory(destination, 0o755, ".install-*",
		func(staged string) error {
			return copyTree(source, staged)
		})
}

func copyTree(source, destination string) error {
	return filepath.WalkDir(source,
		func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if fstree.IsIgnored(entry.Name()) {
				if entry.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			relative, err := filepath.Rel(source, path)
			if err != nil {
				return err
			}
			target := filepath.Join(destination, relative)
			if entry.IsDir() {
				return os.MkdirAll(target, 0o755)
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if info.Mode()&fs.ModeSymlink != 0 {
				link, err := os.Readlink(path)
				if err != nil {
					return err
				}
				return os.Symlink(link, target)
			}
			if !info.Mode().IsRegular() {
				return nil
			}
			return gitfetch.CopyFile(path, target, info.Mode().Perm())
		})
}

func writerOrDiscard(out io.Writer) io.Writer {
	if out == nil {
		return io.Discard
	}
	return out
}
