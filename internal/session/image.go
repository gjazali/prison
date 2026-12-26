package session

import (
	"context"

	"prison"
	"prison/internal/image"
	"prison/internal/isolator"
)

func (s *Session) ImagePlan(revisions map[string]int) (*image.Plan, error) {
	foundation, err := image.ResolveFoundation(s.Inmates, s.Overrides.Foundation)
	if err != nil {
		return nil, err
	}
	return image.NewPlan(s.Assets, prison.BaseImageDir, s.Inmates,
		foundation, s.HostUID, revisions)
}

func (s *Session) planImage(
	revisions map[string]int,
) (string, *image.Plan, error) {
	if s.Overrides.Image != "" {
		return s.Overrides.Image, nil, nil
	}
	if revisions == nil {
		var err error
		revisions, err = s.Root.InmateRevisions()
		if err != nil {
			return "", nil, err
		}
	}
	plan, err := s.ImagePlan(revisions)
	if err != nil {
		return "", nil, err
	}
	return plan.Final, plan, nil
}

func (s *Session) ensureImageKeepingBuilder(
	ctx context.Context, revisions map[string]int,
) (string, bool, error) {
	tag, plan, err := s.planImage(revisions)
	if err != nil || plan == nil {
		return tag, false, err
	}
	started, err := image.EnsureKeepingBuilder(
		ctx, s.Isolator, plan, s.Console().ErrWriter())
	if err != nil {
		if started {
			_ = isolator.ReleaseBuilder(context.WithoutCancel(ctx), s.Isolator)
		}
		return "", false, err
	}
	return tag, started, nil
}

func (s *Session) ensureImage(
	ctx context.Context, revisions map[string]int,
) (string, error) {
	tag, plan, err := s.planImage(revisions)
	if err != nil || plan == nil {
		return tag, err
	}
	if err := image.Ensure(
		ctx, s.Isolator, plan, s.Console().ErrWriter()); err != nil {
		return "", err
	}
	return tag, nil
}

func (s *Session) BuildImage(ctx context.Context) (string, error) {
	return s.ensureImage(ctx, nil)
}

func (s *Session) BuildImageWithRevisions(
	ctx context.Context, revisions map[string]int,
) (string, error) {
	return s.ensureImage(ctx, revisions)
}
