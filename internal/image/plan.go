package image

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"strings"

	"prison/internal/plugin"
)

const shortHashLength = 12

// guestBinaryName must be in the base image context. `make build` puts it
// there before the assets are embedded.
const guestBinaryName = "prison-guest"

// ShortHash ends each part with a NUL byte so that different part lists
// give different hashes.
func ShortHash(parts ...string) string {
	digest := sha256.New()
	for _, part := range parts {
		digest.Write([]byte(part))
		digest.Write([]byte{0})
	}
	return hex.EncodeToString(digest.Sum(nil))[:shortHashLength]
}

type Step struct {
	Tag         string
	Context     fs.FS
	Dockerfile  string
	Args        map[string]string
	NoCache     bool
	Description string
}

type ComposeSpec struct {
	Tag        string
	BaseTag    string
	InmateTags []string
}

type Plan struct {
	Foundation string
	Steps      []Step
	Compose    *ComposeSpec
	Final      string
}

func NewPlan(
	assets fs.FS,
	baseDir string,
	inmates []*plugin.Inmate,
	foundation string,
	hostUID int,
	revisions map[string]int,
) (*Plan, error) {
	if assets == nil {
		return nil, errors.New("cannot read the base image context: assets are nil")
	}
	baseContext, err := fs.Sub(assets, baseDir)
	if err != nil {
		return nil, fmt.Errorf(
			"cannot read the base image context %s: %w", baseDir, err)
	}
	baseTree, err := plugin.TreeHash(baseContext)
	if err != nil {
		return nil, fmt.Errorf(
			"cannot hash the base image context %s: %w", baseDir, err)
	}
	baseHash := ShortHash(foundation, strconv.Itoa(hostUID), baseTree)
	baseTag := BaseRepository + ":" + baseHash
	plan := &Plan{
		Foundation: foundation,
		Steps: []Step{{
			Tag:     baseTag,
			Context: baseContext,
			Args: map[string]string{
				"PRISON_FOUNDATION": foundation,
				"UID":               strconv.Itoa(hostUID),
			},
			Description: "base on " + foundation,
		}},
	}
	ordered := slices.Clone(inmates)
	slices.SortStableFunc(ordered, func(first, second *plugin.Inmate) int {
		return cmp.Compare(first.Name, second.Name)
	})
	if len(ordered) == 0 {
		plan.Final = baseTag
		return plan, nil
	}

	inmateTags := make([]string, 0, len(ordered))
	finalParts := make([]string, 0, 1+len(ordered))
	finalParts = append(finalParts, baseHash)
	for _, inmate := range ordered {
		if inmate.FS == nil {
			return nil, fmt.Errorf("inmate %s has no image context", inmate.Name)
		}
		tree, err := plugin.TreeHash(inmate.FS)
		if err != nil {
			return nil, fmt.Errorf(
				"cannot hash the inmate %s: %w", inmate.Name, err)
		}
		parts := []string{baseHash, inmate.Name, tree}
		args := map[string]string{"PRISON_BASE": baseTag}
		noCache := false
		if inmate.Version != "" && inmate.Version != "latest" {
			parts = append(parts, "version="+inmate.Version)
			if inmate.Image.VersionArg != "" {
				args[inmate.Image.VersionArg] = inmate.Version
			}
		}
		if !inmate.IsPinnedVersion() {
			if revision := revisions[inmate.Name]; revision > 0 {
				parts = append(parts, "rev="+strconv.Itoa(revision))
				noCache = true
			}
		}
		inmateHash := ShortHash(parts...)
		tag := InmateRepository + ":" + inmateHash
		description := "layer for " + inmate.Name
		if inmate.Version != "" {
			description += " (" + inmate.Version + ")"
		}
		plan.Steps = append(plan.Steps, Step{
			Tag:         tag,
			Context:     inmate.FS,
			Dockerfile:  inmate.Image.Dockerfile,
			Args:        args,
			NoCache:     noCache,
			Description: description,
		})
		inmateTags = append(inmateTags, tag)
		finalParts = append(finalParts, inmateHash)
	}
	finalTag := BoxRepository + ":" + ShortHash(finalParts...)
	plan.Compose = &ComposeSpec{
		Tag:        finalTag,
		BaseTag:    baseTag,
		InmateTags: inmateTags,
	}
	plan.Final = finalTag
	return plan, nil
}

func GuestBinaryPresent(assets fs.FS, baseDir string) bool {
	return contextHasGuestBinary(assets, path.Join(baseDir, guestBinaryName))
}

func contextHasGuestBinary(fsys fs.FS, name string) bool {
	info, err := fs.Stat(fsys, name)
	return err == nil && info.Mode().IsRegular()
}

func isBaseStep(step Step) bool {
	return strings.HasPrefix(step.Tag, BaseRepository+":")
}
