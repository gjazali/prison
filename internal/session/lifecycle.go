package session

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"prison/internal/disksize"
	"prison/internal/state"
	"prison/internal/ui"
)

const shadowDirectoryName = "shadow"

type StopBoxResult struct {
	BoxName           string
	CheckpointDriftID string
}

type StateSummary struct {
	ProjectDir string
	Size       string
	Items      []string
}

type RemoveBoxOptions struct {
	BoxArgument    string
	RemoveState    bool
	AssumeYes      bool
	OnStateRemoval func(StateSummary)
}

func (e *Environment) StopBox(
	ctx context.Context, boxArgument string,
) (*StopBoxResult, error) {
	if err := e.Isolator.Require(ctx); err != nil {
		return nil, err
	}
	effectiveBox := e.targetBox(boxArgument)
	project, err := e.ResolveBoxArgument(effectiveBox)
	if err != nil {
		return nil, err
	}
	boxName := project.BoxName(e.domain())
	box, err := e.Isolator.Box(ctx, boxName)
	if err != nil {
		return nil, err
	}
	if !box.Exists {
		if effectiveBox == "" {
			return nil, fmt.Errorf(
				"there is no box for this project. Run `prison up`")
		}
		return nil, fmt.Errorf("no box for %s. Run `prison list`", effectiveBox)
	}
	e.Console().Progress("stopping %s", boxName)
	e.UnpublishPorts(ctx, boxName)
	e.ClearTempEgress(ctx, boxName)
	if err := e.Isolator.Stop(ctx, boxName); err != nil {
		return nil, err
	}
	result := &StopBoxResult{BoxName: boxName}
	if effectiveBox == "" {
		if current, err := e.OpenCurrent(); err == nil {
			if identifier, drifted := current.CheckCheckpointDrift(); drifted {
				result.CheckpointDriftID = identifier
			}
		}
	}
	return result, nil
}

func (e *Environment) RemoveBox(
	ctx context.Context, options RemoveBoxOptions,
) error {
	if err := e.Isolator.Require(ctx); err != nil {
		return err
	}
	effectiveBox := e.targetBox(options.BoxArgument)
	project, err := e.ResolveBoxArgument(effectiveBox)
	if err != nil {
		return err
	}
	boxName := project.BoxName(e.domain())
	box, err := e.Isolator.Box(ctx, boxName)
	if err != nil {
		return err
	}
	if !options.RemoveState {
		return e.removeBoxOnly(ctx, project, boxName, box.Exists, effectiveBox)
	}
	return e.removeBoxAndState(ctx, project, boxName, box.Exists,
		effectiveBox, options)
}

func (e *Environment) removeBoxOnly(
	ctx context.Context, project *state.Project, boxName string,
	boxExists bool, boxArgument string,
) error {
	if !boxExists {
		if boxArgument == "" {
			return fmt.Errorf("there is no box for this project. " +
				"Run `prison rm --state` to remove the state")
		}
		return fmt.Errorf("no box for %s. Run `prison list`", boxArgument)
	}
	if err := e.DestroyBox(ctx, boxName); err != nil {
		return err
	}
	if err := ForgetBoxShape(project); err != nil {
		return err
	}
	e.Console().Progress("state kept at %s", project.Dir)
	return nil
}

func (e *Environment) removeBoxAndState(
	ctx context.Context, project *state.Project, boxName string,
	boxExists bool, boxArgument string, options RemoveBoxOptions,
) error {
	stateExists := directoryExists(project.Dir)
	if !boxExists && !stateExists {
		if boxArgument == "" {
			return fmt.Errorf("there is no box and no state for this project")
		}
		return fmt.Errorf("no box and no state for %s. "+
			"Run `prison list --state`", boxArgument)
	}
	if stateExists {
		summary := InspectProjectState(project)
		if options.OnStateRemoval != nil {
			options.OnStateRemoval(summary)
		}
		if !options.AssumeYes && !e.Console().Confirm("remove it?") {
			return ui.Exit(1, "canceled")
		}
	}
	if boxExists {
		if err := e.DestroyBox(ctx, boxName); err != nil {
			return err
		}
	}
	if stateExists {
		if err := project.Remove(); err != nil {
			return err
		}
		e.Console().Progress("removed %s", project.Dir)
	}
	return nil
}

func (e *Environment) DestroyBox(ctx context.Context, boxName string) error {
	if err := e.deleteBox(ctx, boxName); err != nil {
		return err
	}
	e.Console().Progress("removed %s", boxName)
	return nil
}

func (e *Environment) deleteBox(ctx context.Context, boxName string) error {
	e.UnpublishPorts(ctx, boxName)
	e.ClearTempEgress(ctx, boxName)
	_ = e.Isolator.Stop(ctx, boxName)
	if err := e.Isolator.Delete(ctx, boxName); err != nil {
		box, lookupError := e.Isolator.Box(ctx, boxName)
		if lookupError != nil || box.Exists {
			return err
		}
	}
	return nil
}

// ForgetBoxShape clears the recorded box so that the next `prison up` uses
// the current configuration.
func ForgetBoxShape(project *state.Project) error {
	record, err := project.Record()
	if err != nil || record == nil {
		return err
	}
	record.Box = nil
	record.SetupSignature = ""
	return project.SaveRecord(record)
}

func InspectProjectState(project *state.Project) StateSummary {
	size := "an unknown amount"
	if _, err := os.Stat(project.Dir); err == nil {
		size = disksize.FormatBytes(disksize.AllocatedBytes(project.Dir))
	}
	var items []string
	if fileHasContent(project.WorkspaceDisk()) {
		items = append(items, "the workspace disk")
	}
	for _, name := range childDirectoryNames(project.HomesDir()) {
		items = append(items, fmt.Sprintf("the %s home directory", name))
	}
	shadowRoot := filepath.Join(project.Dir, shadowDirectoryName)
	for _, name := range childDirectoryNames(shadowRoot) {
		items = append(items,
			fmt.Sprintf("%s (rebuilt on the next `prison up`)", name))
	}
	snapshots := filepath.Join(project.CheckpointsDir(), snapshotsDirectoryName)
	if directoryExists(snapshots) {
		items = append(items, "all checkpoints")
	}
	if len(childDirectoryNames(project.MiseDir())) > 0 {
		items = append(items, "installed mise runtimes")
	}
	if fileHasContent(project.EgressAllowFile()) {
		items = append(items, "the egress allowlist")
	}
	if granted, err := project.Grants(); err == nil && len(granted) > 0 {
		items = append(items, "the secret grants")
	}
	if profiles, err := project.InmateAuthProfiles(); err == nil &&
		len(profiles) > 0 {
		items = append(items, "the inmate auth profile overrides")
	}
	return StateSummary{
		ProjectDir: project.Dir,
		Size:       size,
		Items:      items,
	}
}

func childDirectoryNames(directory string) []string {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	return names
}

func fileHasContent(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() > 0
}
