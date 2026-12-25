package plugin

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
)

type Placeholders struct {
	PlaceholderTail  string
	Inmate           string
	ProjectID        string
	ActiveCredential string
	InBoxLogin       bool
}

func (p Placeholders) replacer() *strings.Replacer {
	return strings.NewReplacer(
		"${placeholder_tail}", p.PlaceholderTail,
		"${inmate}", p.Inmate,
		"${project_id}", p.ProjectID,
	)
}

type HostSyncResult struct {
	Carried []string
	Removed []string
	Notes   []string
}

type hostSource struct {
	root    *os.Root
	baseDir string
}

func (h *hostSource) close() {
	if h != nil && h.root != nil {
		_ = h.root.Close()
	}
}

func openHostSource(homeDir, hostRoot string) (*hostSource, error) {
	if homeDir == "" {
		return &hostSource{}, nil
	}
	homeRoot, err := os.OpenRoot(homeDir)
	if errors.Is(err, fs.ErrNotExist) {
		return &hostSource{baseDir: homeDir}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot open %s: %w", homeDir, err)
	}
	rel := "."
	if hostRoot != "" {
		rel = homeRelativePath(hostRoot)
	}
	if rel == "." {
		return &hostSource{root: homeRoot, baseDir: homeDir}, nil
	}
	defer homeRoot.Close()
	relPath := filepath.FromSlash(rel)
	baseDir := filepath.Join(homeDir, relPath)
	sourceRoot, err := homeRoot.OpenRoot(relPath)
	if errors.Is(err, fs.ErrNotExist) {
		return &hostSource{baseDir: baseDir}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot open %s: %w", baseDir, err)
	}
	return &hostSource{root: sourceRoot, baseDir: baseDir}, nil
}

func RunHostOperations(
	inmate *Inmate, homeDir string, persistedHome string,
	placeholders Placeholders,
) (carried []string, notes []string, err error) {
	result, err := runHostOperations(
		inmate, homeDir, persistedHome, placeholders, false)
	return result.Carried, result.Notes, err
}

// MirrorHostOperations runs `[host]` operations and mirrors `[host].copy`
// entries and `[[host.json]]` sources while keeping box-owned keys outside
// `keep`.
func MirrorHostOperations(
	inmate *Inmate, homeDir string, persistedHome string,
	placeholders Placeholders,
) (HostSyncResult, error) {
	return runHostOperations(inmate, homeDir, persistedHome, placeholders, true)
}

// RunAuthOperations runs only auth-plumbing `[[host.json]]` operations and
// never copies host user configuration.
func RunAuthOperations(
	inmate *Inmate, persistedHome string, placeholders Placeholders,
) error {
	authOps := filterHostJSONOperations(inmate.Host.JSON, placeholders, true)
	if len(authOps) == 0 {
		return nil
	}
	destination, err := openPersistedRoot(persistedHome)
	if err != nil {
		return err
	}
	defer destination.Close()
	for _, operation := range authOps {
		if _, err := runJSONOperation(
			nil, destination, operation, placeholders, false, nil); err != nil {
			return err
		}
	}
	return nil
}

func runHostOperations(
	inmate *Inmate, homeDir string, persistedHome string,
	placeholders Placeholders, mirror bool,
) (HostSyncResult, error) {
	var result HostSyncResult
	host := inmate.Host
	source, err := openHostSource(homeDir, host.Root)
	if err != nil {
		return result, err
	}
	defer source.close()
	// The box can write the persisted home.
	destination, err := openPersistedRoot(persistedHome)
	if err != nil {
		return result, err
	}
	defer destination.Close()
	for _, entry := range host.Copy {
		copied, removed, notes, err := copyHostEntry(
			source, destination, entry, mirror)
		result.Notes = append(result.Notes, notes...)
		if err != nil {
			return result, err
		}
		if copied {
			result.Carried = append(result.Carried, entry)
		}
		for _, item := range removed {
			if !slices.Contains(result.Removed, item) {
				result.Removed = append(result.Removed, item)
			}
		}
	}
	mirrorPruned := map[string]bool{}
	operations := filterHostJSONOperations(host.JSON, placeholders, false)
	for _, operation := range operations {
		outcome, err := runJSONOperation(
			source, destination, operation, placeholders, mirror, mirrorPruned)
		result.Notes = append(result.Notes, outcome.notes...)
		if err != nil {
			return result, err
		}
		if outcome.written {
			if !slices.Contains(result.Carried, operation.To) {
				result.Carried = append(result.Carried, operation.To)
			}
			result.Removed = slices.DeleteFunc(result.Removed, func(v string) bool {
				return v == operation.To
			})
		}
		if outcome.removed && !slices.Contains(result.Removed, operation.To) {
			result.Removed = append(result.Removed, operation.To)
		}
	}
	return result, nil
}

