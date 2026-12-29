package checkpoint

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"prison/internal/atomicfile"
)

const maximumTotalBytes = 2 * 1024 * 1024 * 1024

const maximumEntryCount = 100000

const maxScanWorkers = 8

const defaultProgressTickInterval = 200 * time.Millisecond

var scanEntryLimit = maximumEntryCount

type Progress struct {
	ScannedFiles int
	TotalBytes   int64
}

type scanProgress struct {
	onProgress     func(Progress)
	scannedFiles   atomic.Int64
	processedBytes atomic.Int64
	stopCh         chan struct{}
	doneCh         chan struct{}
	stopTicker     func()
	stopOnce       sync.Once
}

func startScanProgress(onProgress func(Progress)) *scanProgress {
	if onProgress == nil {
		return nil
	}
	ticker := time.NewTicker(defaultProgressTickInterval)
	return startScanProgressWithChannel(onProgress, ticker.C, ticker.Stop)
}

func startScanProgressWithChannel(
	onProgress func(Progress),
	ticks <-chan time.Time,
	stopTicker func(),
) *scanProgress {
	if onProgress == nil {
		if stopTicker != nil {
			stopTicker()
		}
		return nil
	}
	progress := &scanProgress{
		onProgress: onProgress,
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
		stopTicker: stopTicker,
	}
	go func() {
		defer close(progress.doneCh)
		if progress.stopTicker != nil {
			defer progress.stopTicker()
		}
		for {
			select {
			case <-progress.stopCh:
				return
			case _, ok := <-ticks:
				if !ok {
					return
				}
				select {
				case <-progress.stopCh:
					return
				default:
				}
				progress.onProgress(progress.snapshot())
			}
		}
	}()
	return progress
}

func (progress *scanProgress) snapshot() Progress {
	return Progress{
		ScannedFiles: int(progress.scannedFiles.Load()),
		TotalBytes:   progress.processedBytes.Load(),
	}
}

func (progress *scanProgress) stop() {
	if progress == nil {
		return
	}
	progress.stopOnce.Do(func() {
		close(progress.stopCh)
		<-progress.doneCh
	})
}

type Skipped struct {
	Path   string
	Reason string
}

type scanFileJob struct {
	relativePath  string
	reservedBytes int64
}

type scanWorkers struct {
	store         *Store
	project       *os.Root
	storeBlobs    bool
	shards        *objectShardCache
	progress      *scanProgress
	byteBudget    *atomic.Int64
	byteBudgetCap int64

	ctx    context.Context
	cancel context.CancelFunc
	jobs   chan scanFileJob
	group  sync.WaitGroup

	accepted atomic.Int64

	mutex        sync.Mutex
	entries      Manifest
	skipped      []Skipped
	cacheEntries []statCacheEntry
	firstErr     error
}

func newScanWorkers(
	store *Store,
	project *os.Root,
	storeBlobs bool,
	shards *objectShardCache,
	progress *scanProgress,
	byteBudget *atomic.Int64,
	byteBudgetCap int64,
) *scanWorkers {
	workerCount := min(max(runtime.GOMAXPROCS(0), 1), maxScanWorkers)
	ctx, cancel := context.WithCancel(context.Background())
	workers := &scanWorkers{
		store:         store,
		project:       project,
		storeBlobs:    storeBlobs,
		shards:        shards,
		progress:      progress,
		byteBudget:    byteBudget,
		byteBudgetCap: byteBudgetCap,
		ctx:           ctx,
		cancel:        cancel,
		jobs:          make(chan scanFileJob, workerCount*4),
	}
	workers.group.Add(workerCount)
	for range workerCount {
		go workers.run()
	}
	return workers
}

func (workers *scanWorkers) run() {
	defer workers.group.Done()
	for job := range workers.jobs {
		if workers.ctx.Err() != nil {
			return
		}
		workers.process(job)
	}
}

func (workers *scanWorkers) process(job scanFileJob) {
	options := blobReadOptions{
		ctx:           workers.ctx,
		shards:        workers.shards,
		byteBudget:    workers.byteBudget,
		byteBudgetCap: workers.byteBudgetCap,
		reservedBytes: job.reservedBytes,
	}
	if workers.progress != nil {
		options.progressBytes = &workers.progress.processedBytes
	}
	var (
		digest    string
		openInfo  fs.FileInfo
		cacheable bool
		skipped   bool
		err       error
	)
	if workers.storeBlobs {
		digest, openInfo, cacheable, skipped, err =
			workers.store.hashAndStoreRegularFileWithOptions(
				workers.project, job.relativePath, options)
	} else {
		digest, openInfo, cacheable, skipped, err = hashFileWithOptions(
			workers.project, job.relativePath, options)
	}
	if err != nil && !skipped {
		if !errors.Is(err, context.Canceled) || workers.ctx.Err() == nil {
			workers.fail(err)
		}
		return
	}
	if skipped {
		workers.mutex.Lock()
		workers.skipped = append(workers.skipped, Skipped{
			Path:   job.relativePath,
			Reason: err.Error(),
		})
		workers.mutex.Unlock()
		return
	}
	entry := Entry{
		Kind:   KindFile,
		Mode:   openInfo.Mode().Perm(),
		Digest: digest,
		Path:   job.relativePath,
	}
	var cacheEntry statCacheEntry
	hasCache := false
	if cacheable {
		cacheEntry, hasCache = makeStatCacheEntry(
			job.relativePath, openInfo, digest)
	}
	workers.accepted.Add(1)
	if workers.progress != nil {
		workers.progress.scannedFiles.Add(1)
	}
	workers.mutex.Lock()
	workers.entries = append(workers.entries, entry)
	if hasCache {
		workers.cacheEntries = append(workers.cacheEntries, cacheEntry)
	}
	workers.mutex.Unlock()
}

