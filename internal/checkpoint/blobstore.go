package checkpoint

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"prison/internal/atomicfile"
)

const (
	minCompressBlobBytes      = 128
	streamCompressSampleBytes = 64 * 1024
	inMemoryBlobThreshold     = 4 * 1024 * 1024
)

var compressedBlobMagic = []byte("PRISONZ1\x00")

var zlibWriterPool = sync.Pool{
	New: func() any {
		return zlib.NewWriter(io.Discard)
	},
}

func borrowZlibWriter(destination io.Writer) *zlib.Writer {
	writer := zlibWriterPool.Get().(*zlib.Writer)
	writer.Reset(destination)
	return writer
}

func releaseZlibWriter(writer *zlib.Writer) {
	writer.Reset(io.Discard)
	zlibWriterPool.Put(writer)
}

type objectShardCache struct {
	created  [256]atomic.Bool
	written  [256]atomic.Bool
	wroteAny atomic.Bool
}

func (cache *objectShardCache) ensure(directory, digest string) error {
	if cache == nil {
		return os.MkdirAll(directory, 0o755)
	}
	index, ok := objectShardIndex(digest)
	if ok && cache.created[index].Load() {
		return nil
	}
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return err
	}
	if ok {
		cache.created[index].Store(true)
	}
	return nil
}

func (cache *objectShardCache) markWritten(digest string) {
	if cache == nil {
		return
	}
	if index, ok := objectShardIndex(digest); ok {
		cache.written[index].Store(true)
	}
	cache.wroteAny.Store(true)
}

func (cache *objectShardCache) dirtyDirectories(objectsDir string) []string {
	if cache == nil || !cache.wroteAny.Load() {
		return nil
	}
	directories := make([]string, 0, 16)
	for index := range cache.written {
		if cache.written[index].Load() {
			shard := fmt.Sprintf("%02x", index)
			directories = append(directories, filepath.Join(objectsDir, shard))
		}
	}
	directories = append(directories, objectsDir)
	return directories
}

func objectShardIndex(digest string) (int, bool) {
	if len(digest) < 2 {
		return 0, false
	}
	high, highOK := hexNibble(digest[0])
	low, lowOK := hexNibble(digest[1])
	if !highOK || !lowOK {
		return 0, false
	}
	return int(high<<4 | low), true
}

func hexNibble(character byte) (byte, bool) {
	switch {
	case character >= '0' && character <= '9':
		return character - '0', true
	case character >= 'a' && character <= 'f':
		return character - 'a' + 10, true
	default:
		return 0, false
	}
}

func isValidBlobDigest(digest string) bool {
	if len(digest) != 64 {
		return false
	}
	for index := range len(digest) {
		c := digest[index]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func (store *Store) BlobPath(digest string) (string, error) {
	if !isValidBlobDigest(digest) {
		return "", fmt.Errorf("blob digest %q is not valid", digest)
	}
	return filepath.Join(
		store.Dir, objectsDirectory, digest[:2], digest[2:]), nil
}

func (store *Store) hasBlob(digest string) bool {
	path, err := store.BlobPath(digest)
	if err != nil {
		return false
	}
	_, err = os.Lstat(path)
	return err == nil
}

type blobReader struct {
	reader         io.Reader
	closer         io.Closer
	file           *os.File
	hash           hash.Hash
	expectedDigest string
	verified       bool
}

func (reader *blobReader) Read(buffer []byte) (int, error) {
	count, err := reader.reader.Read(buffer)
	if count > 0 {
		_, _ = reader.hash.Write(buffer[:count])
	}
	if errors.Is(err, io.EOF) && !reader.verified {
		reader.verified = true
		actual := hex.EncodeToString(reader.hash.Sum(nil))
		if actual != reader.expectedDigest {
			return count, fmt.Errorf(
				"stored object %s is corrupt (digest mismatch)",
				reader.expectedDigest)
		}
	}
	return count, err
}

func (reader *blobReader) Close() error {
	var closeErr error
	if reader.closer != nil {
		closeErr = reader.closer.Close()
	}
	return errors.Join(closeErr, reader.file.Close())
}

func (store *Store) OpenBlobReader(digest string) (io.ReadCloser, error) {
	if digest == "" {
		return nil, fmt.Errorf("cannot read stored object: %w", os.ErrNotExist)
	}
	path, err := store.BlobPath(digest)
	if err != nil {
		return nil, fmt.Errorf("cannot read stored object %s: %w",
			digest, err)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read stored object %s: %w",
			digest, err)
	}
	header := make([]byte, len(compressedBlobMagic))
	count, err := io.ReadFull(file, header)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) &&
		!errors.Is(err, io.EOF) {
		_ = file.Close()
		return nil, fmt.Errorf("cannot read stored object %s: %w",
			digest, err)
	}
	if count == len(compressedBlobMagic) &&
		bytes.Equal(header, compressedBlobMagic) {
		zr, err := zlib.NewReader(file)
		if err != nil {
			_ = file.Close()
			return nil, fmt.Errorf("cannot decode stored object %s: %w",
				digest, err)
		}
		return &blobReader{
			reader:         zr,
			closer:         zr,
			file:           file,
			hash:           sha256.New(),
			expectedDigest: digest,
		}, nil
	}
	return &blobReader{
		reader:         io.MultiReader(bytes.NewReader(header[:count]), file),
		file:           file,
		hash:           sha256.New(),
		expectedDigest: digest,
	}, nil
}

