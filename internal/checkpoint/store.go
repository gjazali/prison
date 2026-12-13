package checkpoint

import (
	"bytes"
	"compress/zlib"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"prison/internal/state"
)

const (
	objectsDirectory      = "objects"
	snapshotsDirectory    = "snapshots"
	gitBackupDirectory    = "git"
	headFile              = "HEAD"
	manifestSuffix        = ".manifest"
	metadataSuffix        = ".meta"
	minCompressBlobBytes  = 128
	inMemoryBlobThreshold = 4 * 1024 * 1024
)

var compressedBlobMagic = []byte("PRISONZ1\x00")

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
	path := filepath.Join(store.Dir, "lock")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("cannot open %s: %w", path, err)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX); err != nil {
		file.Close()
		return nil, fmt.Errorf("cannot lock %s: %w", path, err)
	}
	return func() { file.Close() }, nil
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

func (store *Store) BlobPath(digest string) string {
	if len(digest) < 3 {
		return filepath.Join(store.Dir, objectsDirectory, digest)
	}
	return filepath.Join(
		store.Dir, objectsDirectory, digest[:2], digest[2:])
}

func (store *Store) hasBlob(digest string) bool {
	if digest == "" {
		return false
	}
	_, err := os.Lstat(store.BlobPath(digest))
	return err == nil
}

func (store *Store) Blob(digest string) ([]byte, error) {
	data, err := os.ReadFile(store.BlobPath(digest))
	if err != nil {
		return nil, fmt.Errorf("cannot read stored object %s: %w",
			digest, err)
	}
	decoded, err := decodeBlobBytes(data)
	if err != nil {
		return nil, fmt.Errorf("cannot decode stored object %s: %w",
			digest, err)
	}
	return decoded, nil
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

func (store *Store) pruneExcessAutomatic(maxAutomatic int, keepID string) {
	if maxAutomatic <= 0 {
		return
	}
	identifiers, err := store.identifiers()
	if err != nil {
		return
	}
	var autoIDs []string
	for _, id := range identifiers {
		meta, err := store.Metadata(id)
		if err == nil && meta.Automatic {
			autoIDs = append(autoIDs, id)
		}
	}
	if len(autoIDs) <= maxAutomatic {
		return
	}
	excess := len(autoIDs) - maxAutomatic
	removedAny := false
	for _, id := range autoIDs {
		if excess <= 0 {
			break
		}
		if id == keepID {
			continue
		}
		if err := store.Remove(id); err == nil {
			removedAny = true
			excess--
		}
	}
	if removedAny {
		_, _, _ = store.Prune()
	}
}

// storeEntryContent hashes the bytes it copies because the file can change
// after the scan.
func (store *Store) storeEntryContent(project *os.Root, entry *Entry) error {
	switch entry.Kind {
	case KindDirectory:
		return nil
	case KindLink:
		target, err := project.Readlink(entry.Path)
		if err != nil {
			return fmt.Errorf("cannot read the link %s: %w", entry.Path, err)
		}
		raw := []byte(target)
		sum := sha256.Sum256(raw)
		digest := hex.EncodeToString(sum[:])
		if !store.hasBlob(digest) {
			if err := store.writeBlobBytes(digest, raw); err != nil {
				return err
			}
		}
		entry.Digest = digest
		return nil
	default:
		digest, skipped, err := store.hashAndStoreRegularFile(project, entry.Path)
		if err != nil {
			if skipped {
				return fmt.Errorf("cannot read %s: %w", entry.Path, err)
			}
			return err
		}
		entry.Digest = digest
		return nil
	}
}

func (store *Store) hashAndStoreRegularFile(
	project *os.Root, relativePath string,
) (digest string, skipped bool, err error) {
	source, err := openRegularFile(project, relativePath)
	if err != nil {
		return "", true, fmt.Errorf("cannot be read: %w", err)
	}
	defer source.Close()

	head, err := io.ReadAll(io.LimitReader(source, inMemoryBlobThreshold+1))
	if err != nil {
		return "", true, fmt.Errorf("cannot be read: %w", err)
	}
	if len(head) <= inMemoryBlobThreshold {
		sum := sha256.Sum256(head)
		digest = hex.EncodeToString(sum[:])
		if !store.hasBlob(digest) {
			if err := store.writeBlobBytes(digest, head); err != nil {
				return "", false, err
			}
		}
		return digest, false, nil
	}

	hash := sha256.New()
	_, _ = hash.Write(head)
	if _, err := io.Copy(hash, source); err != nil {
		return "", true, fmt.Errorf("cannot be read: %w", err)
	}
	digest = hex.EncodeToString(hash.Sum(nil))
	if store.hasBlob(digest) {
		return digest, false, nil
	}
	if _, err := source.Seek(0, io.SeekStart); err != nil {
		return "", true, fmt.Errorf("cannot be read: %w", err)
	}
	writtenDigest, err := store.writeObject(source)
	if err != nil {
		return "", false, err
	}
	return writtenDigest, false, nil
}

func encodeBlobBytes(raw []byte) []byte {
	mustWrap := bytes.HasPrefix(raw, compressedBlobMagic)
	if !mustWrap && len(raw) < minCompressBlobBytes {
		return raw
	}
	var buf bytes.Buffer
	buf.Write(compressedBlobMagic)
	zw := zlib.NewWriter(&buf)
	if _, err := zw.Write(raw); err != nil {
		_ = zw.Close()
		if !mustWrap {
			return raw
		}
	}
	if err := zw.Close(); err != nil && !mustWrap {
		return raw
	}
	if mustWrap || buf.Len() < len(raw) {
		return buf.Bytes()
	}
	return raw
}

func decodeBlobBytes(stored []byte) ([]byte, error) {
	if !bytes.HasPrefix(stored, compressedBlobMagic) {
		return stored, nil
	}
	zr, err := zlib.NewReader(bytes.NewReader(stored[len(compressedBlobMagic):]))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	return io.ReadAll(zr)
}

func (store *Store) writeBlobBytes(digest string, raw []byte) error {
	destination := store.BlobPath(digest)
	if _, err := os.Lstat(destination); err == nil {
		return nil
	}
	encoded := encodeBlobBytes(raw)
	temporary, err := os.CreateTemp(
		filepath.Join(store.Dir, objectsDirectory), "partial-*")
	if err != nil {
		return fmt.Errorf("cannot write to the object store: %w", err)
	}
	defer os.Remove(temporary.Name())
	_, err = temporary.Write(encoded)
	if err == nil {
		err = temporary.Sync()
	}
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("cannot write to the object store: %w", err)
	}
	return finalizeTemporaryBlob(temporary.Name(), destination)
}

