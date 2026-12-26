package vmdriver

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"

	"prison/internal/isolator/vmstore"
)

// UnpackEmbeddedKernel unpacks `archiveName` from `kernelFS` into the target
// returned by `targetPath(digestHex)` when the target does not exist yet.
// It returns `("", false, nil)` when `kernelFS` is nil or the archive is absent
// or empty.
func UnpackEmbeddedKernel(
	kernelFS fs.FS,
	archiveName string,
	targetPath func(digestHex string) (string, error),
	dirMode, fileMode os.FileMode,
) (string, bool, error) {
	if kernelFS == nil {
		return "", false, nil
	}
	compressed, err := fs.ReadFile(kernelFS, archiveName)
	if errors.Is(err, fs.ErrNotExist) || len(compressed) == 0 {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("cannot read the embedded kernel: %w", err)
	}
	sum := sha256.Sum256(compressed)
	digest := hex.EncodeToString(sum[:])
	target, err := targetPath(digest)
	if err != nil {
		return "", false, err
	}
	if PathExists(target) {
		return target, true, nil
	}
	if err := vmstore.UnpackGzip(bytes.NewReader(compressed), target, dirMode, fileMode); err != nil {
		return "", false, fmt.Errorf("cannot unpack the kernel: %w", err)
	}
	return target, true, nil
}
