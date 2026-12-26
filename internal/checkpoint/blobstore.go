package checkpoint

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"prison/internal/atomicfile"
)

const (
	minCompressBlobBytes      = 128
	streamCompressSampleBytes = 64 * 1024
	inMemoryBlobThreshold     = 4 * 1024 * 1024
)

var compressedBlobMagic = []byte("PRISONZ1\x00")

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
	reader io.Reader
	closer io.Closer
	file   *os.File
}

func (reader *blobReader) Read(buffer []byte) (int, error) {
	return reader.reader.Read(buffer)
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
		return &blobReader{reader: zr, closer: zr, file: file}, nil
	}
	return &blobReader{
		reader: io.MultiReader(bytes.NewReader(header[:count]), file),
		file:   file,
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
	if err := reader.Close(); err != nil {
		return formatEntryBlobError(path, err)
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

func (store *Store) hashAndStoreRegularFile(
	project *os.Root, relativePath string,
) (digest string, skipped bool, err error) {
	source, information, err := openRegularFileInfo(project, relativePath)
	if err != nil {
		return "", true, fmt.Errorf("cannot be read: %w", err)
	}
	defer source.Close()

	if information.Size() > inMemoryBlobThreshold {
		return store.streamRegularFile(nil, source)
	}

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
	return store.streamRegularFile(head, source)
}

func (store *Store) streamRegularFile(
	prefix []byte, source io.Reader,
) (string, bool, error) {
	tracker := &readRecorder{reader: source}
	var stream io.Reader = tracker
	if len(prefix) > 0 {
		stream = io.MultiReader(bytes.NewReader(prefix), tracker)
	}
	digest, err := store.writeObject(stream)
	if err != nil {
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
	var buffer bytes.Buffer
	buffer.Write(compressedBlobMagic)
	zw := zlib.NewWriter(&buffer)
	if _, err := zw.Write(raw); err != nil {
		_ = zw.Close()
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
	zw := zlib.NewWriter(&compressed)
	if _, err := zw.Write(sample); err != nil {
		_ = zw.Close()
		return false
	}
	if err := zw.Close(); err != nil {
		return false
	}
	return len(compressedBlobMagic)+int(compressed) < len(sample)
}

func (store *Store) writeBlobBytes(digest string, raw []byte) error {
	destination, err := store.BlobPath(digest)
	if err != nil {
		return fmt.Errorf("cannot write to the object store: %w", err)
	}
	if _, err := os.Lstat(destination); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return fmt.Errorf("cannot create the object store: %w", err)
	}
	encoded, err := encodeBlobBytes(raw)
	if err != nil {
		return fmt.Errorf("cannot encode stored object %s: %w", digest, err)
	}
	if err := atomicfile.Write(destination, encoded, 0o644); err != nil {
		return fmt.Errorf("cannot write to the object store: %w", err)
	}
	return nil
}

func (store *Store) writeObject(content io.Reader) (string, error) {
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
	objectsDir := filepath.Join(store.Dir, objectsDirectory)
	err := atomicfile.WriteStaged(objectsDir, "partial-*", 0o644,
		func(temporary *os.File) (string, error) {
			hash := sha256.New()
			if compress {
				buffered := bufio.NewWriterSize(temporary, 64*1024)
				if _, err := buffered.Write(compressedBlobMagic); err != nil {
					return "", err
				}
				zw := zlib.NewWriter(buffered)
				_, copyErr := io.Copy(io.MultiWriter(zw, hash), fullReader)
				closeErr := zw.Close()
				if copyErr != nil {
					return "", copyErr
				}
				if closeErr != nil {
					return "", closeErr
				}
				if err := buffered.Flush(); err != nil {
					return "", err
				}
			} else {
				if _, err := io.Copy(
					io.MultiWriter(temporary, hash), fullReader); err != nil {
					return "", err
				}
			}
			digest = hex.EncodeToString(hash.Sum(nil))
			if store.hasBlob(digest) {
				return "", nil
			}
			destination, err := store.BlobPath(digest)
			if err != nil {
				return "", err
			}
			parent := filepath.Dir(destination)
			if err := os.MkdirAll(parent, 0o755); err != nil {
				createDirErr = err
				return "", err
			}
			return destination, nil
		})
	if createDirErr != nil {
		return "", fmt.Errorf("cannot create the object store: %w",
			createDirErr)
	}
	if err != nil {
		return "", fmt.Errorf("cannot write to the object store: %w", err)
	}
	return digest, nil
}