func (workers *scanWorkers) enqueue(job scanFileJob) error {
	if workers.ctx.Err() != nil {
		return workers.err()
	}
	select {
	case <-workers.ctx.Done():
		return workers.err()
	case workers.jobs <- job:
		return nil
	}
}

func (workers *scanWorkers) fail(err error) {
	workers.mutex.Lock()
	if workers.firstErr == nil {
		workers.firstErr = err
	}
	workers.mutex.Unlock()
	workers.cancel()
}

func (workers *scanWorkers) err() error {
	workers.mutex.Lock()
	defer workers.mutex.Unlock()
	return workers.firstErr
}

func (workers *scanWorkers) wait() error {
	close(workers.jobs)
	workers.group.Wait()
	workers.cancel()
	return workers.err()
}

func (workers *scanWorkers) abort() {
	workers.cancel()
	close(workers.jobs)
	workers.group.Wait()
}

type scanState struct {
	store            *Store
	project          *os.Root
	entries          Manifest
	skipped          []Skipped
	totalBytes       atomic.Int64
	storeBlobs       bool
	shards           *objectShardCache
	progress         *scanProgress
	workers          *scanWorkers
	prevCache        *statCache
	nextCacheEntries []statCacheEntry
	hadCacheMiss     bool
}

func (store *Store) Scan() (Manifest, []Skipped, error) {
	return store.scanWithProgress(false, nil)
}

func (store *Store) scanWithCallback(
	storeBlobs bool, onProgress func(Progress),
) (Manifest, []Skipped, error) {
	progress := startScanProgress(onProgress)
	defer progress.stop()
	return store.scanWithProgress(storeBlobs, progress)
}

