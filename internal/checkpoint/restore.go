package checkpoint

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
)

// restoreTemporarySuffix is in `DefaultIgnores`, so scans skip these files.
const restoreTemporarySuffix = ".prison-partial"

type RestoreOptions struct {
	Git          bool
	PruneRefs    bool
	Paths        []string
	MaxAutomatic int
	OnProgress   func(Progress)
}

type RestoreResult struct {
	Automatic string
	Written   int
	Removed   int
	Git       *GitRestoreResult
	GitDrift  []GitChange
	Unmatched []string
	Warnings  []string
	Partial   bool
}

func (store *Store) RestoreWithOptions(
	wanted string, options RestoreOptions,
) (RestoreResult, error) {
	if options.PruneRefs && !options.Git {
		return RestoreResult{}, errors.New(
			"cannot use `--prune-refs` without `--git`")
	}
	partial := len(options.Paths) > 0 && !slices.Contains(options.Paths, ".")
	if options.Git && len(options.Paths) > 0 {
		return RestoreResult{}, errors.New(
			"cannot combine `--git` with file paths")
	}

	identifier, recorded, err := store.restorablePaths(wanted, options.Paths)
	if err != nil {
		return RestoreResult{}, err
	}

	var unmatched []string
	if partial {
		present, _, err := store.scanWithCallback(false, options.OnProgress)
		if err != nil {
			return RestoreResult{}, err
		}
		var anyMatched bool
		unmatched, anyMatched = unmatchedRestorePaths(
			options.Paths, recorded, present)
		if !anyMatched {
			return RestoreResult{}, fmt.Errorf(
				"checkpoint %s and the working tree have no path %s",
				identifier, unmatched[0])
		}
	}

	targetGit, err := store.prepareGitRestore(identifier, options)
	if err != nil {
		return RestoreResult{}, err
	}

	automatic, created, err := store.TakeWithOptions(
		fmt.Sprintf("automatic, before restoring %s", identifier),
		TakeOptions{
			IfChanged:    true,
			Automatic:    true,
			MaxAutomatic: options.MaxAutomatic,
			ProtectIDs:   []string{identifier},
			OnProgress:   options.OnProgress,
		})
	if err != nil {
		return RestoreResult{}, err
	}

	var filterPaths []string
	if partial {
		filterPaths = options.Paths
	}
	result, err := store.restorePaths(identifier, recorded, filterPaths)
	if created {
		result.Automatic = automatic.ID
	}
	result.Warnings = append(result.Warnings, automatic.Warnings...)
	result.Unmatched = unmatched
	result.Partial = partial
	if err != nil {
		return result, err
	}
	if err := store.finishGitRestore(
		identifier, targetGit, options, &result); err != nil {
		return result, err
	}
	return result, nil
}

// RestoreWithoutAutomaticWithOptions serves `back` and `forward`.
func (store *Store) RestoreWithoutAutomaticWithOptions(
	wanted string, options RestoreOptions,
) (RestoreResult, error) {
	if options.PruneRefs && !options.Git {
		return RestoreResult{}, errors.New(
			"cannot use `--prune-refs` without `--git`")
	}
	identifier, recorded, err := store.restorablePaths(wanted, nil)
	if err != nil {
		return RestoreResult{}, err
	}
	targetGit, err := store.prepareGitRestore(identifier, options)
	if err != nil {
		return RestoreResult{}, err
	}
	head, err := store.DiffTarget("")
	if err != nil {
		return RestoreResult{}, err
	}
	changes, _, _, _, err := store.Diff(head)
	if err != nil {
		return RestoreResult{}, err
	}
	if !changes.Empty() {
		return RestoreResult{}, fmt.Errorf(
			"the project changed since checkpoint %s. "+
				"Run `prison checkpoint` first", head)
	}
	if options.Git {
		gitChanges, err := store.GitDiff(head)
		if err != nil {
			return RestoreResult{}, err
		}
		if len(gitChanges) > 0 {
			return RestoreResult{}, fmt.Errorf(
				"git refs changed since checkpoint %s. "+
					"Run `prison checkpoint` first", head)
		}
	}
	result, err := store.restorePaths(identifier, recorded, nil)
	if err != nil {
		return result, err
	}
	if err := store.finishGitRestore(
		identifier, targetGit, options, &result); err != nil {
		return result, err
	}
	return result, nil
}

