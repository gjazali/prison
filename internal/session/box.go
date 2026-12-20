package session

import (
	"context"
	"fmt"

	"prison/internal/isolator"
	"prison/internal/state"
)

type boxSpec struct {
	ImageTag    string
	Ports       []isolator.PortMapping
	ShadowPaths []string
	Sudo        bool
	Recreate    bool
}

// createOrStartBox leaves an existing box alone unless Recreate is set or the
// user confirms recreation after shape drift. `NET_ADMIN` lets the guest agent
// set its firewall rules.
func (s *Session) createOrStartBox(
	ctx context.Context, record *state.ProjectRecord, spec boxSpec,
) (bool, error) {
	box, err := s.Isolator.Box(ctx, s.BoxName)
	if err != nil {
		return false, err
	}
	shape := s.Shape(spec.ImageTag, spec.Ports, spec.ShadowPaths)
	recreate := spec.Recreate
	if box.Exists && !recreate {
		recreate = s.promptBoxDriftRecreate(record.Box, shape)
	}
	if box.Exists && !recreate {
		if !box.Running {
			s.Console().Progress("starting %s", s.BoxName)
			if err := s.Isolator.Start(ctx, s.BoxName); err != nil {
				return false, err
			}
		}
		return false, nil
	}

	var oldImages []string
	if box.Exists && recreate {
		oldImages, err = s.deleteExistingBox(ctx, record, box)
		if err != nil {
			return false, err
		}
	}

	token, err := s.Project.Token()
	if err != nil {
		return false, err
	}
	s.Console().Progress("creating %s", s.BoxName)
	createSpec := isolator.CreateSpec{
		Name:         s.BoxName,
		Image:        spec.ImageTag,
		Network:      s.Overrides.Network,
		CPUs:         shape.CPUs,
		Memory:       shape.Memory,
		Mounts:       s.Mounts(spec.ShadowPaths),
		Disks:        s.Disks(),
		Tmpfs:        []string{"/tmp"},
		Ports:        spec.Ports,
		Environment:  s.CreationEnvironment(token, spec.Sudo, s.PersistPaths()),
		Capabilities: []string{"NET_ADMIN", "SYS_ADMIN"},
		Command:      []string{"sleep", "infinity"},
	}
	if err := s.Isolator.Create(ctx, createSpec); err != nil {
		return false, err
	}
	record.Box = shape
	record.WorkspaceMode = s.WorkspaceMode()
	if err := s.Project.SaveRecord(record); err != nil {
		return true, err
	}
	if len(oldImages) > 0 {
		s.RemoveUnusedImages(ctx, oldImages...)
	}
	return true, nil
}

func (s *Session) promptBoxDriftRecreate(existing, desired *state.BoxShape) bool {
	drifts := DescribeShapeDrift(existing, desired)
	if len(drifts) == 0 {
		return false
	}
	if s.Console().StdinIsTerminal() {
		for _, drift := range drifts {
			s.Console().Warn("%s", drift)
		}
		if s.Console().Confirm(fmt.Sprintf("recreate %s now?", s.BoxName)) {
			return true
		}
		s.Console().Progress("keeping the existing box. Run `prison up --recreate` later to apply")
		return false
	}
	for _, drift := range drifts {
		s.Console().Warn("%s. Run `prison up --recreate`", drift)
	}
	return false
}

func (s *Session) deleteExistingBox(
	ctx context.Context, record *state.ProjectRecord, box isolator.BoxInfo,
) ([]string, error) {
	var oldImages []string
	if box.Image != "" {
		oldImages = append(oldImages, box.Image)
	}
	if record.Box != nil && record.Box.Image != "" {
		oldImages = append(oldImages, record.Box.Image)
	}
	s.Console().Progress("recreating %s", s.BoxName)
	s.UnpublishPorts(ctx, s.BoxName)
	_ = s.Isolator.Stop(ctx, s.BoxName)
	if err := s.Isolator.Delete(ctx, s.BoxName); err != nil {
		current, lookupErr := s.Isolator.Box(ctx, s.BoxName)
		if lookupErr != nil || current.Exists {
			return nil, err
		}
	}
	record.Box = nil
	record.SetupSignature = ""
	if err := s.Project.SaveRecord(record); err != nil {
		return nil, err
	}
	return oldImages, nil
}