func (store *Store) Blob(digest string) ([]byte, error) {
	reader, err := store.OpenBlobReader(digest)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(reader)
	closeErr := reader.Close()
	if err != nil {
		return nil, fmt.Errorf("cannot decode stored object %s: %w",
			digest, err)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("cannot decode stored object %s: %w",
			digest, closeErr)
	}
	return data, nil
}

func (store *Store) readStoredEntry(path, digest string) ([]byte, error) {
	data, err := store.Blob(digest)
	if err != nil {
		return nil, formatEntryBlobError(path, err)
	}
	return data, nil
}

func (store *Store) checkEntryBlob(path, digest string) error {
	reader, err := store.OpenBlobReader(digest)
	if err != nil {
		return formatEntryBlobError(path, err)
	}
	_, copyErr := io.Copy(io.Discard, reader)
	closeErr := reader.Close()
	if copyErr != nil {
		return formatEntryBlobError(path, copyErr)
	}
	if closeErr != nil {
		return formatEntryBlobError(path, closeErr)
	}
	return nil
}

func formatEntryBlobError(path string, err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("the stored contents of %s are missing", path)
	}
	return fmt.Errorf("cannot read the stored contents of %s: %w", path, err)
}

type readRecorder struct {
	reader io.Reader
	err    error
}

func (recorder *readRecorder) Read(buffer []byte) (int, error) {
	count, err := recorder.reader.Read(buffer)
	if err != nil && !errors.Is(err, io.EOF) && recorder.err == nil {
		recorder.err = err
	}
	return count, err
}

type blobReadOptions struct {
	ctx           context.Context
	shards        *objectShardCache
	byteBudget    *atomic.Int64
	byteBudgetCap int64
	reservedBytes int64
	progressBytes *atomic.Int64
}

type scanReader struct {
	ctx           context.Context
	reader        io.Reader
	budget        *atomic.Int64
	budgetCap     int64
	reserved      int64
	bytesRead     int64
	progressBytes *atomic.Int64
	fatalErr      error
}

func newScanReader(source io.Reader, options blobReadOptions) *scanReader {
	return &scanReader{
		ctx:           options.ctx,
		reader:        source,
		budget:        options.byteBudget,
		budgetCap:     options.byteBudgetCap,
		reserved:      options.reservedBytes,
		progressBytes: options.progressBytes,
	}
}

func (reader *scanReader) Read(buffer []byte) (int, error) {
	if reader.ctx != nil {
		if err := reader.ctx.Err(); err != nil {
			reader.fatalErr = err
			return 0, err
		}
	}
	count, err := reader.reader.Read(buffer)
	if count > 0 {
		if reader.progressBytes != nil {
			reader.progressBytes.Add(int64(count))
		}
		if reader.budget != nil {
			previous := reader.bytesRead
			reader.bytesRead += int64(count)
			if reader.bytesRead > reader.reserved {
				extra := reader.bytesRead - max(previous, reader.reserved)
				if reader.budget.Add(extra) > reader.budgetCap {
					reader.fatalErr = treeTooLargeError()
					return 0, reader.fatalErr
				}
			}
		}
	}
	return count, err
}

func readBoundedPrefix(
	reader io.Reader, sizeHint, limit int64,
) ([]byte, error) {
	capacity := int64(512)
	if sizeHint > 0 {
		capacity = min(sizeHint+1, limit)
	}
	buffer := make([]byte, 0, capacity)
	for int64(len(buffer)) < limit {
		if len(buffer) == cap(buffer) {
			nextCap := min(int64(cap(buffer))*2, limit)
			grown := make([]byte, len(buffer), nextCap)
			copy(grown, buffer)
			buffer = grown
		}
		remaining := int(min(
			int64(cap(buffer)-len(buffer)), limit-int64(len(buffer))))
		count, err := reader.Read(buffer[len(buffer) : len(buffer)+remaining])
		buffer = buffer[:len(buffer)+count]
		if errors.Is(err, io.EOF) {
			return buffer, nil
		}
		if err != nil {
			return nil, err
		}
	}
	return buffer, nil
}

