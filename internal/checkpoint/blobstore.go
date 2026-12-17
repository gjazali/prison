package checkpoint

import (
	"bytes"
	"compress/zlib"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"prison/internal/state"
)

const (
	minCompressBlobBytes  = 128
	inMemoryBlobThreshold = 4 * 1024 * 1024
)

var compressedBlobMagic = []byte("PRISONZ1\x00")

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
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return fmt.Errorf("cannot create the object store: %w", err)
	}
	if err := state.WriteFileAtomic(destination, encodeBlobBytes(raw), 0o644); err != nil {
		return fmt.Errorf("cannot write to the object store: %w", err)
	}
	return nil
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
	if readErr != nil && !errors.Is(readErr, io.ErrUnexpectedEOF) && !errors.Is(readErr, io.EOF) {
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
