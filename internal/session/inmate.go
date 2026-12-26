package session

import (
	"context"
	"fmt"

	"prison/internal/plugin"
	"prison/internal/state"
)

type PinnedInmate struct {
	Name    string
	Version string
}

type InmateUpdateResult struct {
	InmateName       string
	Pinned           []PinnedInmate
	RebuiltTag       string
	SkippedRebuild   bool
	BumpedOnly       bool
	NoEnabledInmates bool
	NeedsRecreate    bool
}

func (e *Environment) UpdateInmate(
	ctx context.Context,
	name, requestedRef string,
	approve func(string) bool,
) (*InmateUpdateResult, error) {
	inmate, err := e.Registry.Get(name)
	if err != nil {
		return nil, fmt.Errorf("%w. Run `prison inmate list`", err)
	}
	if inmate.Bundled && requestedRef != "" {
		return nil, fmt.Errorf(
			"the %s inmate is bundled and does not accept `--ref`",
			inmate.Name)
	}
	if !inmate.Bundled {
		if _, err := e.Registry.Update(
			ctx, inmate.Name, requestedRef, approve,
			e.Console().OutWriter()); err != nil {
			return nil, err
		}
	}

	if current, err := e.OpenCurrent(); err == nil {
		if projectInmate, enabled := current.InmateByName(inmate.Name); enabled {
			current.WarnAboutUntrustedConfiguration()
			var pinned []PinnedInmate
			var toBump []string
			if projectInmate.IsPinnedVersion() {
				pinned = append(pinned, PinnedInmate{
					Name:    projectInmate.Name,
					Version: projectInmate.Version,
				})
			} else {
				toBump = []string{inmate.Name}
			}
			result, err := current.rebuildAfterInmateUpdate(ctx, toBump)
			if err != nil {
				return nil, err
			}
			result.InmateName = inmate.Name
			result.Pinned = pinned
			return result, nil
		}
	}

	revisions, err := e.Root.InmateRevisions()
	if err != nil {
		return nil, err
	}
	nextRevisions := state.NextInmateRevisions(revisions, inmate.Name)
	if err := e.Root.SaveInmateRevisions(nextRevisions); err != nil {
		return nil, err
	}
	return &InmateUpdateResult{
		InmateName: inmate.Name,
		BumpedOnly: true,
	}, nil
}

func (s *Session) UpdateAllInmates(
	ctx context.Context, approve func(string) bool,
) (*InmateUpdateResult, error) {
	s.WarnAboutUntrustedConfiguration()
	if len(s.Inmates) == 0 {
		return &InmateUpdateResult{NoEnabledInmates: true}, nil
	}
	var pinned []PinnedInmate
	var toBump []string
	for _, inmate := range s.Inmates {
		if !inmate.Bundled {
			if _, err := s.Registry.Update(
				ctx, inmate.Name, "", approve,
				s.Console().OutWriter()); err != nil {
				return nil, err
			}
		}
		if inmate.IsPinnedVersion() {
			pinned = append(pinned, PinnedInmate{
				Name:    inmate.Name,
				Version: inmate.Version,
			})
			continue
		}
		toBump = append(toBump, inmate.Name)
	}
	var reloaded *Session
	var err error
	if s.Directory != "" {
		reloaded, err = s.Open(s.Directory)
	} else {
		reloaded, err = s.OpenProject(s.Project)
	}
	if err != nil {
		return nil, err
	}
	result, err := reloaded.rebuildAfterInmateUpdate(ctx, toBump)
	if err != nil {
		return nil, err
	}
	result.Pinned = pinned
	return result, nil
}

func (s *Session) rebuildAfterInmateUpdate(
	ctx context.Context, toBump []string,
) (*InmateUpdateResult, error) {
	revisions, err := s.Root.InmateRevisions()
	if err != nil {
		return nil, err
	}
	var previousTag string
	if previousPlan, planErr := s.ImagePlan(revisions); planErr == nil {
		previousTag = previousPlan.Final
	}
	nextRevisions := state.NextInmateRevisions(revisions, toBump...)
	if image := s.imageOverride(); image != "" {
		if len(toBump) > 0 {
			if err := s.Root.SaveInmateRevisions(nextRevisions); err != nil {
				return nil, err
			}
		}
		s.Console().Warn("PRISON_IMAGE is set to %s; skipping image rebuild",
			image)
		return &InmateUpdateResult{SkippedRebuild: true}, nil
	}
	if err := s.Isolator.Require(ctx); err != nil {
		return nil, err
	}
	tag, err := s.BuildImageWithRevisions(ctx, nextRevisions)
	if err != nil {
		return nil, err
	}
	if len(toBump) > 0 {
		if err := s.Root.SaveInmateRevisions(nextRevisions); err != nil {
			return nil, err
		}
	}
	if previousTag != "" && previousTag != tag {
		s.RemoveUnusedImages(ctx, previousTag)
	}
	return &InmateUpdateResult{
		RebuiltTag:    tag,
		NeedsRecreate: s.boxUsesDifferentImage(ctx, tag),
	}, nil
}

func (s *Session) boxUsesDifferentImage(
	ctx context.Context, tag string,
) bool {
	if s.Record == nil || s.Record.Box == nil || s.Record.Box.Image == tag {
		return false
	}
	box, err := s.Isolator.Box(ctx, s.BoxName)
	return err == nil && box.Exists
}

func (s *Session) ResolveInmateSyncTargets(
	name string,
) ([]*plugin.Inmate, error) {
	if name == "" {
		return s.Inmates, nil
	}
	inmate, enabled := s.InmateByName(name)
	if enabled {
		return []*plugin.Inmate{inmate}, nil
	}
	known, lookupErr := s.Registry.Get(name)
	if lookupErr == nil {
		return nil, fmt.Errorf("%s is not enabled in this project. Add it to "+
			"`inmates` under [prison] in %s and run `prison trust`, or add "+
			"it to %s",
			known.Name, ProjectConfigFileName, s.Root.ConfigFile())
	}
	return nil, fmt.Errorf("%w. Run `prison inmate list`", lookupErr)
}