func (store *Store) prepareGitRestore(
	identifier string, options RestoreOptions,
) (*GitState, error) {
	if !options.Git {
		return nil, nil
	}
	metadata, err := store.Metadata(identifier)
	if err != nil {
		return nil, err
	}
	if err := CheckGitRestorableWithBackup(
		store.Project, store.GitBackupDir(), metadata.Git); err != nil {
		return nil, err
	}
	return metadata.Git, nil
}

func (store *Store) finishGitRestore(
	identifier string, targetGit *GitState, options RestoreOptions,
	result *RestoreResult,
) error {
	if options.Git {
		gitResult, err := RestoreGitStateWithOptions(store.Project, targetGit,
			GitRestoreOptions{
				BackupDir: store.GitBackupDir(),
				PruneRefs: options.PruneRefs,
			})
		if err != nil {
			return err
		}
		result.Git = &gitResult
		return nil
	}
	if result.Partial {
		return nil
	}
	drift, err := store.GitDiff(identifier)
	if err != nil {
		result.Warnings = append(result.Warnings,
			fmt.Sprintf("cannot inspect git state: %v", err))
		return nil
	}
	result.GitDrift = drift
	return nil
}

// restorablePaths runs before any removal so that a restore will not stop
// halfway.
func (store *Store) restorablePaths(
	wanted string, paths []string,
) (string, Manifest, error) {
	identifier, err := store.Resolve(wanted)
	if err != nil {
		return "", nil, err
	}
	recorded, err := store.Manifest(identifier)
	if err != nil {
		return "", nil, err
	}
	for _, entry := range recorded {
		if entry.Kind == KindDirectory {
			continue
		}
		if len(paths) > 0 && !matchesAnyPath(entry.Path, paths) {
			continue
		}
		if err := store.checkEntryBlob(entry.Path, entry.Digest); err != nil {
			return "", nil, err
		}
	}
	return identifier, recorded, nil
}

func matchesAnyPath(path string, filters []string) bool {
	if len(filters) == 0 {
		return true
	}
	for _, wanted := range filters {
		if pathIsUnder(path, wanted) {
			return true
		}
	}
	return false
}

func unmatchedRestorePaths(
	paths []string, recorded, present Manifest,
) (unmatched []string, anyMatched bool) {
	matched := make(map[string]bool, len(paths))
	for _, manifest := range []Manifest{recorded, present} {
		for _, entry := range manifest {
			for _, wanted := range paths {
				if pathIsUnder(entry.Path, wanted) {
					matched[wanted] = true
					anyMatched = true
				}
			}
		}
	}
	for _, wanted := range paths {
		if !matched[wanted] && !slices.Contains(unmatched, wanted) {
			unmatched = append(unmatched, wanted)
		}
	}
	return unmatched, anyMatched
}

func (store *Store) restorePaths(
	identifier string, recorded Manifest, paths []string,
) (RestoreResult, error) {
	present, _, err := store.Scan()
	if err != nil {
		return RestoreResult{}, err
	}
	project, err := store.openProject()
	if err != nil {
		return RestoreResult{}, err
	}
	defer project.Close()

	partial := len(paths) > 0
	var result RestoreResult
	keep := recorded.Index()
	obsolete := make([]string, 0, len(present))
	for _, entry := range present {
		if partial && !matchesAnyPath(entry.Path, paths) {
			continue
		}
		if _, wanted := keep[entry.Path]; !wanted {
			obsolete = append(obsolete, entry.Path)
		}
	}
	slices.Sort(obsolete)
	for index := len(obsolete) - 1; index >= 0; index-- {
		err := removePath(project, obsolete[index])
		if errors.Is(err, errDirectoryNotEmpty) {
			continue
		}
		if err != nil {
			return result, fmt.Errorf("cannot remove %s: %w",
				obsolete[index], err)
		}
		result.Removed++
	}

	ordered := make(Manifest, 0, len(recorded))
	for _, entry := range recorded {
		if partial && !matchesAnyPath(entry.Path, paths) {
			continue
		}
		ordered = append(ordered, entry)
	}
	slices.SortFunc(ordered, func(left, right Entry) int {
		if left.Kind != right.Kind {
			if left.Kind == KindDirectory {
				return -1
			}
			if right.Kind == KindDirectory {
				return 1
			}
		}
		return cmp.Compare(left.Path, right.Path)
	})
	for _, entry := range ordered {
		content, err := store.entryContent(entry)
		if err != nil {
			return result, err
		}
		if err := WriteEntry(project, entry, content); err != nil {
			return result, err
		}
		result.Written++
	}

	if !partial {
		if err := store.SetHead(identifier); err != nil {
			return result, err
		}
	}
	return result, nil
}

