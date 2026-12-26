package image

import (
	"os"
	"slices"
	"strings"
	"testing"

	"prison/internal/isolator/isolatortest"
)

func TestEnsureBuildsEveryMissingStepAndComposes(t *testing.T) {
	plan := planFor(t, testAssets(), testInmates())
	c := isolatortest.New()
	var out strings.Builder

	if err := Ensure(t.Context(), c, plan, &out); err != nil {
		t.Fatalf("Ensure error = %v, want nil", err)
	}

	built := c.BuildTags()
	if len(built) != len(plan.Steps) {
		t.Fatalf("built %d images, want %d: %v", len(built), len(plan.Steps), built)
	}
	// Base must always build first.
	if built[0] != plan.Steps[0].Tag {
		t.Fatalf("first build = %s, want base %s", built[0], plan.Steps[0].Tag)
	}
	for _, step := range plan.Steps {
		spec, ok := c.BuildSpecByTag(step.Tag)
		if !ok {
			t.Fatalf("missing BuildSpec for %s", step.Tag)
		}
		for name, want := range step.Args {
			if spec.Args[name] != want {
				t.Errorf("%s build arg %s = %q, want %q",
					step.Tag, name, spec.Args[name], want)
			}
		}
		want := "building  " + step.Tag + " (" + step.Description + ")"
		if !strings.Contains(out.String(), want) {
			t.Errorf("output = %s, want %q", out.String(), want)
		}
	}
	if len(c.Composed) != 1 || c.Composed[0].Tag != plan.Final {
		t.Fatalf("Composed = %+v, want single compose for %s", c.Composed, plan.Final)
	}
	if !strings.Contains(out.String(), "composing "+plan.Final+" (3 inmates)") {
		t.Errorf("output missing compose line:\n%s", out.String())
	}
}

func TestEnsureSkipsPresentInmatesAndOnlyBuildsMissingOne(t *testing.T) {
	plan := planFor(t, testAssets(), testInmates())
	c := isolatortest.New()
	// Pre-populate base, codex (step 2), and gemini (step 3); only claude (step 1) is missing.
	c.AddImages(plan.Steps[0].Tag, plan.Steps[2].Tag, plan.Steps[3].Tag)
	var out strings.Builder

	if err := Ensure(t.Context(), c, plan, &out); err != nil {
		t.Fatalf("Ensure error = %v, want nil", err)
	}

	built := c.BuildTags()
	want := []string{plan.Steps[1].Tag}
	if !slices.Equal(built, want) {
		t.Fatalf("built %v, want %v (only missing inmate)", built, want)
	}
	if len(c.Composed) != 1 || c.Composed[0].Tag != plan.Final {
		t.Fatalf("Composed = %+v, want %s", c.Composed, plan.Final)
	}
	if !c.HasImage(plan.Steps[1].Tag) || !c.HasImage(plan.Final) {
		t.Errorf("expected both inmate cache and final box image preserved: %v", c.ImageList())
	}
}

func TestEnsureComposesWithoutStartingBuilderWhenAllInputsExist(t *testing.T) {
	plan := planFor(t, testAssets(), testInmates())
	c := isolatortest.New()
	for _, step := range plan.Steps {
		c.AddImages(step.Tag)
	}

	if err := Ensure(t.Context(), c, plan, nil); err != nil {
		t.Fatalf("Ensure error = %v, want nil", err)
	}
	if built := c.BuildTags(); len(built) != 0 {
		t.Errorf("built = %v, want 0 builds when all inputs exist", built)
	}
	if len(c.Composed) != 1 || c.Composed[0].Tag != plan.Final {
		t.Fatalf("Composed = %+v, want %s", c.Composed, plan.Final)
	}
	if c.ReleasedCount != 0 {
		t.Errorf("ReleaseBuilder calls = %d, want 0 (builder never started)", c.ReleasedCount)
	}
}

func TestEnsureReleasesTheBuilderOnceAfterBuilding(t *testing.T) {
	plan := planFor(t, testAssets(), testInmates())
	c := isolatortest.New()

	if err := Ensure(t.Context(), c, plan, nil); err != nil {
		t.Fatalf("Ensure error = %v, want nil", err)
	}

	if c.ReleasedCount != 1 {
		t.Fatalf("ReleaseBuilder calls = %d, want 1", c.ReleasedCount)
	}
	calls := c.CallLog()
	if calls[len(calls)-1] != "ReleaseBuilder" {
		t.Errorf("last call = %q, want ReleaseBuilder: %v",
			calls[len(calls)-1], calls)
	}
}

func TestEnsureKeepingBuilderLeavesBuilderRunning(t *testing.T) {
	plan := planFor(t, testAssets(), testInmates())
	c := isolatortest.New()

	started, err := EnsureKeepingBuilder(t.Context(), c, plan, nil)
	if err != nil {
		t.Fatalf("EnsureKeepingBuilder error = %v, want nil", err)
	}
	if !started {
		t.Error("started = false, want true")
	}
	if c.ReleasedCount != 0 {
		t.Errorf("ReleaseBuilder calls = %d, want 0", c.ReleasedCount)
	}
}

func TestEnsureKeepsTheBuilderWhenNothingIsBuilt(t *testing.T) {
	plan := planFor(t, testAssets(), testInmates())
	c := isolatortest.New()
	c.AddImages(plan.Final)

	if err := Ensure(t.Context(), c, plan, nil); err != nil {
		t.Fatalf("Ensure error = %v, want nil", err)
	}

	if c.ReleasedCount != 0 {
		t.Errorf("ReleaseBuilder calls = %d, want 0", c.ReleasedCount)
	}
}