func (store *Store) hashAndStoreRegularFile(
	project *os.Root, relativePath string,
) (digest string, skipped bool, err error) {
	digest, _, _, skipped, err = store.hashAndStoreRegularFileWithOptions(
		project, relativePath, blobReadOptions{})
	return digest, skipped, err
}

func (store *Store) hashAndStoreRegularFileWithOptions(
	project *os.Root, relativePath string, options blobReadOptions,
) (
	digest string,
	openInfo fs.FileInfo,
	cacheable bool,
	skipped bool,
	err error,
) {
	source, openInfo, err := openRegularFileInfo(project, relativePath)
	if err != nil {
		return "", nil, false, true, fmt.Errorf("cannot be read: %w", err)
	}
	defer source.Close()

	reader := newScanReader(source, options)
	if options.byteBudget != nil && openInfo.Size() > options.reservedBytes {
		extra := openInfo.Size() - options.reservedBytes
		if options.byteBudget.Add(extra) > options.byteBudgetCap {
			return "", nil, false, false, treeTooLargeError()
		}
		reader.reserved = openInfo.Size()
	}

	if openInfo.Size() > inMemoryBlobThreshold {
		digest, skipped, err = store.streamRegularFileWithOptions(
			nil, reader, options.shards)
		if err != nil {
			return "", nil, false, skipped, err
		}
		afterInfo, statErr := source.Stat()
		cacheable = statErr == nil && sameStatIdentity(openInfo, afterInfo)
		return digest, openInfo, cacheable, false, nil
	}

	head, err := readBoundedPrefix(
		reader, openInfo.Size(), inMemoryBlobThreshold+1)
	if err != nil {
		if reader.fatalErr != nil {
			return "", nil, false, false, reader.fatalErr
		}
		return "", nil, false, true, fmt.Errorf("cannot be read: %w", err)
	}
	if len(head) <= inMemoryBlobThreshold {
		afterInfo, statErr := source.Stat()
		cacheable = statErr == nil && sameStatIdentity(openInfo, afterInfo)
		sum := sha256.Sum256(head)
		digest = hex.EncodeToString(sum[:])
		if options.ctx != nil {
			if ctxErr := options.ctx.Err(); ctxErr != nil {
				return "", nil, false, false, ctxErr
			}
		}
		if !store.hasBlob(digest) {
			if err := store.writeBlobBytesWithShards(
				digest, head, options.shards); err != nil {
				return "", nil, false, false, err
			}
		}
		return digest, openInfo, cacheable, false, nil
	}
	digest, skipped, err = store.streamRegularFileWithOptions(
		head, reader, options.shards)
	if err != nil {
		return "", nil, false, skipped, err
	}
	afterInfo, statErr := source.Stat()
	cacheable = statErr == nil && sameStatIdentity(openInfo, afterInfo)
	return digest, openInfo, cacheable, false, nil
}

func (store *Store) streamRegularFile(
	prefix []byte, source io.Reader,
) (string, bool, error) {
	return store.streamRegularFileWithOptions(
		prefix, newScanReader(source, blobReadOptions{}), nil)
}

func (store *Store) streamRegularFileWithOptions(
	prefix []byte, source *scanReader, shards *objectShardCache,
) (string, bool, error) {
	tracker := &readRecorder{reader: source}
	var stream io.Reader = tracker
	if len(prefix) > 0 {
		stream = io.MultiReader(bytes.NewReader(prefix), tracker)
	}
	digest, err := store.writeObjectWithShards(stream, shards)
	if err != nil {
		if source.fatalErr != nil {
			return "", false, source.fatalErr
		}
		if tracker.err != nil {
			return "", true, fmt.Errorf("cannot be read: %w", tracker.err)
		}
		return "", false, err
	}
	return digest, false, nil
}

func encodeBlobBytes(raw []byte) ([]byte, error) {
	mustWrap := bytes.HasPrefix(raw, compressedBlobMagic)
	if !mustWrap && len(raw) < minCompressBlobBytes {
		return raw, nil
	}
	if !mustWrap && len(raw) > streamCompressSampleBytes &&
		!shouldCompressStream(raw[:streamCompressSampleBytes]) {
		return raw, nil
	}
	var buffer bytes.Buffer
	buffer.Write(compressedBlobMagic)
	zw := borrowZlibWriter(&buffer)
	defer releaseZlibWriter(zw)
	if _, err := zw.Write(raw); err != nil {
		if !mustWrap {
			return raw, nil
		}
		return nil, err
	}
	if err := zw.Close(); err != nil {
		if !mustWrap {
			return raw, nil
		}
		return nil, err
	}
	if mustWrap || buffer.Len() < len(raw) {
		return buffer.Bytes(), nil
	}
	return raw, nil
}

