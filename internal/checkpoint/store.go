package checkpoint

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"prison/internal/flock"
	"prison/internal/state"
)

const (
	objectsDirectory   = "objects"
	snapshotsDirectory = "snapshots"
	gitBackupDirectory = "git"
	headFile           = "HEAD"
	manifestSuffix     = ".manifest"
	metadataSuffix     = ".meta"
)

type Store struct {
	Dir          string
	Project      string
	Ignore       *Ignore
	UseGitignore bool
}

func Open(dir, projectDirectory string, ignore *Ignore) (*Store, error) {
	store := &Store{Dir: dir, Project: projectDirectory, Ignore: ignore}
	for _, name := range []string{objectsDirectory, snapshotsDirectory} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
			return nil, fmt.Errorf("cannot create the checkpoint store "+
				"under %s: %w", dir, err)
		}
	}
	return store, nil
}

func (store *Store) Lock() (func(), error) {
	return flock.Lock(filepath.Join(store.Dir, "lock"))
}

func (store *Store) openProject() (*os.Root, error) {
	project, err := os.OpenRoot(store.Project)
	if err != nil {
		return nil, fmt.Errorf("cannot open the project directory %s: %w",
			store.Project, err)
	}
	return project, nil
}

func (store *Store) readProjectFile(relativePath string) ([]byte, error) {
	project, err := store.openProject()
	if err != nil {
		return nil, err
	}
	defer project.Close()
	return project.ReadFile(filepath.FromSlash(relativePath))
}

func formatCheckpointID(number int) string {
	return fmt.Sprintf("%04d", number)
}

func (store *Store) snapshotPath(identifier, suffix string) string {
	return filepath.Join(
		store.Dir, snapshotsDirectory, identifier+suffix)
}

func (store *Store) GitBackupDir() string {
	return filepath.Join(store.Dir, gitBackupDirectory)
}

func (store *Store) identifiers() ([]string, error) {
	children, err := os.ReadDir(filepath.Join(store.Dir, snapshotsDirectory))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("cannot read the checkpoint store: %w", err)
	}
	var numbers []int
	for _, child := range children {
		name := child.Name()
		if !strings.HasSuffix(name, manifestSuffix) {
			continue
		}
		number, err := strconv.Atoi(strings.TrimSuffix(name, manifestSuffix))
		if err != nil {
			continue
		}
		numbers = append(numbers, number)
	}
	slices.Sort(numbers)
	identifiers := make([]string, 0, len(numbers))
	for _, number := range numbers {
		identifiers = append(identifiers, formatCheckpointID(number))
	}
	return identifiers, nil
}

func (store *Store) List() ([]Checkpoint, error) {
	identifiers, err := store.identifiers()
	if err != nil {
		return nil, err
	}
	checkpoints := make([]Checkpoint, 0, len(identifiers))
	for _, identifier := range identifiers {
		metadata, _ := store.Metadata(identifier)
		checkpoints = append(checkpoints,
			Checkpoint{ID: identifier, Metadata: metadata})
	}
	return checkpoints, nil
}

func (store *Store) Head() (string, bool) {
	data, err := os.ReadFile(filepath.Join(store.Dir, headFile))
	if err != nil {
		return "", false
	}
	identifier := strings.TrimSpace(string(data))
	return identifier, identifier != ""
}

func (store *Store) SetHead(identifier string) error {
	path := filepath.Join(store.Dir, headFile)
	if err := os.WriteFile(path, []byte(identifier+"\n"), 0o644); err != nil {
		return fmt.Errorf("cannot record the current checkpoint: %w", err)
	}
	return nil
}

func (store *Store) clearHead() error {
	err := os.Remove(filepath.Join(store.Dir, headFile))
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("cannot clear the current checkpoint: %w", err)
	}
	return nil
}

