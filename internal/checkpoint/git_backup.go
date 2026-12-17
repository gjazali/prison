package checkpoint

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func runSafeGit(projectDir, stdin string, args ...string) (string, error) {
	fullArgs := append([]string{
		"-C", projectDir,
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=/dev/null",
		"-c", "gc.auto=0",
	}, args...)
	command := exec.Command("git", fullArgs...)
	command.Env = safeGitEnvironment()
	if stdin != "" {
		command.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return "", fmt.Errorf("git %s: %s", args[0], detail)
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return stdout.String(), nil
}

func safeGitEnvironment() []string {
	env := append([]string(nil), os.Environ()...)
	env = append(env,
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
	)
	hasName := false
	hasEmail := false
	for _, entry := range env {
		if strings.HasPrefix(entry, "GIT_COMMITTER_NAME=") {
			hasName = true
		}
		if strings.HasPrefix(entry, "GIT_COMMITTER_EMAIL=") {
			hasEmail = true
		}
	}
	if !hasName {
		env = append(env, "GIT_COMMITTER_NAME=prison")
	}
	if !hasEmail {
		env = append(env, "GIT_COMMITTER_EMAIL=prison@local")
	}
	return env
}

func gitBackupExists(backupDir string) bool {
	if backupDir == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(backupDir, "HEAD"))
	return err == nil
}

func missingGitObjects(repoDir string, objects []string) ([]string, error) {
	if len(objects) == 0 {
		return nil, nil
	}
	var input strings.Builder
	for _, sha := range objects {
		input.WriteString(sha)
		input.WriteByte('\n')
	}
	output, err := runSafeGit(repoDir, input.String(), "cat-file", "--batch-check")
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		if line == "" {
			continue
		}
		if sha, isMissing := strings.CutSuffix(line, " missing"); isMissing {
			missing = append(missing, sha)
		}
	}
	return missing, nil
}

func listRepoRefObjects(repoDir string) []string {
	output, err := runSafeGit(repoDir, "", "for-each-ref", "--format=%(objectname)")
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var objects []string
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		sha := strings.TrimSpace(line)
		if isGitObjectID(sha) && !seen[sha] {
			seen[sha] = true
			objects = append(objects, sha)
		}
	}
	return objects
}

func transferGitObjects(sourceRepo, destRepo string, wants []string) error {
	if len(wants) == 0 {
		return nil
	}
	existing := listRepoRefObjects(destRepo)
	// Keep only existing tips that are actually present in sourceRepo so pack-objects never rejects an unknown ^have.
	missingInSource, err := missingGitObjects(sourceRepo, existing)
	if err == nil && len(missingInSource) > 0 {
		skip := make(map[string]bool, len(missingInSource))
		for _, sha := range missingInSource {
			skip[sha] = true
		}
		filtered := existing[:0]
		for _, sha := range existing {
			if !skip[sha] {
				filtered = append(filtered, sha)
			}
		}
		existing = filtered
	}

	var revs strings.Builder
	for _, sha := range wants {
		revs.WriteString(sha)
		revs.WriteByte('\n')
	}
	for _, sha := range existing {
		revs.WriteByte('^')
		revs.WriteString(sha)
		revs.WriteByte('\n')
	}

	packCmd := exec.Command("git",
		"-C", sourceRepo,
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=/dev/null",
		"-c", "gc.auto=0",
		"pack-objects", "--revs", "--stdout", "--quiet",
	)
	packCmd.Env = safeGitEnvironment()
	packCmd.Stdin = strings.NewReader(revs.String())

	indexCmd := exec.Command("git",
		"-C", destRepo,
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=/dev/null",
		"-c", "gc.auto=0",
		"index-pack", "--stdin", "--fix-thin",
	)
	indexCmd.Env = safeGitEnvironment()

	pipeReader, pipeWriter, err := os.Pipe()
	if err != nil {
		return err
	}
	packCmd.Stdout = pipeWriter
	indexCmd.Stdin = pipeReader

	var packErrBuf, indexErrBuf bytes.Buffer
	packCmd.Stderr = &packErrBuf
	indexCmd.Stderr = &indexErrBuf

	if err := packCmd.Start(); err != nil {
		_ = pipeReader.Close()
		_ = pipeWriter.Close()
		return err
	}
	if err := indexCmd.Start(); err != nil {
		_ = pipeWriter.Close()
		_ = pipeReader.Close()
		_ = packCmd.Process.Kill()
		_ = packCmd.Wait()
		return err
	}
	// Close both ends in the parent so pack-objects receives EPIPE if
	// index-pack exits early.
	_ = pipeWriter.Close()
	_ = pipeReader.Close()

	packErr := packCmd.Wait()
	indexErr := indexCmd.Wait()

	if packErr != nil {
		detail := strings.TrimSpace(packErrBuf.String())
		if detail != "" {
			return fmt.Errorf("git pack-objects: %s", detail)
		}
		return fmt.Errorf("git pack-objects: %w", packErr)
	}
	if indexErr != nil {
		detail := strings.TrimSpace(indexErrBuf.String())
		if detail != "" {
			return fmt.Errorf("git index-pack: %s", detail)
		}
		return fmt.Errorf("git index-pack: %w", indexErr)
	}
	return nil
}

func backupCheckpointGitObjects(projectDir, backupDir, identifier string, state *GitState) error {
	if state == nil || backupDir == "" {
		return nil
	}
	objects := uniqueGitObjects(state)
	if len(objects) == 0 {
		return nil
	}
	if _, err := exec.LookPath("git"); err != nil {
		return nil
	}
	if !gitBackupExists(backupDir) {
		if err := os.MkdirAll(backupDir, 0o755); err != nil {
			return err
		}
		if _, err := runSafeGit(backupDir, "", "init", "--bare", "--quiet"); err != nil {
			return err
		}
	}
	missing, err := missingGitObjects(backupDir, objects)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		if err := transferGitObjects(projectDir, backupDir, missing); err != nil {
			return err
		}
	}
	var tx strings.Builder
	tx.WriteString("start\n")
	for index, sha := range objects {
		fmt.Fprintf(&tx, "update refs/checkpoints/%s/%d %s\n", identifier, index, sha)
	}
	tx.WriteString("commit\n")
	_, err = runSafeGit(backupDir, tx.String(), "update-ref", "--stdin")
	return err
}

func pruneBackedUpGitObjects(backupDir string, activeIDs map[string]bool, dryRun bool) {
	if !gitBackupExists(backupDir) {
		return
	}
	if _, err := exec.LookPath("git"); err != nil {
		return
	}
	output, err := runSafeGit(backupDir, "", "for-each-ref", "--format=%(refname)", "refs/checkpoints/")
	if err != nil {
		return
	}
	var obsolete []string
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		ref := strings.TrimSpace(line)
		if ref == "" {
			continue
		}
		trimmed, ok := strings.CutPrefix(ref, "refs/checkpoints/")
		if !ok {
			continue
		}
		id, _, found := strings.Cut(trimmed, "/")
		if !found || activeIDs[id] {
			continue
		}
		obsolete = append(obsolete, ref)
	}
	if len(obsolete) == 0 || dryRun {
		return
	}
	var tx strings.Builder
	tx.WriteString("start\n")
	for _, ref := range obsolete {
		fmt.Fprintf(&tx, "delete %s\n", ref)
	}
	tx.WriteString("commit\n")
	if _, err := runSafeGit(backupDir, tx.String(), "update-ref", "--stdin"); err == nil {
		_, _ = runSafeGit(backupDir, "", "gc", "--prune=now", "--quiet")
	}
}