func (store *Store) scanWithProgress(
	storeBlobs bool, progress *scanProgress,
) (Manifest, []Skipped, error) {
	project, err := store.openProject()
	if err != nil {
		return nil, nil, err
	}
	defer project.Close()

	scanStartNano := time.Now().UnixNano()
	prevCache := store.loadStatCache()
	var shards *objectShardCache
	if storeBlobs {
		shards = &objectShardCache{}
	}
	state := &scanState{
		store:      store,
		project:    project,
		entries:    Manifest{},
		storeBlobs: storeBlobs,
		shards:     shards,
		progress:   progress,
		prevCache:  prevCache,
	}
	defer func() {
		if state.workers != nil {
			state.workers.abort()
		}
	}()

	var gitStack gitIgnoreStack
	if store.UseGitignore {
		gitStack = gitIgnoreStack{rules: loadRootGitIgnoreRules(store.Project)}
	}
	walkErr := state.walk("", gitStack)
	workers := state.workers
	state.workers = nil
	if workers != nil {
		if walkErr != nil {
			workers.abort()
			return nil, nil, walkErr
		}
		if err := workers.wait(); err != nil {
			return nil, nil, err
		}
		if len(state.entries)+len(workers.entries) > scanEntryLimit {
			return nil, nil, tooManyEntriesError()
		}
		state.entries = append(state.entries, workers.entries...)
		state.skipped = append(state.skipped, workers.skipped...)
		state.nextCacheEntries = append(
			state.nextCacheEntries, workers.cacheEntries...)
	} else if walkErr != nil {
		return nil, nil, walkErr
	}
	if shards != nil && shards.wroteAny.Load() {
		objectsDir := filepath.Join(store.Dir, objectsDirectory)
		if err := atomicfile.CommitBatch(
			store.Dir, shards.dirtyDirectories(objectsDir)); err != nil {
			return nil, nil, fmt.Errorf("cannot sync the object store: %w", err)
		}
	}
	state.entries.sortByPath()
	slices.SortFunc(state.skipped, func(left, right Skipped) int {
		return cmp.Compare(left.Path, right.Path)
	})
	store.saveStatCache(
		prevCache, state.nextCacheEntries, scanStartNano, state.hadCacheMiss)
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
			if err := state.store.writeBlobBytesWithShards(
				digest, []byte(target), state.shards); err != nil {
				return err
			}
		}
		if state.progress != nil {
			state.progress.scannedFiles.Add(1)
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
	reservedBytes := information.Size()
	if state.totalBytes.Add(reservedBytes) > maximumTotalBytes {
		return treeTooLargeError()
	}

	digest, hit := state.prevCache.lookup(state.store, relativePath, information)
	if !hit {
		state.hadCacheMiss = true
		if state.entryCountExceeded() {
			return tooManyEntriesError()
		}
		if state.workers == nil {
			state.workers = newScanWorkers(
				state.store, state.project, state.storeBlobs, state.shards,
				state.progress, &state.totalBytes, maximumTotalBytes)
		}
		return state.workers.enqueue(scanFileJob{
			relativePath:  relativePath,
			reservedBytes: reservedBytes,
		})
	}
	if state.progress != nil {
		state.progress.scannedFiles.Add(1)
		state.progress.processedBytes.Add(reservedBytes)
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

func (state *scanState) entryCountExceeded() bool {
	count := len(state.entries)
	if state.workers != nil {
		count += int(state.workers.accepted.Load())
	}
	return count > scanEntryLimit
}

func treeTooLargeError() error {
	return fmt.Errorf("this tree is over %dGB. "+
		"Add paths to `[checkpoint] ignore` in prison.toml",
		maximumTotalBytes/(1024*1024*1024))
}

func tooManyEntriesError() error {
	return fmt.Errorf("this tree has over %d entries. "+
		"Add paths to `[checkpoint] ignore` in prison.toml",
		scanEntryLimit)
}

func (state *scanState) append(entry Entry) error {
	state.entries = append(state.entries, entry)
	if state.entryCountExceeded() {
		return tooManyEntriesError()
	}
	return nil
}

func (state *scanState) skip(relativePath, reason string) {
	state.skipped = append(state.skipped,
		Skipped{Path: relativePath, Reason: reason})
}

func sameStatIdentity(before, after fs.FileInfo) bool {
	if before == nil || after == nil {
		return false
	}
	if before.Mode().Perm() != after.Mode().Perm() ||
		before.Size() != after.Size() ||
		before.ModTime().UnixNano() != after.ModTime().UnixNano() {
		return false
	}
	beforeCtime, beforeDev, beforeIno, beforeOK := fileStatIdentity(before)
	afterCtime, afterDev, afterIno, afterOK := fileStatIdentity(after)
	if !beforeOK || !afterOK {
		return false
	}
	return beforeCtime == afterCtime &&
		beforeDev == afterDev &&
		beforeIno == afterIno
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
	lstatInfo, err := project.Lstat(relativePath)
	if err != nil {
		return nil, nil, err
	}
	if !lstatInfo.Mode().IsRegular() {
		return nil, nil, errors.New("not a regular file")
	}
	handle, err := project.OpenFile(
		relativePath, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	openInfo, err := handle.Stat()
	if err != nil {
		handle.Close()
		return nil, nil, err
	}
	if !openInfo.Mode().IsRegular() {
		handle.Close()
		return nil, nil, errors.New("not a regular file")
	}
	if !os.SameFile(lstatInfo, openInfo) {
		handle.Close()
		return nil, nil, errors.New("changed while opening")
	}
	return handle, openInfo, nil
}

func hashFile(project *os.Root, relativePath string) (string, error) {
	digest, _, _, _, err := hashFileWithOptions(
		project, relativePath, blobReadOptions{})
	return digest, err
}

func hashFileWithOptions(
	project *os.Root, relativePath string, options blobReadOptions,
) (
	digest string,
	openInfo fs.FileInfo,
	cacheable bool,
	skipped bool,
	err error,
) {
	handle, openInfo, err := openRegularFileInfo(project, relativePath)
	if err != nil {
		return "", nil, false, true, fmt.Errorf("cannot be read: %w", err)
	}
	defer handle.Close()

	reader := newScanReader(handle, options)
	if options.byteBudget != nil && openInfo.Size() > options.reservedBytes {
		extra := openInfo.Size() - options.reservedBytes
		if options.byteBudget.Add(extra) > options.byteBudgetCap {
			return "", nil, false, false, treeTooLargeError()
		}
		reader.reserved = openInfo.Size()
	}

	digestHash := sha256.New()
	if _, err := io.Copy(digestHash, reader); err != nil {
		if reader.fatalErr != nil {
			return "", nil, false, false, reader.fatalErr
		}
		return "", nil, false, true, fmt.Errorf("cannot be read: %w", err)
	}
	afterInfo, statErr := handle.Stat()
	cacheable = statErr == nil && sameStatIdentity(openInfo, afterInfo)
	return hex.EncodeToString(digestHash.Sum(nil)), openInfo, cacheable, false, nil
}
