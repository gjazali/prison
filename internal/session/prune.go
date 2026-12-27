package session

import (
	"context"
	"fmt"
	"path/filepath"
	"sort"

	"prison/internal/checkpoint"
	"prison/internal/config"
	"prison/internal/disksize"
	"prison/internal/image"
	"prison/internal/isolator"
	"prison/internal/state"
)

// OrphanedProject describes a state directory under `~/.prison/projects` whose
// project directory no longer exists on the host.
type OrphanedProject struct {
	Project   *state.Project
	Path      string
	Size      int64
	BoxName   string
	BoxExists bool
}

// ActiveImageTags returns the canonical tags of every image referenced by an
// existing box, plus (when `includeProjects` is set) the recorded and planned
// images of every existing project in the state root.
func (e *Environment) ActiveImageTags(
	ctx context.Context, includeProjects bool,
) (map[string]bool, error) {
	boxes, err := e.Isolator.ListBoxes(ctx)
	if err != nil {
		return nil, err
	}
	active := make(map[string]bool, len(boxes))
	for _, box := range boxes {
		if box.Image != "" {
			active[image.CanonicalTag(box.Image)] = true
		}
	}
	if !includeProjects {
		return active, nil
	}
	projects, err := e.Root.ListProjects()
	if err != nil {
		return nil, err
	}
	revisions, err := e.Root.InmateRevisions()
	if err != nil {
		return nil, err
	}
	inspectEnv := *e
	if e.Overrides != nil {
		overrides := *e.Overrides
		overrides.Image = ""
		overrides.Inmates = nil
		overrides.Foundation = ""
		inspectEnv.Overrides = &overrides
	} else {
		inspectEnv.Overrides = &config.Overrides{}
	}
	for _, project := range projects {
		record, err := project.Record()
		if err != nil {
			return nil, fmt.Errorf("cannot inspect project %s: %w", project.ID, err)
		}
		if record == nil {
			continue
		}
		if !record.IsHostlessProject() &&
			(record.Path == "" || !directoryExists(record.Path)) {
			continue
		}
		if record.Box != nil && record.Box.Image != "" {
			active[image.CanonicalTag(record.Box.Image)] = true
		}
		if e.Assets == nil || e.Registry == nil {
			continue
		}
		opened, err := inspectEnv.OpenProject(project)
		if err != nil {
			return nil, fmt.Errorf("cannot inspect project %s: %w", project.ID, err)
		}
		plan, err := opened.ImagePlan(revisions)
		if err != nil {
			return nil, fmt.Errorf(
				"cannot plan images for project %s: %w", project.ID, err)
		}
		active[image.CanonicalTag(plan.Final)] = true
		for _, step := range plan.Steps {
			active[image.CanonicalTag(step.Tag)] = true
		}
	}
	return active, nil
}

// UnusedImages returns the managed `prison/base:*` and `prison/box:*` image
// references stored in the isolator that are not in the active set. Non-prison
// images in the isolator are never included.
func (e *Environment) UnusedImages(
	ctx context.Context, includeProjects bool,
) ([]string, error) {
	listed, err := e.Isolator.ListImages(ctx)
	if err != nil {
		return nil, err
	}
	active, err := e.ActiveImageTags(ctx, includeProjects)
	if err != nil {
		return nil, err
	}
	var unused []string
	for _, reference := range listed {
		if !image.IsManagedTag(reference) {
			continue
		}
		if active[image.CanonicalTag(reference)] {
			continue
		}
		unused = append(unused, reference)
	}
	sort.Strings(unused)
	return unused, nil
}

// RemoveUnusedImages best-effort deletes any managed candidate tag that is no
// longer referenced by an existing box or project.
func (e *Environment) RemoveUnusedImages(
	ctx context.Context, candidates ...string,
) {
	seen := map[string]bool{}
	var managed []string
	for _, candidate := range candidates {
		if !image.IsManagedTag(candidate) {
			continue
		}
		canonical := image.CanonicalTag(candidate)
		if seen[canonical] {
			continue
		}
		seen[canonical] = true
		managed = append(managed, candidate)
	}
	if len(managed) == 0 {
		return
	}
	active, err := e.ActiveImageTags(ctx, true)
	if err != nil {
		return
	}
	for _, reference := range managed {
		if active[image.CanonicalTag(reference)] {
			continue
		}
		_ = e.Isolator.DeleteImage(ctx, reference)
	}
}

// OrphanedProjects returns state directories whose recorded project path is
// missing on disk and whose box is not currently running.
func (e *Environment) OrphanedProjects(
	ctx context.Context,
) ([]OrphanedProject, error) {
	projects, err := e.Root.ListProjects()
	if err != nil {
		return nil, err
	}
	boxes, err := e.Isolator.ListBoxes(ctx)
	if err != nil {
		return nil, err
	}
	byName := make(map[string]isolator.BoxInfo, len(boxes))
	for _, box := range boxes {
		byName[box.Name] = box
	}
	var orphaned []OrphanedProject
	for _, project := range projects {
		record, err := project.Record()
		if err != nil || record == nil || record.Path == "" ||
			directoryExists(record.Path) {
			continue
		}
		boxName := project.BoxName(e.Overrides.Domain)
		box := byName[boxName]
		if box.Running {
			continue
		}
		size := disksize.AllocatedBytes(project.Dir)
		orphaned = append(orphaned, OrphanedProject{
			Project:   project,
			Path:      record.Path,
			Size:      size,
			BoxName:   boxName,
			BoxExists: box.Exists,
		})
	}
	return orphaned, nil
}

// PruneCheckpointStores prunes unreferenced objects across every existing
// checkpoint object store under the state root.
func (e *Environment) PruneCheckpointStores(
	dryRun bool,
) (removed int, reclaimed int64, err error) {
	projects, err := e.Root.ListProjects()
	if err != nil {
		return 0, 0, err
	}
	for _, project := range projects {
		objectsDir := filepath.Join(project.CheckpointsDir(), "objects")
		if !directoryExists(objectsDir) {
			continue
		}
		projectPath := ""
		if record, recErr := project.Record(); recErr == nil && record != nil {
			projectPath = record.Path
		}
		store, openErr := checkpoint.Open(
			project.CheckpointsDir(), projectPath, nil)
		if openErr != nil {
			continue
		}
		unlock, lockErr := store.Lock()
		if lockErr != nil {
			continue
		}
		var count int
		var bytes int64
		var pruneErr error
		if dryRun {
			count, bytes, pruneErr = store.CheckPrune()
		} else {
			count, bytes, pruneErr = store.Prune()
		}
		unlock()
		if pruneErr != nil {
			continue
		}
		removed += count
		reclaimed += bytes
	}
	return removed, reclaimed, nil
}