type byteCounter int

func (counter *byteCounter) Write(data []byte) (int, error) {
	*counter += byteCounter(len(data))
	return len(data), nil
}

func shouldCompressStream(sample []byte) bool {
	if bytes.HasPrefix(sample, compressedBlobMagic) {
		return true
	}
	if len(sample) < minCompressBlobBytes {
		return false
	}
	var compressed byteCounter
	zw := borrowZlibWriter(&compressed)
	defer releaseZlibWriter(zw)
	if _, err := zw.Write(sample); err != nil {
		return false
	}
	if err := zw.Close(); err != nil {
		return false
	}
	return len(compressedBlobMagic)+int(compressed) < len(sample)
}

func (store *Store) writeBlobBytes(digest string, raw []byte) error {
	return store.writeBlobBytesWithShards(digest, raw, nil)
}

func (store *Store) writeBlobBytesWithShards(
	digest string, raw []byte, shards *objectShardCache,
) error {
	destination, err := store.BlobPath(digest)
	if err != nil {
		return fmt.Errorf("cannot write to the object store: %w", err)
	}
	if _, err := os.Lstat(destination); err == nil {
		return nil
	}
	if err := shards.ensure(filepath.Dir(destination), digest); err != nil {
		return fmt.Errorf("cannot create the object store: %w", err)
	}
	encoded, err := encodeBlobBytes(raw)
	if err != nil {
		return fmt.Errorf("cannot encode stored object %s: %w", digest, err)
	}
	if err := atomicfile.WriteWithoutBarrier(
		destination, encoded, 0o644); err != nil {
		return fmt.Errorf("cannot write to the object store: %w", err)
	}
	shards.markWritten(digest)
	return nil
}

func (store *Store) writeObject(content io.Reader) (string, error) {
	return store.writeObjectWithShards(content, nil)
}

func copyCompressedBlob(
	temporary *os.File, digestHash io.Writer, source io.Reader,
) error {
	buffered := bufio.NewWriterSize(temporary, 64*1024)
	if _, err := buffered.Write(compressedBlobMagic); err != nil {
		return err
	}
	zw := borrowZlibWriter(buffered)
	defer releaseZlibWriter(zw)
	if _, err := io.Copy(io.MultiWriter(zw, digestHash), source); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	return buffered.Flush()
}

func (store *Store) writeObjectWithShards(
	content io.Reader, shards *objectShardCache,
) (string, error) {
	sample := make([]byte, streamCompressSampleBytes)
	sampleLen, readErr := io.ReadFull(content, sample)
	if readErr != nil && !errors.Is(readErr, io.ErrUnexpectedEOF) &&
		!errors.Is(readErr, io.EOF) {
		return "", fmt.Errorf("cannot write to the object store: %w", readErr)
	}
	sample = sample[:sampleLen]
	compress := shouldCompressStream(sample)
	fullReader := io.MultiReader(bytes.NewReader(sample), content)

	var digest string
	var createDirErr error
	committed := false
	objectsDir := filepath.Join(store.Dir, objectsDirectory)
	err := atomicfile.WriteStagedWithoutBarrier(objectsDir, "partial-*", 0o644,
		func(temporary *os.File) (string, error) {
			digestHash := sha256.New()
			if compress {
				if err := copyCompressedBlob(
					temporary, digestHash, fullReader); err != nil {
					return "", err
				}
			} else {
				if _, err := io.Copy(
					io.MultiWriter(temporary, digestHash),
					fullReader); err != nil {
					return "", err
				}
			}
			digest = hex.EncodeToString(digestHash.Sum(nil))
			if store.hasBlob(digest) {
				return "", nil
			}
			destination, err := store.BlobPath(digest)
			if err != nil {
				return "", err
			}
			parent := filepath.Dir(destination)
			if err := shards.ensure(parent, digest); err != nil {
				createDirErr = err
				return "", err
			}
			committed = true
			return destination, nil
		})
	if createDirErr != nil {
		return "", fmt.Errorf("cannot create the object store: %w",
			createDirErr)
	}
	if err != nil {
		return "", fmt.Errorf("cannot write to the object store: %w", err)
	}
	if committed {
		shards.markWritten(digest)
	}
	return digest, nil
}