func TestEnsureReleasesTheBuilderAfterAFailure(t *testing.T) {
	plan := planFor(t, testAssets(), testInmates())
	c := isolatortest.New()
	c.Fail["Build"] = os.ErrPermission

	if err := Ensure(t.Context(), c, plan, nil); err == nil {
		t.Fatal("Ensure error = nil, want an error")
	}

	if c.ReleasedCount != 1 {
		t.Errorf("ReleaseBuilder calls = %d, want 1", c.ReleasedCount)
	}
}

func TestEnsureReportsAnUnreleasedBuilderWithoutFailing(t *testing.T) {
	plan := planFor(t, testAssets(), testInmates())
	c := isolatortest.New()
	c.Fail["ReleaseBuilder"] = os.ErrPermission
	var out strings.Builder

	if err := Ensure(t.Context(), c, plan, &out); err != nil {
		t.Fatalf("Ensure error = %v, want nil", err)
	}

	if !strings.Contains(out.String(), "cannot stop the image builder") {
		t.Errorf("output = %s, want a builder note", out.String())
	}
}

func TestEnsurePassesContextFSWithoutTempDirectory(t *testing.T) {
	inmates := testInmates()
	plan := planFor(t, testAssets(), inmates)
	c := isolatortest.New()

	if err := Ensure(t.Context(), c, plan, nil); err != nil {
		t.Fatalf("Ensure error = %v, want nil", err)
	}

	baseTag := plan.Steps[0].Tag
	if content, _ := c.BuiltFile(baseTag + "/prison-guest"); content != "guest binary" {
		t.Errorf("base context = %v, want the guest binary", c.BuiltFiles)
	}
	if dockerfile, _ := c.BuiltFile(baseTag + "/Dockerfile"); !strings.Contains(dockerfile, "PRISON_FOUNDATION") {
		t.Error("base context has no Dockerfile, want one")
	}
	layerTag := plan.Steps[1].Tag
	if dockerfile, _ := c.BuiltFile(layerTag + "/Dockerfile"); !strings.Contains(dockerfile, inmates[0].Name) {
		t.Errorf("%s Dockerfile is wrong, want the inmate's", inmates[0].Name)
	}
	if _, present := c.BuiltFile(layerTag + "/prison-guest"); present {
		t.Error("inmate context has prison-guest, want no base files")
	}
	for _, spec := range c.BuildSpecs {
		if spec.Context != "" {
			t.Errorf("BuildSpec.Context for %s = %q, want empty (ContextFS only)",
				spec.Tag, spec.Context)
		}
	}
}

func TestEnsureRefusesABaseWithoutTheGuestBinary(t *testing.T) {
	assets := testAssets()
	delete(assets, "images/base/prison-guest")
	plan := planFor(t, assets, testInmates())
	c := isolatortest.New()

	err := Ensure(t.Context(), c, plan, nil)
	if err == nil {
		t.Fatal("Ensure error = nil, want an error")
	}
	if !strings.Contains(err.Error(), "make build") {
		t.Errorf("error = %v, want it to contain make build", err)
	}
	if len(c.BuildSpecs) != 0 {
		t.Errorf("built %d images, want 0", len(c.BuildSpecs))
	}
}

func TestEnsureStopsAtTheFirstFailure(t *testing.T) {
	plan := planFor(t, testAssets(), testInmates())
	c := isolatortest.New()
	c.Fail["Build"] = os.ErrPermission

	err := Ensure(t.Context(), c, plan, nil)
	if err == nil {
		t.Fatal("Ensure error = nil, want an error")
	}
	if !strings.Contains(err.Error(), plan.Steps[0].Tag) {
		t.Errorf("error = %v, want the image tag", err)
	}
	if built := c.BuildTags(); len(built) != 1 {
		t.Errorf("built %v, want one build", built)
	}
}

func TestEnsureReportsAnUnreadableIsolator(t *testing.T) {
	plan := planFor(t, testAssets(), testInmates())
	c := isolatortest.New()
	c.Fail["ImageExists"] = os.ErrPermission

	if err := Ensure(t.Context(), c, plan, nil); err == nil {
		t.Fatal("Ensure error = nil, want an error")
	}
	if len(c.BuildSpecs) != 0 {
		t.Errorf("built %d images, want 0", len(c.BuildSpecs))
	}
}

func TestEnsurePassesNoCacheToIsolator(t *testing.T) {
	plan, err := NewPlan(testAssets(), "images/base", testInmates(),
		DefaultFoundation, 501, map[string]int{"codex": 1})
	if err != nil {
		t.Fatal(err)
	}
	c := isolatortest.New()
	if err := Ensure(t.Context(), c, plan, nil); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	for i, step := range plan.Steps {
		spec, ok := c.BuildSpecByTag(step.Tag)
		if !ok {
			t.Fatalf("missing BuildSpec for step %d (%s)", i, step.Tag)
		}
		wantNoCache := i == 2
		if spec.NoCache != wantNoCache {
			t.Errorf("step %d (%s) NoCache = %v, want %v", i, step.Tag, spec.NoCache, wantNoCache)
		}
	}
}

func TestEnsureSkipsEarlierStepsWhenFinalExists(t *testing.T) {
	plan := planFor(t, testAssets(), testInmates())
	c := isolatortest.New()
	c.AddImages(plan.Final)

	if err := Ensure(t.Context(), c, plan, nil); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	calls := c.CallLog()
	if len(calls) != 1 || calls[0] != "ImageExists "+plan.Final {
		t.Errorf("calls = %v, want single ImageExists on final tag", calls)
	}
}