func filterHostJSONOperations(
	operations []HostJSONOperation, placeholders Placeholders,
	authPlumbingOnly bool,
) []HostJSONOperation {
	var matched []HostJSONOperation
	for _, operation := range operations {
		if authPlumbingOnly && !operation.IsAuthPlumbing() {
			continue
		}
		if !matchesAuthMode(operation.WhenAuth, placeholders.InBoxLogin) {
			continue
		}
		if len(operation.WhenCredential) > 0 &&
			(placeholders.InBoxLogin ||
				!slices.Contains(
					operation.WhenCredential, placeholders.ActiveCredential)) {
			continue
		}
		matched = append(matched, operation)
	}
	return matched
}

func matchesAuthMode(whenAuth string, inBox bool) bool {
	switch whenAuth {
	case "":
		return true
	case AuthModeBroker:
		return !inBox
	case AuthModeInBox:
		return inBox
	default:
		return false
	}
}

func copyHostEntry(
	source *hostSource, destination *os.Root, entry string, mirror bool,
) (bool, []string, []string, error) {
	wantsDirectory := strings.HasSuffix(entry, "/")
	relative := strings.TrimSuffix(entry, "/")
	if err := requireInsideRelative(relative, "host.copy"); err != nil {
		return false, nil, nil, err
	}
	slashRel := path.Clean(relative)
	name := filepath.FromSlash(slashRel)
	if source == nil || source.root == nil {
		return handleMissingHostEntry(destination, entry, name, mirror)
	}
	info, err := source.root.Stat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return handleMissingHostEntry(destination, entry, name, mirror)
	}
	if err != nil {
		return false, nil, nil, fmt.Errorf(
			"cannot read %s: %w", filepath.Join(source.baseDir, name), err)
	}
	if wantsDirectory {
		if !info.IsDir() {
			return false, nil, []string{typeMismatchNote(entry)}, nil
		}
		pruned, notes, err := syncDirectory(
			source, slashRel, destination, name, mirror)
		if err != nil {
			return false, nil, notes, err
		}
		return true, pruned, notes, nil
	}
	if !info.Mode().IsRegular() {
		return false, nil, []string{typeMismatchNote(entry)}, nil
	}
	if mirror {
		if err := removeIfDirectory(destination, name); err != nil {
			return false, nil, nil, err
		}
	}
	err = copyHostFile(source, name, destination, name, info.Mode().Perm())
	if err != nil {
		return false, nil, nil, err
	}
	return true, nil, nil, nil
}

func handleMissingHostEntry(
	destination *os.Root, entry, name string, mirror bool,
) (bool, []string, []string, error) {
	if mirror {
		removed, err := removeInsideIfPresent(destination, name)
		if err != nil {
			return false, nil, nil, err
		}
		if removed {
			return false, []string{entry}, nil, nil
		}
	}
	note := fmt.Sprintf("skipped %s because it is not on the host", entry)
	return false, nil, []string{note}, nil
}

func typeMismatchNote(entry string) string {
	return fmt.Sprintf(
		"skipped %s because its type does not match the host", entry)
}

func syncDirectory(
	source *hostSource, sourceRel string, destination *os.Root, name string,
	mirror bool,
) ([]string, []string, error) {
	cleanRoot := filepath.Clean(name)
	var wantedDirs, wantedFiles map[string]bool
	if mirror {
		wantedDirs = map[string]bool{cleanRoot: true}
		wantedFiles = map[string]bool{}
	}
	var notes []string
	err := fs.WalkDir(source.root.FS(), sourceRel,
		func(walkPath string, entry fs.DirEntry, err error) error {
			if err != nil {
				return fmt.Errorf("cannot read %s: %w",
					filepath.Join(source.baseDir, filepath.FromSlash(walkPath)),
					err)
			}
			if walkPath != sourceRel && entry.Name() == ".DS_Store" {
				return nil
			}
			target := cleanRoot
			if walkPath != sourceRel {
				sub := strings.TrimPrefix(walkPath, sourceRel+"/")
				target = filepath.Clean(
					filepath.Join(cleanRoot, filepath.FromSlash(sub)))
			}
			if entry.Type()&fs.ModeSymlink != 0 {
				notes = append(notes, fmt.Sprintf(
					"skipped symlink %s on the host", walkPath))
				return nil
			}
			if entry.IsDir() {
				if mirror {
					if err := removeIfNonDirectory(destination, target); err != nil {
						return err
					}
					wantedDirs[target] = true
				}
				if err := destination.MkdirAll(target, 0o700); err != nil {
					return fmt.Errorf("cannot create %s: %w", target, err)
				}
				return nil
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return nil
			}
			if mirror {
				if err := removeIfDirectory(destination, target); err != nil {
					return err
				}
				wantedFiles[target] = true
			}
			sourceName := filepath.FromSlash(walkPath)
			return copyHostFile(
				source, sourceName, destination, target, info.Mode().Perm())
		})
	if err != nil {
		return nil, notes, err
	}
	if !mirror {
		return nil, notes, nil
	}
	pruned, err := pruneDirectory(destination, cleanRoot, wantedDirs, wantedFiles)
	return pruned, notes, err
}

