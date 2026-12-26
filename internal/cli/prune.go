package cli

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"prison/internal/disksize"
	"prison/internal/isolator"
	"prison/internal/session"
)

type pruneOptions struct {
	all       bool
	builder   bool
	dryRun    bool
	assumeYes bool
}

func (a *app) addPruneCommand(root *cobra.Command) {
	options := pruneOptions{builder: true}
	command := &cobra.Command{
		Use:   "prune",
		Short: "remove unused prison images, builder cache, and orphaned state",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return a.runPrune(command, options)
		},
	}
	command.Flags().BoolVar(&options.all, "all", false,
		"remove all unused prison images, even for projects without a box")
	command.Flags().BoolVar(&options.builder, "builder", true,
		"also remove the image builder container")
	command.Flags().BoolVar(&options.dryRun, "dry-run", false,
		"show what would be removed without removing anything")
	command.Flags().BoolVar(&options.assumeYes, "yes", false,
		"remove orphaned state directories without the prompt")
	root.AddCommand(command)
}

func (a *app) runPrune(command *cobra.Command, options pruneOptions) error {
	ctx, cancel := commandContext()
	defer cancel()
	environment, err := a.loadEnvironment(command)
	if err != nil {
		return err
	}
	return runPruneWithEnvironment(ctx, environment, options)
}

func runPruneWithEnvironment(
	ctx context.Context,
	environment *session.Environment,
	options pruneOptions,
) error {
	console := environment.Console()
	out := console.OutWriter()
	if err := environment.Isolator.Require(ctx); err != nil {
		return err
	}

	removedStates, err := pruneOrphanedProjects(ctx, environment, options)
	if err != nil {
		return err
	}

	unused, err := environment.UnusedImages(ctx, !options.all)
	if err != nil {
		return err
	}
	removedImages := 0
	for _, tag := range unused {
		if options.dryRun {
			fmt.Fprintf(out, "would remove image %s\n", tag)
			removedImages++
			continue
		}
		if err := environment.Isolator.DeleteImage(ctx, tag); err != nil {
			console.Warn("cannot remove image %s: %v", tag, err)
			continue
		}
		fmt.Fprintf(out, "removed image %s\n", tag)
		removedImages++
	}

	deletedBuilder := false
	if options.builder {
		if options.dryRun {
			fmt.Fprintln(out, "would remove the image builder if present")
		} else {
			deleted, builderErr := isolator.DeleteBuilder(
				ctx, environment.Isolator)
			if builderErr != nil {
				console.Warn("cannot remove the image builder: %v", builderErr)
			} else if deleted {
				fmt.Fprintln(out, "removed the image builder")
				deletedBuilder = true
			}
		}
	}

	objects, reclaimed, checkpointErr := environment.PruneCheckpointStores(
		options.dryRun)
	if checkpointErr != nil {
		console.Warn("cannot prune checkpoints: %v", checkpointErr)
	} else if objects > 0 {
		if options.dryRun {
			fmt.Fprintf(out, "would remove %d checkpoint object(s) (%s)\n",
				objects, disksize.FormatBytes(reclaimed))
		} else {
			fmt.Fprintf(out, "removed %d checkpoint object(s) (%s)\n",
				objects, disksize.FormatBytes(reclaimed))
		}
	}

	if !options.dryRun && removedStates == 0 && removedImages == 0 &&
		!deletedBuilder && objects == 0 {
		fmt.Fprintln(out, "nothing to prune")
	}
	return nil
}

func pruneOrphanedProjects(
	ctx context.Context,
	environment *session.Environment,
	options pruneOptions,
) (int, error) {
	console := environment.Console()
	out := console.OutWriter()
	orphaned, err := environment.OrphanedProjects(ctx)
	if err != nil {
		return 0, err
	}
	if len(orphaned) == 0 {
		return 0, nil
	}
	if options.dryRun {
		for _, item := range orphaned {
			if item.BoxExists {
				fmt.Fprintf(out, "would remove box %s\n", item.BoxName)
			}
			fmt.Fprintf(out, "would remove state %s (%s, %s is gone)\n",
				item.Project.ID, disksize.FormatBytes(item.Size), item.Path)
		}
		return len(orphaned), nil
	}

	approved := options.assumeYes
	if !approved {
		if !console.StdinIsTerminal() {
			fmt.Fprintf(out,
				"skipped %d orphaned state directory(ies) "+
					"(pass --yes to remove)\n",
				len(orphaned))
			return 0, nil
		}
		fmt.Fprintf(out, "orphaned state (%d):\n", len(orphaned))
		for _, item := range orphaned {
			fmt.Fprintf(out, "  %s  %s  %s (gone)\n",
				item.Project.ID, disksize.FormatBytes(item.Size), item.Path)
		}
		approved = console.Confirm("remove orphaned state?")
	}
	if !approved {
		return 0, nil
	}

	removed := 0
	for _, item := range orphaned {
		if item.BoxExists {
			if err := environment.DestroyBox(ctx, item.BoxName); err != nil {
				return removed, err
			}
		}
		if err := item.Project.Remove(); err != nil {
			return removed, err
		}
		fmt.Fprintf(out, "removed state %s (%s, %s)\n",
			item.Project.ID, disksize.FormatBytes(item.Size), item.Path)
		removed++
	}
	return removed, nil
}
