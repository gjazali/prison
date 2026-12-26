package checkpoint

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func newSafeGitCommand(repoDir string, args ...string) *exec.Cmd {
	fullArgs := append([]string{
		"-C", repoDir,
		"-c", "core.fsmonitor=false",
		"-c", "core.hooksPath=/dev/null",
		"-c", "gc.auto=0",
	}, args...)
	command := exec.Command("git", fullArgs...)
	command.Env = safeGitEnvironment()
	return command
}

func formatGitError(subcommand, stderr string, err error) error {
	detail := strings.TrimSpace(stderr)
	if detail != "" {
		return fmt.Errorf("git %s: %s", subcommand, detail)
	}
	return fmt.Errorf("git %s: %w", subcommand, err)
}

func runSafeGit(projectDir, stdin string, args ...string) (string, error) {
	command := newSafeGitCommand(projectDir, args...)
	if stdin != "" {
		command.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		return "", formatGitError(args[0], stderr.String(), err)
	}
	return stdout.String(), nil
}

func safeGitEnvironment() []string {
	raw := os.Environ()
	env := make([]string, 0, len(raw)+4)
	hasName := false
	hasEmail := false
	for _, entry := range raw {
		key, value, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(key, "GIT_") {
			switch key {
			case "GIT_COMMITTER_NAME":
				if strings.TrimSpace(value) != "" {
					hasName = true
					env = append(env, entry)
				}
			case "GIT_COMMITTER_EMAIL":
				if strings.TrimSpace(value) != "" {
					hasEmail = true
					env = append(env, entry)
				}
			}
			continue
		}
		env = append(env, entry)
	}
	env = append(env,
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
	)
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
	output, err := runSafeGit(
		repoDir, input.String(), "cat-file", "--batch-check")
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
	output, err := runSafeGit(
		repoDir, "", "for-each-ref", "--format=%(objectname)")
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
	// `pack-objects` rejects unknown `^have` revisions, so tips missing from
	// `sourceRepo` are omitted.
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

	packCmd := newSafeGitCommand(
		sourceRepo, "pack-objects", "--revs", "--stdout", "--quiet")
	packCmd.Stdin = strings.NewReader(revs.String())

	indexCmd := newSafeGitCommand(
		destRepo, "index-pack", "--stdin", "--fix-thin")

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
	// Closing both pipe ends in the parent makes `pack-objects` receive EPIPE
	// if `index-pack` exits early.
	_ = pipeWriter.Close()
	_ = pipeReader.Close()

	packErr := packCmd.Wait()
	indexErr := indexCmd.Wait()

	if packErr != nil {
		return formatGitError("pack-objects", packErrBuf.String(), packErr)
	}
	if indexErr != nil {
		return formatGitError("index-pack", indexErrBuf.String(), indexErr)
	}
	return nil
}

func backupCheckpointGitObjects(
	projectDir, backupDir, identifier string, state *GitState,
) error {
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
		if _, err := runSafeGit(
			backupDir, "", "init", "--bare", "--quiet"); err != nil {
			return err
		}
	}
	missing, err := missingGitObjects(backupDir, objects)
	if err != nil {
		return err
	}
	if len(missing) > 0 {
		if err := transferGitObjects(
			projectDir, backupDir, missing); err != nil {
			return err
		}
	}
	var tx strings.Builder
	tx.WriteString("start\n")
	for index, sha := range objects {
		fmt.Fprintf(&tx, "update refs/checkpoints/%s/%d %s\n",
			identifier, index, sha)
	}
	tx.WriteString("commit\n")
	_, err = runSafeGit(backupDir, tx.String(), "update-ref", "--stdin")
	return err
}

func pruneBackedUpGitObjects(
	backupDir string, activeIDs map[string]bool, dryRun bool,
) {
	if !gitBackupExists(backupDir) {
		return
	}
	if _, err := exec.LookPath("git"); err != nil {
		return
	}
	output, err := runSafeGit(backupDir, "",
		"for-each-ref", "--format=%(refname)", "refs/checkpoints/")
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
	if _, err := runSafeGit(
		backupDir, tx.String(), "update-ref", "--stdin"); err == nil {
		_, _ = runSafeGit(backupDir, "", "gc", "--prune=now", "--quiet")
	}
}
