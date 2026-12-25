package checkpoint

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"syscall"
	"time"
)

const maximumTotalBytes = 2 * 1024 * 1024 * 1024

const maximumEntryCount = 100000

type Skipped struct {
	Path   string
	Reason string
}

type scanState struct {
	store            *Store
	project          *os.Root
	entries          Manifest
	skipped          []Skipped
	totalBytes       int64
	storeBlobs       bool
	prevCache        *statCache
	nextCacheEntries []statCacheEntry
	hadCacheMiss     bool
}

func (store *Store) Scan() (Manifest, []Skipped, error) {
	return store.scan(false)
}

func (store *Store) scan(storeBlobs bool) (Manifest, []Skipped, error) {
	project, err := store.openProject()
	if err != nil {
		return nil, nil, err
	}
	defer project.Close()

	scanStartNano := time.Now().UnixNano()
	prevCache := store.loadStatCache()
	state := &scanState{
		store:      store,
		project:    project,
		entries:    Manifest{},
		storeBlobs: storeBlobs,
		prevCache:  prevCache,
	}
	var gitStack gitIgnoreStack
	if store.UseGitignore {
		gitStack = gitIgnoreStack{rules: loadRootGitIgnoreRules(store.Project)}
	}
	if err := state.walk("", gitStack); err != nil {
		return nil, nil, err
	}
	state.entries.sortByPath()
	store.saveStatCache(prevCache, state.nextCacheEntries, scanStartNano, state.hadCacheMiss)
	return state.entries, state.skipped, nil
}

func (state *scanState) walk(relativeDirectory string, gitStack gitIgnoreStack) error {
	children, err := fs.ReadDir(state.project.FS(),
		cmp.Or(relativeDirectory, "."))
	if err != nil {
		if relativeDirectory == "" {
			return fmt.Errorf("cannot read the project directory %s: %w",
				state.store.Project, err)
		}
		state.skip(relativeDirectory, fmt.Sprintf("cannot be read: %v", err))
		return nil
	}
	if state.store.UseGitignore {
		gitStack = gitStack.withDirectory(state.project, relativeDirectory)
	}
	for _, child := range children {
		relativePath := child.Name()
		if relativeDirectory != "" {
			relativePath = relativeDirectory + "/" + child.Name()
		}
		isDirectory := child.IsDir()
		if state.store.Ignore.Matches(relativePath, isDirectory) {
			continue
		}
		if state.store.UseGitignore && gitStack.matches(relativePath, isDirectory) {
			continue
		}
		// A line break in a name will add a false line to the manifest.
		if strings.ContainsAny(child.Name(), "\n\r") {
			state.skip(relativePath, "the name has a line break")
			continue
		}
		if err := state.record(
			child, relativePath, isDirectory, gitStack); err != nil {
			return err
		}
	}
	return nil
}

func (state *scanState) record(
	child fs.DirEntry, relativePath string, isDirectory bool,
	gitStack gitIgnoreStack) error {
	if child.Type()&os.ModeSymlink != 0 {
		target, err := state.project.Readlink(relativePath)
		if err != nil {
			state.skip(relativePath, fmt.Sprintf("cannot be read: %v", err))
			return nil
		}
		sum := sha256.Sum256([]byte(target))
		digest := hex.EncodeToString(sum[:])
		if state.storeBlobs && !state.store.hasBlob(digest) {
			if err := state.store.writeBlobBytes(digest, []byte(target)); err != nil {
				return err
			}
		}
		return state.append(Entry{
			Kind:   KindLink,
			Digest: digest,
			Path:   relativePath,
		})
	}

	if isDirectory {
		if err := state.append(Entry{
			Kind: KindDirectory,
			Path: relativePath,
		}); err != nil {
			return err
		}
		return state.walk(relativePath, gitStack)
	}

	information, err := child.Info()
	if err != nil {
		state.skip(relativePath, fmt.Sprintf("cannot be read: %v", err))
		return nil
	}
	if !information.Mode().IsRegular() {
		state.skip(relativePath, "not a regular file")
		return nil
	}
	state.totalBytes += information.Size()
	if state.totalBytes > maximumTotalBytes {
		return fmt.Errorf("this tree is over %dGB. "+
			"Add paths to `[checkpoint] ignore` in prison.toml",
			maximumTotalBytes/(1024*1024*1024))
	}

	digest, hit := state.prevCache.lookup(state.store, relativePath, information)
	if !hit {
		state.hadCacheMiss = true
		if state.storeBlobs {
			var skipped bool
			digest, skipped, err = state.store.hashAndStoreRegularFile(state.project, relativePath)
			if skipped {
				state.skip(relativePath, err.Error())
				return nil
			}
			if err != nil {
				return err
			}
		} else {
			digest, err = hashFile(state.project, relativePath)
			if err != nil {
				state.skip(relativePath, fmt.Sprintf("cannot be read: %v", err))
				return nil
			}
		}
	}
	if cacheEntry, ok := makeStatCacheEntry(relativePath, information, digest); ok {
		state.nextCacheEntries = append(state.nextCacheEntries, cacheEntry)
	}
	return state.append(Entry{
		Kind:   KindFile,
		Mode:   information.Mode().Perm(),
		Digest: digest,
		Path:   relativePath,
	})
}

func (state *scanState) append(entry Entry) error {
	state.entries = append(state.entries, entry)
	if len(state.entries) > maximumEntryCount {
		return fmt.Errorf("this tree has over %d entries. "+
			"Add paths to `[checkpoint] ignore` in prison.toml",
			maximumEntryCount)
	}
	return nil
}

func (state *scanState) skip(relativePath, reason string) {
	state.skipped = append(state.skipped,
		Skipped{Path: relativePath, Reason: reason})
}

// openRegularFile does not block because the agent can replace a file with
// a FIFO.
func openRegularFile(project *os.Root, relativePath string) (*os.File, error) {
	handle, _, err := openRegularFileInfo(project, relativePath)
	return handle, err
}

func openRegularFileInfo(
	project *os.Root, relativePath string,
) (*os.File, fs.FileInfo, error) {
	handle, err := project.OpenFile(
		relativePath, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	information, err := handle.Stat()
	if err != nil {
		handle.Close()
		return nil, nil, err
	}
	if !information.Mode().IsRegular() {
		handle.Close()
		return nil, nil, errors.New("not a regular file")
	}
	return handle, information, nil
}

func hashFile(project *os.Root, relativePath string) (string, error) {
	handle, err := openRegularFile(project, relativePath)
	if err != nil {
		return "", err
	}
	defer handle.Close()
	digest := sha256.New()
	if _, err := io.Copy(digest, handle); err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}