func pruneDirectory(
	destination *os.Root, dir string,
	wantedDirs, wantedFiles map[string]bool,
) ([]string, error) {
	handle, err := destination.Open(dir)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", dir, err)
	}
	entries, err := handle.ReadDir(-1)
	handle.Close()
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", dir, err)
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name() < entries[j].Name()
	})
	var pruned []string
	for _, entry := range entries {
		child := filepath.Clean(filepath.Join(dir, entry.Name()))
		info, err := destination.Lstat(child)
		if err != nil {
			return pruned, fmt.Errorf("cannot inspect %s: %w", child, err)
		}
		if wantedDirs[child] && info.IsDir() {
			nested, err := pruneDirectory(
				destination, child, wantedDirs, wantedFiles)
			pruned = append(pruned, nested...)
			if err != nil {
				return pruned, err
			}
			continue
		}
		if wantedFiles[child] && info.Mode().IsRegular() {
			continue
		}
		removed, err := removeInsideIfPresent(destination, child)
		if err != nil {
			return pruned, err
		}
		if removed {
			label := filepath.ToSlash(child)
			if info.IsDir() {
				label += "/"
			}
			pruned = append(pruned, label)
		}
	}
	return pruned, nil
}

func removeIfDirectory(destination *os.Root, name string) error {
	info, err := destination.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot inspect %s: %w", name, err)
	}
	if info.IsDir() {
		if err := destination.RemoveAll(name); err != nil {
			return fmt.Errorf("cannot remove %s: %w", name, err)
		}
	}
	return nil
}

func removeIfNonDirectory(destination *os.Root, name string) error {
	info, err := destination.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot inspect %s: %w", name, err)
	}
	if info.IsDir() {
		return nil
	}
	if err := checkSymlinkInside(destination, name, info); err != nil {
		return fmt.Errorf("cannot replace %s: %w", name, err)
	}
	if err := destination.Remove(name); err != nil {
		return fmt.Errorf("cannot remove %s: %w", name, err)
	}
	return nil
}

func removeInsideIfPresent(destination *os.Root, name string) (bool, error) {
	info, err := destination.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot inspect %s: %w", name, err)
	}
	if err := checkSymlinkInside(destination, name, info); err != nil {
		return false, fmt.Errorf("cannot remove %s: %w", name, err)
	}
	if info.IsDir() {
		if err := destination.RemoveAll(name); err != nil {
			return false, fmt.Errorf("cannot remove %s: %w", name, err)
		}
		return true, nil
	}
	if err := destination.Remove(name); err != nil {
		return false, fmt.Errorf("cannot remove %s: %w", name, err)
	}
	return true, nil
}

func copyHostFile(
	source *hostSource, sourceName string, destination *os.Root,
	targetName string, mode fs.FileMode,
) error {
	data, err := source.root.ReadFile(sourceName)
	if err != nil {
		return fmt.Errorf("cannot read %s: %w",
			filepath.Join(source.baseDir, sourceName), err)
	}
	return writeInside(destination, targetName, data, mode)
}

type cachedHostJSON struct {
	document map[string]any
	found    bool
}

func HostEnvironment(inmate *Inmate, homeDir string) ([]string, error) {
	if len(inmate.Host.Environment) == 0 || homeDir == "" {
		return nil, nil
	}
	homeRoot, err := os.OpenRoot(homeDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("cannot open %s: %w", homeDir, err)
	}
	defer homeRoot.Close()

	cached := map[string]cachedHostJSON{}
	var assignments []string
	for _, source := range inmate.Host.Environment {
		relative := homeRelativePath(source.From)
		if relative == "." {
			return nil, fmt.Errorf("host.environment.from %q is a directory",
				source.From)
		}
		if err := requireInsideRelative(
			relative, "host.environment.from"); err != nil {
			return nil, err
		}
		pattern, err := source.matcher()
		if err != nil {
			return nil, err
		}
		name := filepath.FromSlash(relative)
		entry, ok := cached[name]
		if !ok {
			label := filepath.Join(homeDir, name)
			document, found, err := readJSONObjectLabeled(homeRoot, name, label)
			if err != nil {
				return nil, err
			}
			entry = cachedHostJSON{document: document, found: found}
			cached[name] = entry
		}
		if !entry.found {
			continue
		}
		value, ok := lookupDotted(entry.document, source.Path)
		if !ok {
			continue
		}
		if !matchesInFull(pattern, value) {
			continue
		}
		assignments = append(assignments, source.Name+"="+value)
	}
	return assignments, nil
}

// matchesInFull rejects a value that an unanchored pattern matches only in
// part.
func matchesInFull(pattern *regexp.Regexp, value string) bool {
	found := pattern.FindStringIndex(value)
	return found != nil && found[0] == 0 && found[1] == len(value)
}
