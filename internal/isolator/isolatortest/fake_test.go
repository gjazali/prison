package isolatortest

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/fstest"

	"prison/internal/isolator"
)

func TestFakeBoxImageAndBuilderLifecycle(t *testing.T) {
	ctx := context.Background()
	fake := New()
	fake.BuilderPresent = true

	if err := fake.Create(ctx, isolator.CreateSpec{
		Name:    "box-a",
		Image:   "prison/box:1",
		Network: "prison",
	}); err != nil {
		t.Fatalf("Create = %v", err)
	}
	box, err := fake.Box(ctx, "box-a")
	if err != nil || !box.Exists || !box.Running || box.Image != "prison/box:1" {
		t.Fatalf("Box = %+v, %v", box, err)
	}
	if err := fake.Stop(ctx, "box-a"); err != nil {
		t.Fatalf("Stop = %v", err)
	}
	if err := fake.Start(ctx, "box-a"); err != nil {
		t.Fatalf("Start = %v", err)
	}
	if err := fake.Delete(ctx, "box-a"); err != nil {
		t.Fatalf("Delete = %v", err)
	}
	if !slices.Equal(fake.StoppedBoxes, []string{"box-a"}) ||
		!slices.Equal(fake.StartedBoxes, []string{"box-a"}) ||
		!slices.Equal(fake.DeletedBoxes, []string{"box-a"}) {
		t.Fatalf("box calls = stop:%v start:%v delete:%v",
			fake.StoppedBoxes, fake.StartedBoxes, fake.DeletedBoxes)
	}

	if err := fake.Build(ctx, isolator.BuildSpec{
		Tag:       "prison/base:1",
		ContextFS: fstest.MapFS{"Dockerfile": {Data: []byte("FROM scratch\n")}},
	}); err != nil {
		t.Fatalf("Build = %v", err)
	}
	if content, ok := fake.BuiltFile("prison/base:1/Dockerfile"); !ok || content != "FROM scratch\n" {
		t.Fatalf("BuiltFile = %q, %v", content, ok)
	}
	if err := fake.ComposeImage(ctx, "prison/box:1", "prison/base:1", nil); err != nil {
		t.Fatalf("ComposeImage = %v", err)
	}
	if !slices.Equal(fake.ImageList(), []string{"prison/base:1", "prison/box:1"}) {
		t.Fatalf("ImageList = %v", fake.ImageList())
	}

	if err := isolator.ReleaseBuilder(ctx, fake); err != nil || fake.ReleasedCount != 1 {
		t.Fatalf("ReleaseBuilder = %v, count=%d", err, fake.ReleasedCount)
	}
	deleted, err := isolator.DeleteBuilder(ctx, fake)
	if err != nil || !deleted || fake.DeletedBuilder != 1 {
		t.Fatalf("DeleteBuilder = %v, %v, count=%d", deleted, err, fake.DeletedBuilder)
	}

	fake.Fail["Require"] = errors.New("boom")
	if err := fake.Require(ctx); err == nil {
		t.Fatal("Require with Fail entry = nil, want error")
	}

	fake.Fail["Build"] = errors.New("build boom")
	if err := fake.Build(ctx, isolator.BuildSpec{
		Tag:       "prison/box:failed",
		ContextFS: fstest.MapFS{"Dockerfile": {Data: []byte("FROM scratch\n")}},
	}); err == nil {
		t.Fatal("Build with Fail entry = nil, want error")
	}
	if _, ok := fake.BuiltFile("prison/box:failed/Dockerfile"); ok || fake.HasImage("prison/box:failed") {
		t.Fatalf("failed Build mutated state: built=%v images=%v", fake.BuiltFiles, fake.ImageList())
	}

	fake.Fail["Exec"] = errors.New("exec boom")
	if _, err := fake.Exec(ctx, isolator.ExecSpec{Box: "box-a"}); err == nil {
		t.Fatal("Exec with Fail entry = nil, want error")
	}
	if len(fake.ExecSpecs) != 0 {
		t.Fatalf("failed Exec appended ExecSpecs: %+v", fake.ExecSpecs)
	}
}