func (store *Store) Resolve(wanted string) (string, error) {
	identifiers, err := store.identifiers()
	if err != nil {
		return "", err
	}
	if len(identifiers) == 0 {
		return "", fmt.Errorf("no checkpoints for this project. " +
			"Run `prison checkpoint` to take one")
	}
	candidates := []string{strings.TrimSpace(wanted)}
	if number, err := strconv.Atoi(candidates[0]); err == nil {
		candidates = append(candidates, formatCheckpointID(number))
	}
	for _, candidate := range candidates {
		if slices.Contains(identifiers, candidate) {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("no checkpoint %s. This project has %s",
		wanted, strings.Join(identifiers, ", "))
}

func (store *Store) Manifest(identifier string) (Manifest, error) {
	data, err := os.ReadFile(
		store.snapshotPath(identifier, manifestSuffix))
	if err != nil {
		return nil, fmt.Errorf("cannot read checkpoint %s: %w",
			identifier, err)
	}
	manifest, err := parseManifest(data)
	if err != nil {
		return nil, fmt.Errorf("cannot read checkpoint %s: %w",
			identifier, err)
	}
	return manifest, nil
}

func (store *Store) Metadata(identifier string) (Metadata, error) {
	data, err := os.ReadFile(
		store.snapshotPath(identifier, metadataSuffix))
	if err != nil {
		return Metadata{}, fmt.Errorf(
			"cannot read the details of checkpoint %s: %w", identifier, err)
	}
	var document metadataDocument
	if err := json.Unmarshal(data, &document); err != nil {
		return Metadata{}, fmt.Errorf(
			"the details of checkpoint %s are not valid JSON: %w",
			identifier, err)
	}
	return document.metadata(), nil
}

func (store *Store) GitDiff(wanted string) ([]GitChange, error) {
	identifier, err := store.DiffTarget(wanted)
	if err != nil {
		return nil, err
	}
	metadata, err := store.Metadata(identifier)
	if err != nil {
		return nil, err
	}
	if metadata.Git == nil {
		return nil, nil
	}
	current, err := CaptureGitState(store.Project)
	if err != nil {
		return nil, err
	}
	return CompareGitState(metadata.Git, current), nil
}

func (store *Store) GitDiffBetween(fromWanted, toWanted string) ([]GitChange, error) {
	fromID, err := store.Resolve(fromWanted)
	if err != nil {
		return nil, err
	}
	toID, err := store.Resolve(toWanted)
	if err != nil {
		return nil, err
	}
	fromMeta, err := store.Metadata(fromID)
	if err != nil {
		return nil, err
	}
	toMeta, err := store.Metadata(toID)
	if err != nil {
		return nil, err
	}
	return CompareGitState(fromMeta.Git, toMeta.Git), nil
}

type TakeOptions struct {
	IfChanged    bool
	Automatic    bool
	MaxAutomatic int
}

func (store *Store) Take(label string) (Checkpoint, error) {
	taken, _, err := store.TakeWithOptions(label, TakeOptions{})
	return taken, err
}

func (store *Store) TakeWithOptions(
	label string, options TakeOptions,
) (Checkpoint, bool, error) {
	entries, skipped, err := store.scan(true)
	if err != nil {
		return Checkpoint{}, false, err
	}
	gitState, _ := CaptureGitState(store.Project)

	if options.IfChanged {
		if head, ok := store.Head(); ok {
			headManifest, mErr := store.Manifest(head)
			headMeta, metaErr := store.Metadata(head)
			if mErr == nil && metaErr == nil &&
				Compare(headManifest, entries).Empty() &&
				SameGitState(headMeta.Git, gitState) {
				return Checkpoint{
					ID:       head,
					Metadata: headMeta,
					Skipped:  skipped,
				}, false, nil
			}
		}
	}

	identifiers, err := store.identifiers()
	if err != nil {
		return Checkpoint{}, false, err
	}
	highest := 0
	if len(identifiers) > 0 {
		highest, _ = strconv.Atoi(identifiers[len(identifiers)-1])
	}
	identifier := formatCheckpointID(highest + 1)

	metadata := Metadata{
		Time:      time.Now(),
		Label:     label,
		Entries:   len(entries),
		Automatic: options.Automatic,
		Git:       gitState,
	}
	document, err := json.MarshalIndent(metadata.document(), "", "  ")
	if err != nil {
		return Checkpoint{}, false, fmt.Errorf(
			"cannot write the details of checkpoint %s: %w", identifier, err)
	}
	if err := state.WriteFileAtomic(
		store.snapshotPath(identifier, manifestSuffix),
		formatManifest(entries), 0o644); err != nil {
		return Checkpoint{}, false, fmt.Errorf("cannot write checkpoint %s: %w",
			identifier, err)
	}
	if err := state.WriteFileAtomic(
		store.snapshotPath(identifier, metadataSuffix),
		append(document, '\n'), 0o644); err != nil {
		return Checkpoint{}, false, fmt.Errorf(
			"cannot write the details of checkpoint %s: %w", identifier, err)
	}
	_ = backupCheckpointGitObjects(store.Project, store.GitBackupDir(), identifier, gitState)
	if err := store.SetHead(identifier); err != nil {
		return Checkpoint{}, false, err
	}
	if options.MaxAutomatic > 0 {
		store.pruneExcessAutomatic(options.MaxAutomatic, identifier)
	}
	return Checkpoint{
		ID: identifier, Metadata: metadata, Skipped: skipped}, true, nil
}

// Rename replaces the label of a checkpoint without changing its ID or contents.
// Giving an automatic checkpoint a label promotes it to a manual checkpoint so
// automatic retention will not remove it.
func (store *Store) Rename(wanted, label string) (string, error) {
	identifier, err := store.Resolve(wanted)
	if err != nil {
		return "", err
	}
	metadata, err := store.Metadata(identifier)
	if err != nil {
		return "", err
	}
	metadata.Label = label
	if label != "" {
		metadata.Automatic = false
	}
	document, err := json.MarshalIndent(metadata.document(), "", "  ")
	if err != nil {
		return "", fmt.Errorf(
			"cannot write the details of checkpoint %s: %w", identifier, err)
	}
	if err := state.WriteFileAtomic(
		store.snapshotPath(identifier, metadataSuffix),
		append(document, '\n'), 0o644); err != nil {
		return "", fmt.Errorf(
			"cannot write the details of checkpoint %s: %w", identifier, err)
	}
	return identifier, nil
}

// Remove leaves the objects of the checkpoint for `Prune`.
func (store *Store) Remove(wanted string) error {
	identifier, err := store.Resolve(wanted)
	if err != nil {
		return err
	}
	for _, suffix := range []string{manifestSuffix, metadataSuffix} {
		err := os.Remove(store.snapshotPath(identifier, suffix))
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("cannot remove checkpoint %s: %w",
				identifier, err)
		}
	}
	if head, ok := store.Head(); ok && head == identifier {
		return store.clearHead()
	}
	return nil
}
