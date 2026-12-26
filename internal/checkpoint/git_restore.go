package checkpoint

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type GitRestoreOptions struct {
	BackupDir string
	PruneRefs bool
}

type GitRestoreResult struct {
	RestoredRefs    int
	KeptNewRefs     []string
	PrunedRefs      []string
	HeadChanged     bool
	IndexSynced     bool
	ObjectsRestored int
}

var gitInProgressMarkers = []string{
	"MERGE_HEAD",
	"REBASE_HEAD",
	"CHERRY_PICK_HEAD",
	"REVERT_HEAD",
	"BISECT_LOG",
	"rebase-merge",
	"rebase-apply",
}

func CheckGitRestorableWithBackup(projectDir, backupDir string, target *GitState) error {
	if target == nil {
		return errors.New("this checkpoint has no recorded git state")
	}
	if err := validateGitState(target); err != nil {
		return err
	}
	gitDir, _, ok, err := resolveGitDir(projectDir)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("this project is not a git repository")
	}
	for _, marker := range gitInProgressMarkers {
		if _, err := os.Stat(filepath.Join(gitDir, marker)); err == nil {
			return fmt.Errorf(
				"cannot restore git state while a git operation (%s) is in progress",
				marker)
		}
	}

	objects := uniqueGitObjects(target)
	if len(objects) == 0 {
		return nil
	}
	missing, err := missingGitObjects(projectDir, objects)
	if err != nil {
		return fmt.Errorf("cannot verify git objects: %w", err)
	}
	if len(missing) > 0 && gitBackupExists(backupDir) {
		stillMissing, backupErr := missingGitObjects(backupDir, missing)
		if backupErr == nil {
			missing = stillMissing
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf(
			"git object %s is no longer in the repository (it may have been garbage-collected)",
			missing[0])
	}
	return nil
}

func RestoreGitStateWithOptions(
	projectDir string, target *GitState, options GitRestoreOptions,
) (GitRestoreResult, error) {
	if err := CheckGitRestorableWithBackup(projectDir, options.BackupDir, target); err != nil {
		return GitRestoreResult{}, err
	}
	current, err := CaptureGitState(projectDir)
	if err != nil {
		return GitRestoreResult{}, err
	}
	if current == nil {
		return GitRestoreResult{}, errors.New("this project is not a git repository")
	}

	var result GitRestoreResult
	objects := uniqueGitObjects(target)
	if len(objects) > 0 && gitBackupExists(options.BackupDir) {
		missing, err := missingGitObjects(projectDir, objects)
		if err != nil {
			return GitRestoreResult{}, fmt.Errorf("cannot verify git objects: %w", err)
		}
		if len(missing) > 0 {
			if err := transferGitObjects(options.BackupDir, projectDir, missing); err != nil {
				return GitRestoreResult{}, fmt.Errorf("cannot restore archived git objects: %w", err)
			}
			result.ObjectsRestored = len(missing)
		}
	}

	names := make([]string, 0, len(target.Refs))
	for name := range target.Refs {
		names = append(names, name)
	}
	slices.Sort(names)

	var newRefs []string
	for name := range current.Refs {
		if _, existed := target.Refs[name]; !existed {
			newRefs = append(newRefs, name)
		}
	}
	slices.Sort(newRefs)

	// Detach or move HEAD before deleting a newly created branch that HEAD currently points to.
	headMovedEarly := false
	if options.PruneRefs && len(newRefs) > 0 {
		if currentBranch, symbolic := strings.CutPrefix(current.Head, "ref: "); symbolic &&
			slices.Contains(newRefs, currentBranch) && target.Head != current.Head {
			if err := setGitHead(projectDir, target.Head); err != nil {
				return result, err
			}
			result.HeadChanged = true
			headMovedEarly = true
		}
	}

	var transaction strings.Builder
	transaction.WriteString("start\n")
	txUpdates := 0
	for _, name := range names {
		sha := target.Refs[name]
		if current.Refs[name] == sha {
			continue
		}
		fmt.Fprintf(&transaction, "update %s %s\n", name, sha)
		result.RestoredRefs++
		txUpdates++
	}
	if options.PruneRefs {
		for _, name := range newRefs {
			fmt.Fprintf(&transaction, "delete %s\n", name)
			result.PrunedRefs = append(result.PrunedRefs, name)
			txUpdates++
		}
	} else {
		result.KeptNewRefs = newRefs
	}
	transaction.WriteString("commit\n")

	if txUpdates > 0 {
		if _, err := runSafeGit(projectDir, transaction.String(),
			"update-ref", "--stdin", "--create-reflog"); err != nil {
			return result, fmt.Errorf("cannot restore git refs: %w", err)
		}
	}

	if !headMovedEarly && target.Head != current.Head {
		if err := setGitHead(projectDir, target.Head); err != nil {
			return result, err
		}
		result.HeadChanged = true
	}

	updated, err := CaptureGitState(projectDir)
	if err != nil {
		return result, fmt.Errorf("cannot sync git index: %w", err)
	}
	if headResolvesToCommit(updated) {
		if _, err := runSafeGit(projectDir, "", "read-tree", "HEAD"); err != nil {
			return result, fmt.Errorf("cannot sync git index: %w", err)
		}
		result.IndexSynced = true
	} else {
		gitDir, _, ok, err := resolveGitDir(projectDir)
		if err != nil {
			return result, fmt.Errorf("cannot sync git index: %w", err)
		}
		if !ok {
			return result, errors.New("this project is not a git repository")
		}
		if err := os.Remove(filepath.Join(gitDir, "index")); err != nil &&
			!errors.Is(err, os.ErrNotExist) {
			return result, fmt.Errorf("cannot sync git index: %w", err)
		}
		result.IndexSynced = true
	}
	return result, nil
}

func setGitHead(projectDir, targetHead string) error {
	if branch, symbolic := strings.CutPrefix(targetHead, "ref: "); symbolic {
		if _, err := runSafeGit(projectDir, "", "symbolic-ref", "HEAD", branch); err != nil {
			return fmt.Errorf("cannot restore git HEAD: %w", err)
		}
		return nil
	}
	if _, err := runSafeGit(projectDir, "", "update-ref", "--no-deref", "HEAD", targetHead); err != nil {
		return fmt.Errorf("cannot restore git HEAD: %w", err)
	}
	return nil
}

func headResolvesToCommit(state *GitState) bool {
	if state == nil || state.Head == "" {
		return false
	}
	if branch, symbolic := strings.CutPrefix(state.Head, "ref: "); symbolic {
		return state.Refs[branch] != ""
	}
	return isGitObjectID(state.Head)
}
