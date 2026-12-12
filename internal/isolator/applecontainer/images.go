package applecontainer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"prison/internal/isolator"
)

type imageDocument struct {
	Reference string `json:"reference"`
}

func (driver *Driver) ImageExists(
	ctx context.Context, tag string,
) (bool, error) {
	return driver.runQuietly(
		ctx, containerBinary, "image", "inspect", tag)
}

func (driver *Driver) ListImages(ctx context.Context) ([]string, error) {
	var documents []imageDocument
	found, err := driver.containerJSON(
		ctx, &documents, "image", "list", "--format", "json")
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf(
			"cannot list images. Run `container system start`")
	}
	seen := make(map[string]bool, len(documents))
	images := make([]string, 0, len(documents))
	for _, document := range documents {
		if document.Reference == "" || seen[document.Reference] {
			continue
		}
		seen[document.Reference] = true
		images = append(images, document.Reference)
	}
	sort.Strings(images)
	return images, nil
}

func (driver *Driver) DeleteImage(ctx context.Context, tag string) error {
	deleted, err := driver.runQuietly(
		ctx, containerBinary, "image", "delete", "--force", tag)
	if err != nil {
		return err
	}
	if deleted {
		return nil
	}
	_, stderr, status, err := driver.runCapturing(
		ctx, containerBinary, "image", "rm", tag)
	if err != nil {
		return err
	}
	if status != 0 {
		return fmt.Errorf("cannot delete image %s%s",
			tag, trailingDetail(stderr))
	}
	return nil
}

func buildArguments(spec isolator.BuildSpec) []string {
	arguments := []string{"build", "--tag", spec.Tag}
	if spec.NoCache {
		arguments = append(arguments, "--no-cache")
	}
	if spec.Dockerfile != "" {
		arguments = append(arguments, "--file",
			filepath.Join(spec.Context, spec.Dockerfile))
	}
	names := make([]string, 0, len(spec.Args))
	for name := range spec.Args {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		arguments = append(arguments,
			"--build-arg", name+"="+spec.Args[name])
	}
	return append(arguments, spec.Context)
}

func (driver *Driver) Build(
	ctx context.Context, spec isolator.BuildSpec,
) error {
	output := spec.Output
	if output == nil {
		output = os.Stderr
	}
	status, err := driver.runner.Run(ctx, Command{
		Name:      containerBinary,
		Arguments: buildArguments(spec),
		Stdout:    output,
		Stderr:    output,
	})
	if err != nil {
		return err
	}
	if status != 0 {
		return fmt.Errorf("cannot build image %s", spec.Tag)
	}
	return nil
}

// ReleaseBuilder stops the BuildKit builder. Apple `container` keeps it and
// its guest memory after a build.
func (driver *Driver) ReleaseBuilder(ctx context.Context) error {
	_, err := driver.runQuietly(
		ctx, containerBinary, "builder", "stop")
	return err
}

// DeleteBuilder removes the BuildKit builder container and its cache disk.
// Apple `container` recreates it on the next build.
func (driver *Driver) DeleteBuilder(ctx context.Context) (bool, error) {
	stdout, _, status, err := driver.runCapturing(
		ctx, containerBinary, "builder", "status", "--quiet")
	if err != nil {
		return false, err
	}
	if status != 0 || strings.TrimSpace(string(stdout)) == "" {
		return false, nil
	}
	_, stderr, deleteStatus, err := driver.runCapturing(
		ctx, containerBinary, "builder", "delete", "--force")
	if err != nil {
		return false, err
	}
	if deleteStatus != 0 {
		return false, fmt.Errorf("cannot delete the image builder%s",
			trailingDetail(stderr))
	}
	return true, nil
}
