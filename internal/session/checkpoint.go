package session

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"prison/internal/checkpoint"
	"prison/internal/config"
	"prison/internal/disksize"
	"prison/internal/ui"
)

const (
	snapshotsDirectoryName         = "snapshots"
	defaultCheckpointProgressDelay = time.Second
)

type CheckpointProgress struct {
	console  *ui.Console
	delay    time.Duration
	now      func() time.Time
	started  time.Time
	isTTY    bool
	mutex    sync.Mutex
	shown    bool
	finished bool
}

func NewCheckpointProgress(console *ui.Console) *CheckpointProgress {
	return newCheckpointProgress(
		console, os.Getenv("TERM"), defaultCheckpointProgressDelay, time.Now)
}

func newCheckpointProgress(
	console *ui.Console, term string, delay time.Duration, now func() time.Time,
) *CheckpointProgress {
	if now == nil {
		now = time.Now
	}
	return &CheckpointProgress{
		console: console,
		delay:   delay,
		now:     now,
		started: now(),
		isTTY:   console != nil && console.StderrIsTerminal() && !isDumbTerminal(term),
	}
}

func isDumbTerminal(term string) bool {
	return strings.EqualFold(strings.TrimSpace(term), "dumb")
}

func (s *Session) NewCheckpointProgress() *CheckpointProgress {
	if s == nil {
		return NewCheckpointProgress(ui.Default())
	}
	return newCheckpointProgress(
		s.Console(), s.GetEnv("TERM"), defaultCheckpointProgressDelay, time.Now)
}

func (progress *CheckpointProgress) Update(state checkpoint.Progress) {
	if progress == nil {
		return
	}
	progress.mutex.Lock()
	defer progress.mutex.Unlock()
	if progress.finished || progress.console == nil {
		return
	}
	if progress.now().Sub(progress.started) < progress.delay {
		return
	}
	if !progress.isTTY {
		if progress.shown {
			return
		}
		progress.shown = true
		progress.console.Progress("recording checkpoint")
		return
	}
	_, columns := progress.console.ErrTerminalSize()
	if columns <= 1 {
		return
	}
	progress.shown = true
	line := formatCheckpointProgressLine(state)
	if len(line) >= columns {
		line = line[:columns-1]
	}
	fmt.Fprintf(progress.console.ErrWriter(), "\r\x1b[K%s", line)
}

func (progress *CheckpointProgress) Finish() {
	if progress == nil {
		return
	}
	progress.mutex.Lock()
	defer progress.mutex.Unlock()
	if progress.finished {
		return
	}
	progress.finished = true
	if progress.shown && progress.isTTY && progress.console != nil {
		fmt.Fprint(progress.console.ErrWriter(), "\r\x1b[K")
	}
}

func formatCheckpointProgressLine(state checkpoint.Progress) string {
	totalBytes := max(state.TotalBytes, 0)
	switch {
	case state.ScannedFiles <= 0 && totalBytes == 0:
		return "==> recording checkpoint"
	case state.ScannedFiles <= 0:
		return fmt.Sprintf("==> recording checkpoint (%s)",
			disksize.FormatBytes(totalBytes))
	case state.ScannedFiles == 1:
		return fmt.Sprintf("==> recording checkpoint (1 file, %s)",
			disksize.FormatBytes(totalBytes))
	default:
		return fmt.Sprintf("==> recording checkpoint (%d files, %s)",
			state.ScannedFiles, disksize.FormatBytes(totalBytes))
	}
}

func (s *Session) OpenCheckpointStore() (*checkpoint.Store, error) {
	if s == nil || s.IsHostlessMode() || s.Directory == "" {
		return nil, fmt.Errorf(
			"checkpoints are not available in hostless mode because " +
				"workspace files stay inside the box")
	}
	patterns := append([]string(nil), checkpoint.DefaultIgnores...)
	if s.Config != nil {
		patterns = append(patterns, s.Config.Checkpoint.Ignore...)
	}
	for _, shadowed := range s.ShadowPaths() {
		patterns = append(patterns, shadowed+"/")
	}
	store, err := checkpoint.Open(
		s.Project.CheckpointsDir(), s.Directory, checkpoint.NewIgnore(patterns))
	if err != nil {
		return nil, err
	}
	store.UseGitignore = config.ResolveCheckpointGitignore(s.Config, s.Global)
	return store, nil
}

func (s *Session) OpenLockedCheckpointStore() (*checkpoint.Store, func(), error) {
	store, err := s.OpenCheckpointStore()
	if err != nil {
		return nil, nil, err
	}
	unlock, err := store.Lock()
	if err != nil {
		return nil, nil, err
	}
	return store, unlock, nil
}

func (s *Session) MaxAutoCheckpoints() int {
	if s == nil {
		return config.DefaultMaxAutoCheckpoints
	}
	return config.ResolveCheckpointMaxAuto(s.Config, s.Global)
}

func AutoCheckpointLabel(stage, inmateName string, yolo bool) string {
	if yolo {
		return fmt.Sprintf("auto: %s %s (--yolo)", stage, inmateName)
	}
	return fmt.Sprintf("auto: %s %s", stage, inmateName)
}

func (s *Session) TakeAutoCheckpoint(label string) {
	if s == nil || s.IsHostlessMode() || s.Directory == "" ||
		!config.ResolveCheckpointAuto(s.Config, s.Global) {
		return
	}
	console := s.Console()
	store, unlock, err := s.OpenLockedCheckpointStore()
	if err != nil {
		console.Warn("skipping automatic checkpoint: %v", err)
		return
	}
	defer unlock()

	progress := s.NewCheckpointProgress()
	defer progress.Finish()
	recorded, created, err := store.TakeWithOptions(label, checkpoint.TakeOptions{
		IfChanged:    true,
		Automatic:    true,
		MaxAutomatic: s.MaxAutoCheckpoints(),
		OnProgress:   progress.Update,
	})
	progress.Finish()
	if err != nil {
		console.Warn("skipping automatic checkpoint: %v", err)
		return
	}
	s.ReportCheckpointWarnings(recorded.Warnings)
	if created {
		s.ReportCheckpointSkips(recorded.Skipped)
		console.Progress("checkpoint %s recorded (%s)",
			recorded.ID, recorded.Label)
	}
}

func (s *Session) CheckCheckpointDrift() (string, bool) {
	if s == nil || s.IsHostlessMode() || s.Directory == "" {
		return "", false
	}
	snapshots := filepath.Join(
		s.Project.CheckpointsDir(), snapshotsDirectoryName)
	if !directoryExists(snapshots) {
		return "", false
	}
	store, err := s.OpenCheckpointStore()
	if err != nil {
		return "", false
	}
	identifier, err := store.DiffTarget("")
	if err != nil {
		return "", false
	}
	changes, _, _, _, err := store.Diff(identifier)
	if err != nil || changes.Empty() {
		return "", false
	}
	return identifier, true
}

func (s *Session) ReportCheckpointSkips(skipped []checkpoint.Skipped) {
	console := s.Console()
	for _, entry := range skipped {
		console.Warn("%s is not in the checkpoint: %s",
			entry.Path, entry.Reason)
	}
}

func (s *Session) ReportCheckpointWarnings(warnings []string) {
	console := s.Console()
	for _, warning := range warnings {
		console.Warn("%s", warning)
	}
}