func (store *Store) entryContent(entry Entry) ([]byte, error) {
	if entry.Kind == KindDirectory {
		return nil, nil
	}
	return store.readStoredEntry(entry.Path, entry.Digest)
}

func (store *Store) Step(direction int) (string, error) {
	identifiers, err := store.identifiers()
	if err != nil {
		return "", err
	}
	if len(identifiers) == 0 {
		return "", errNoCheckpoints
	}
	position := len(identifiers) - 1
	if head, ok := store.Head(); ok {
		if found := slices.Index(identifiers, head); found >= 0 {
			position = found
		}
	}
	target := position + direction
	if target < 0 {
		return "", fmt.Errorf(
			"checkpoint %s is the earliest one",
			identifiers[position])
	}
	if target >= len(identifiers) {
		return "", fmt.Errorf(
			"checkpoint %s is the latest one",
			identifiers[position])
	}
	return identifiers[target], nil
}

func WriteEntry(project *os.Root, entry Entry, content []byte) error {
	name := filepath.FromSlash(entry.Path)
	if entry.Kind == KindDirectory {
		if information, err := project.Lstat(name); err == nil &&
			!information.IsDir() {
			if err := removePath(project, name); err != nil {
				return fmt.Errorf("cannot replace %s: %w", entry.Path, err)
			}
		}
		if err := project.MkdirAll(name, 0o755); err != nil {
			return fmt.Errorf("cannot create %s: %w", entry.Path, err)
		}
		return nil
	}
	if err := project.MkdirAll(filepath.Dir(name), 0o755); err != nil {
		return fmt.Errorf("cannot create the parent directory of %s: %w",
			entry.Path, err)
	}

	if entry.Kind == KindLink {
		if err := removePath(project, name); err != nil {
			return fmt.Errorf("cannot replace %s: %w", entry.Path, err)
		}
		if err := project.Symlink(string(content), name); err != nil {
			return fmt.Errorf("cannot create the link %s: %w",
				entry.Path, err)
		}
		return nil
	}

	mode := entry.Mode.Perm()
	if mode == 0 {
		mode = 0o644
	}
	if information, err := project.Lstat(name); err == nil &&
		!information.Mode().IsRegular() {
		if err := removePath(project, name); err != nil {
			return fmt.Errorf("cannot replace %s: %w", entry.Path, err)
		}
	}
	temporary := name + restoreTemporarySuffix
	// The agent can leave a link at the temporary path.
	_ = project.Remove(temporary)
	file, err := project.OpenFile(
		temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return fmt.Errorf("cannot write %s: %w", entry.Path, err)
	}
	if _, err := file.Write(content); err != nil {
		_ = file.Close()
		_ = project.Remove(temporary)
		return fmt.Errorf("cannot write %s: %w", entry.Path, err)
	}
	if err := file.Chmod(mode); err != nil {
		_ = file.Close()
		_ = project.Remove(temporary)
		return fmt.Errorf("cannot set the permissions of %s: %w",
			entry.Path, err)
	}
	if err := file.Close(); err != nil {
		_ = project.Remove(temporary)
		return fmt.Errorf("cannot write %s: %w", entry.Path, err)
	}
	if err := project.Rename(temporary, name); err != nil {
		_ = project.Remove(temporary)
		return fmt.Errorf("cannot write %s: %w", entry.Path, err)
	}
	return nil
}

var errDirectoryNotEmpty = errors.New("the directory is not empty")

// removePath keeps a non-empty directory because it can contain ignored files.
func removePath(project *os.Root, name string) error {
	information, err := project.Lstat(name)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	err = project.Remove(name)
	if err != nil && information.IsDir() {
		if children, readErr := fs.ReadDir(project.FS(),
			filepath.ToSlash(name)); readErr == nil && len(children) > 0 {
			return errDirectoryNotEmpty
		}
	}
	return err
}
