package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/spf13/cobra"

	"prison/internal/disksize"
	"prison/internal/isolator"
	"prison/internal/session"
	"prison/internal/ui"
)

func init() {
	registerGroup(addPruneCommand)
}

type pruneOptions struct {
	all             bool
	builder         bool
	dryRun          bool
	assumeYes       bool
	stdinIsTerminal func() bool
	confirm         func(string) bool
}

func addPruneCommand(root *cobra.Command) {
	options := pruneOptions{
		builder:         true,
		stdinIsTerminal: ui.StdinIsTerminal,
		confirm:         ui.Confirm,
	}
	command := &cobra.Command{
		Use:   "prune",
		Short: "remove unused prison images, builder cache, and orphaned state",
		Args:  cobra.NoArgs,
		RunE: func(command *cobra.Command, arguments []string) error {
			return runPrune(command, options)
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

func runPrune(command *cobra.Command, options pruneOptions) error {
	ctx, cancel := commandContext()
	defer cancel()
	environment, err := loadEnvironment()
	if err != nil {
		return err
	}
	return runPruneWithEnvironment(
		ctx, environment, options, command.OutOrStdout())
}

func runPruneWithEnvironment(
	ctx context.Context,
	environment *session.Environment,
	options pruneOptions,
	out io.Writer,
) error {
	if options.stdinIsTerminal == nil {
		options.stdinIsTerminal = ui.StdinIsTerminal
	}
	if options.confirm == nil {
		options.confirm = ui.Confirm
	}
	if err := environment.Isolator.Require(ctx); err != nil {
		return err
	}

	removedStates, err := pruneOrphanedProjects(ctx, environment, options, out)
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
			ui.Warn("cannot remove image %s: %v", tag, err)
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
			deleted, builderErr := isolator.DeleteBuilder(ctx, environment.Isolator)
			if builderErr != nil {
				ui.Warn("cannot remove the image builder: %v", builderErr)
			} else if deleted {
				fmt.Fprintln(out, "removed the image builder")
				deletedBuilder = true
			}
		}
	}

	objects, reclaimed, checkpointErr := environment.PruneCheckpointStores(options.dryRun)
	if checkpointErr != nil {
		ui.Warn("cannot prune checkpoints: %v", checkpointErr)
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
	out io.Writer,
) (int, error) {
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
		if !options.stdinIsTerminal() {
			fmt.Fprintf(out,
				"skipped %d orphaned state directory(ies) (pass --yes to remove)\n",
				len(orphaned))
			return 0, nil
		}
		fmt.Fprintf(out, "orphaned state (%d):\n", len(orphaned))
		for _, item := range orphaned {
			fmt.Fprintf(out, "  %s  %s  %s (gone)\n",
				item.Project.ID, disksize.FormatBytes(item.Size), item.Path)
		}
		approved = options.confirm("remove orphaned state?")
	}
	if !approved {
		return 0, nil
	}

	removed := 0
	for _, item := range orphaned {
		if item.BoxExists {
			if err := destroyBox(ctx, environment, item.BoxName); err != nil {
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
