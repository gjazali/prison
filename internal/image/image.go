// Package image builds the chain of container images that a box runs on.
// Each tag holds a hash of its inputs, so an unchanged chain is not
// rebuilt.
package image

import (
	"fmt"
	"sort"
	"strings"

	"prison/internal/plugin"
)

const DefaultFoundation = "debian:bookworm-slim"

const BaseRepository = "prison/base"

const InmateRepository = "prison/inmate"

const BoxRepository = "prison/box"

func ResolveFoundation(
	inmates []*plugin.Inmate, override string,
) (string, error) {
	if override != "" {
		return override, nil
	}
	wanting := map[string][]string{}
	for _, inmate := range inmates {
		if inmate.Image.Foundation == "" {
			continue
		}
		wanting[inmate.Image.Foundation] = append(
			wanting[inmate.Image.Foundation], inmate.Name)
	}
	switch len(wanting) {
	case 0:
		return DefaultFoundation, nil
	case 1:
		for foundation := range wanting {
			return foundation, nil
		}
	}
	foundations := make([]string, 0, len(wanting))
	for foundation := range wanting {
		foundations = append(foundations, foundation)
	}
	sort.Strings(foundations)
	described := make([]string, 0, len(foundations))
	for _, foundation := range foundations {
		described = append(described, fmt.Sprintf("%s for %s",
			foundation, strings.Join(wanting[foundation], ", ")))
	}
	return "", fmt.Errorf("the inmates need different foundation images "+
		"(%s). Run them in separate projects or set PRISON_FOUNDATION",
		strings.Join(described, " and "))
}

// CanonicalTag strips an optional `docker.io/` registry prefix on managed
// tags so that planned tags and runtime references compare equal.
func CanonicalTag(reference string) string {
	trimmed := strings.TrimSpace(reference)
	if rest, ok := strings.CutPrefix(trimmed, "docker.io/"); ok &&
		(strings.HasPrefix(rest, BaseRepository+":") ||
			strings.HasPrefix(rest, InmateRepository+":") ||
			strings.HasPrefix(rest, BoxRepository+":")) {
		return rest
	}
	return trimmed
}

// IsManagedTag reports whether `reference` is a `prison/base:*`,
// `prison/inmate:*`, or `prison/box:*` image built by prison.
func IsManagedTag(reference string) bool {
	canonical := CanonicalTag(reference)
	return strings.HasPrefix(canonical, BaseRepository+":") ||
		strings.HasPrefix(canonical, InmateRepository+":") ||
		strings.HasPrefix(canonical, BoxRepository+":")
}

// IsBoxTag reports whether `reference` is a `prison/box:*` image.
func IsBoxTag(reference string) bool {
	return strings.HasPrefix(CanonicalTag(reference), BoxRepository+":")
}
