package session

import (
	"fmt"
	"path/filepath"

	"prison/internal/checkpoint"
	"prison/internal/config"
)

const snapshotsDirectoryName = "snapshots"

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

	recorded, created, err := store.TakeWithOptions(label, checkpoint.TakeOptions{
		IfChanged:    true,
		Automatic:    true,
		MaxAutomatic: s.MaxAutoCheckpoints(),
	})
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
