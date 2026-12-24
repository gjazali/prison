// Package gitfetch provides shallow git cloning, file copying, and atomic
// staged directory swaps shared by plugin and ecosystem installers.
package gitfetch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// CloneShallow clones `url` at depth 1 into `destination`. A non-empty `ref`
// selects that branch or tag.
func CloneShallow(ctx context.Context, url, ref, destination string) error {
	if _, err := exec.LookPath("git"); err != nil {
		return errors.New("git is not installed")
	}
	arguments := []string{"clone", "--depth", "1", "--quiet"}
	if ref != "" {
		arguments = append(arguments, "--branch", ref)
	}
	arguments = append(arguments, "--", url, destination)
	command := exec.CommandContext(ctx, "git", arguments...)
	output, err := command.CombinedOutput()
	if err != nil {
		detail := strings.TrimSpace(string(output))
		if detail != "" {
			return fmt.Errorf("cannot clone %s: %w: %s", url, err, detail)
		}
		return fmt.Errorf("cannot clone %s: %w", url, err)
	}
	return nil
}

// SwapDirectory populates a temporary sibling directory and swaps it into
// `destination`. If the swap fails, it restores the previous directory and
// joins any rollback error.
func SwapDirectory(
	destination string,
	parentMode os.FileMode,
	stagePattern string,
	populate func(staged string) error,
) error {
	destination = filepath.Clean(destination)
	parent := filepath.Dir(destination)
	if err := os.MkdirAll(parent, parentMode); err != nil {
		return fmt.Errorf("cannot create %s: %w", parent, err)
	}
	staging, err := os.MkdirTemp(parent, stagePattern)
	if err != nil {
		return fmt.Errorf("cannot create a staging directory in %s: %w",
			parent, err)
	}
	defer os.RemoveAll(staging)

	staged := filepath.Join(staging, "new")
	if err := os.Mkdir(staged, 0o755); err != nil {
		return fmt.Errorf("cannot create staging directory: %w", err)
	}
	if err := populate(staged); err != nil {
		return err
	}

	retired := filepath.Join(staging, "old")
	err = os.Rename(destination, retired)
	hadExisting := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("cannot replace %s: %w", destination, err)
	}
	if err := os.Rename(staged, destination); err != nil {
		replaceErr := fmt.Errorf("cannot replace %s: %w", destination, err)
		if hadExisting {
			if rollbackErr := os.Rename(retired, destination); rollbackErr != nil {
				return errors.Join(replaceErr,
					fmt.Errorf("cannot restore %s: %w", destination, rollbackErr))
			}
		}
		return replaceErr
	}
	return nil
}

// CopyFile copies one regular file to `destination` with `mode`.
func CopyFile(source, destination string, mode fs.FileMode) error {
	input, err := os.Open(source)
	if err != nil {
		return fmt.Errorf("cannot read %s: %w", source, err)
	}
	defer input.Close()
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return fmt.Errorf("cannot create %s: %w", filepath.Dir(destination), err)
	}
	output, err := os.OpenFile(
		destination, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return fmt.Errorf("cannot write %s: %w", destination, err)
	}
	if _, err := io.Copy(output, input); err != nil {
		output.Close()
		return fmt.Errorf("cannot write %s: %w", destination, err)
	}
	if err := output.Close(); err != nil {
		return fmt.Errorf("cannot write %s: %w", destination, err)
	}
	return nil
}