func (store *Store) writeObject(content io.Reader) (string, error) {
	temporary, err := os.CreateTemp(
		filepath.Join(store.Dir, objectsDirectory), "partial-*")
	if err != nil {
		return "", fmt.Errorf("cannot write to the object store: %w", err)
	}
	defer os.Remove(temporary.Name())

	prefix := make([]byte, len(compressedBlobMagic))
	prefixLen, readErr := io.ReadFull(content, prefix)
	if readErr != nil && readErr != io.ErrUnexpectedEOF && readErr != io.EOF {
		temporary.Close()
		return "", fmt.Errorf("cannot write to the object store: %w", readErr)
	}
	prefix = prefix[:prefixLen]
	fullReader := io.MultiReader(bytes.NewReader(prefix), content)

	hash := sha256.New()
	if bytes.Equal(prefix, compressedBlobMagic) {
		if _, err := temporary.Write(compressedBlobMagic); err != nil {
			temporary.Close()
			return "", fmt.Errorf("cannot write to the object store: %w", err)
		}
		zw := zlib.NewWriter(temporary)
		_, err = io.Copy(io.MultiWriter(zw, hash), fullReader)
		if closeErr := zw.Close(); err == nil {
			err = closeErr
		}
	} else {
		_, err = io.Copy(io.MultiWriter(temporary, hash), fullReader)
	}
	if err == nil {
		err = temporary.Sync()
	}
	if closeErr := temporary.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", fmt.Errorf("cannot write to the object store: %w", err)
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	destination := store.BlobPath(digest)
	if _, err := os.Lstat(destination); err == nil {
		return digest, nil
	}
	if err := finalizeTemporaryBlob(temporary.Name(), destination); err != nil {
		return "", err
	}
	return digest, nil
}

func finalizeTemporaryBlob(temporaryPath, destination string) error {
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return fmt.Errorf("cannot create the object store: %w", err)
	}
	if err := os.Chmod(temporaryPath, 0o644); err != nil {
		return fmt.Errorf("cannot write to the object store: %w", err)
	}
	if err := os.Rename(temporaryPath, destination); err != nil {
		return fmt.Errorf("cannot write to the object store: %w", err)
	}
	return nil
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

// Prune returns the count of removed objects and the bytes freed. It also
// removes leftover `partial-*` files because no manifest references them.
func (store *Store) Prune() (int, int64, error) {
	return store.prune(false)
}

// CheckPrune reports how many unreferenced objects and bytes `Prune` would
// remove without modifying the store.
func (store *Store) CheckPrune() (int, int64, error) {
	return store.prune(true)
}

func (store *Store) prune(dryRun bool) (int, int64, error) {
	identifiers, err := store.identifiers()
	if err != nil {
		return 0, 0, err
	}
	referenced := map[string]bool{}
	activeIDs := make(map[string]bool, len(identifiers))
	for _, identifier := range identifiers {
		activeIDs[identifier] = true
		manifest, err := store.Manifest(identifier)
		if err != nil {
			return 0, 0, err
		}
		for _, entry := range manifest {
			if entry.Digest != "" {
				referenced[entry.Digest] = true
			}
		}
	}
	pruneBackedUpGitObjects(store.GitBackupDir(), activeIDs, dryRun)

	root := filepath.Join(store.Dir, objectsDirectory)
	shards, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, 0, nil
		}
		return 0, 0, fmt.Errorf("cannot read the object store: %w", err)
	}
	removed := 0
	var freed int64
	for _, shard := range shards {
		if !shard.IsDir() {
			if !dryRun {
				os.Remove(filepath.Join(root, shard.Name()))
			}
			continue
		}
		objects, err := os.ReadDir(filepath.Join(root, shard.Name()))
		if err != nil {
			return 0, 0, fmt.Errorf("cannot read the object store: %w", err)
		}
		for _, object := range objects {
			if referenced[shard.Name()+object.Name()] {
				continue
			}
			path := filepath.Join(root, shard.Name(), object.Name())
			information, err := object.Info()
			if err != nil {
				continue
			}
			if !dryRun {
				if err := os.Remove(path); err != nil {
					continue
				}
			}
			removed++
			freed += information.Size()
		}
	}
	return removed, freed, nil
}
