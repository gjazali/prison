package firecracker

import (
	"bytes"
	"compress/gzip"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"prison/internal/isolator"
	"prison/internal/isolator/vmdriver"
	"prison/internal/ocilayout"
)

type recordedBuild struct {
	arguments []string
}

func buildDriver(t *testing.T) (*Driver, *[]recordedBuild) {
	t.Helper()
	driver := New(Options{StateDirectory: t.TempDir()})
	driver.getenv = func(name string) string {
		if name == builderHostVariable {
			return "unix:///run/test/buildkitd.sock"
		}
		return ""
	}
	var builds []recordedBuild
	driver.run = func(ctx context.Context, command vmdriver.Command) (int, error) {
		if command.Name != buildctlBinary {
			t.Fatalf("command = %s, want %s", command.Name, buildctlBinary)
		}
		builds = append(builds, recordedBuild{arguments: command.Arguments})
		output := argumentAfter(command.Arguments, "--output")
		destination := optionValue(output, "dest")
		if strings.HasPrefix(output, "type=oci") {
			index := `{"manifests":[{"digest":"sha256:` +
				strings.Repeat("a", 64) + `"}]}`
			writeFile(t, filepath.Join(destination, "index.json"), index)
		} else {
			writeFile(t, filepath.Join(destination, vmdriver.BoxDiskFile), "ext4")
		}
		return 0, nil
	}
	return driver, &builds
}

func argumentAfter(arguments []string, flag string) string {
	for index, argument := range arguments[:len(arguments)-1] {
		if argument == flag {
			return arguments[index+1]
		}
	}
	return ""
}

func optionValue(options, key string) string {
	for _, option := range strings.Split(options, ",") {
		if value, found := strings.CutPrefix(option, key+"="); found {
			return value
		}
	}
	return ""
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestBuildStoresTheLayout(t *testing.T) {
	driver, builds := buildDriver(t)
	ctx := context.Background()
	spec := isolator.BuildSpec{
		Tag:     "prison-base:abc",
		Context: "/tmp/context",
		Args:    map[string]string{"UID": "501", "PRISON_FOUNDATION": "x"},
		Output:  &bytes.Buffer{},
	}
	if err := driver.Build(ctx, spec); err != nil {
		t.Fatalf("Build = %v, want nil", err)
	}
	present, err := driver.ImageExists(ctx, "prison-base:abc")
	if err != nil || !present {
		t.Fatalf("ImageExists = %v, %v, want true", present, err)
	}
	arguments := strings.Join((*builds)[0].arguments, " ")
	for _, want := range []string{
		"--addr unix:///run/test/buildkit",
		"--local dockerfile=/tmp/context --opt filename=Dockerfile",
		"build-arg:PRISON_FOUNDATION=x --opt build-arg:UID=501",
		",name=prison-base:abc",
	} {
		if !strings.Contains(arguments, want) {
			t.Errorf("arguments = %q, want %q", arguments, want)
		}
	}
	if strings.Contains(arguments, "--oci-layout") {
		t.Errorf("arguments = %q, want no named context", arguments)
	}
}

func TestBuildUsesStoredImagesAsNamedContexts(t *testing.T) {
	driver, builds := buildDriver(t)
	ctx := context.Background()
	base := isolator.BuildSpec{Tag: "prison-base:abc", Context: "/tmp/base"}
	if err := driver.Build(ctx, base); err != nil {
		t.Fatalf("Build(base) = %v, want nil", err)
	}
	inmate := isolator.BuildSpec{
		Tag:        "prison-box:def",
		Context:    "/tmp/inmate",
		Dockerfile: "images/Dockerfile",
		Args:       map[string]string{"PRISON_BASE": "prison-base:abc"},
		NoCache:    true,
	}
	if err := driver.Build(ctx, inmate); err != nil {
		t.Fatalf("Build(inmate) = %v, want nil", err)
	}
	arguments := strings.Join((*builds)[1].arguments, " ")
	for _, want := range []string{
		"--no-cache",
		"--local dockerfile=/tmp/inmate/images --opt filename=Dockerfile",
		"--oci-layout image1=" + driver.vm.LayoutPath("prison-base:abc"),
		"context:prison-base:abc=oci-layout://image1@sha256:aaaa",
	} {
		if !strings.Contains(arguments, want) {
			t.Errorf("arguments = %q, want %q", arguments, want)
		}
	}
}

func TestBuildFailureKeepsThePreviousLayout(t *testing.T) {
	driver, _ := buildDriver(t)
	ctx := context.Background()
	spec := isolator.BuildSpec{Tag: "prison-base:abc", Context: "/tmp/base"}
	if err := driver.Build(ctx, spec); err != nil {
		t.Fatalf("Build = %v, want nil", err)
	}
	driver.run = func(context.Context, vmdriver.Command) (int, error) {
		return 1, nil
	}
	err := driver.Build(ctx, spec)
	if err == nil || !strings.Contains(err.Error(), "cannot build image") {
		t.Fatalf("Build = %v, want error", err)
	}
	present, _ := driver.ImageExists(ctx, "prison-base:abc")
	if !present {
		t.Error("ImageExists = false after a failed rebuild, want true")
	}
	entries, err := os.ReadDir(driver.vm.ImageDirectory("prison-base:abc"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "build-") {
			t.Errorf("leftover staging directory %s after failed build", entry.Name())
		}
	}
}

func TestEnsureDiskPacksOnce(t *testing.T) {
	driver, builds := buildDriver(t)
	ctx := context.Background()
	spec := isolator.BuildSpec{Tag: "prison-box:def", Context: "/tmp/box"}
	if err := driver.Build(ctx, spec); err != nil {
		t.Fatalf("Build = %v, want nil", err)
	}
	for range 2 {
		disk, err := driver.ensureDisk(ctx, "prison-box:def", &bytes.Buffer{})
		if err != nil {
			t.Fatalf("ensureDisk = %v, want nil", err)
		}
		if disk != driver.vm.DiskPath("prison-box:def") {
			t.Errorf("ensureDisk = %s, want %s", disk,
				driver.vm.DiskPath("prison-box:def"))
		}
	}
	if len(*builds) != 2 {
		t.Fatalf("builds = %d, want 2", len(*builds))
	}
	arguments := strings.Join((*builds)[1].arguments, " ")
	if !strings.Contains(arguments, "context:prison-box:def=oci-layout://") ||
		!strings.Contains(arguments, "--output type=local,dest=") {
		t.Errorf("arguments = %q, want a local export of the box", arguments)
	}
	if err := driver.Build(ctx, spec); err != nil {
		t.Fatalf("Build = %v, want nil", err)
	}
	if _, err := os.Stat(driver.vm.DiskPath("prison-box:def")); err == nil {
		t.Error("Stat(disk) after Build = nil error, want not exist")
	}
}

func TestEnsureDiskNeedsTheImage(t *testing.T) {
	driver, _ := buildDriver(t)
	_, err := driver.ensureDisk(context.Background(), "prison-box:none", nil)
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("ensureDisk = %v, want error", err)
	}
}

func TestBuilderAddress(t *testing.T) {
	driver := New(Options{StateDirectory: t.TempDir()})
	environment := map[string]string{"XDG_RUNTIME_DIR": "/run/user/501"}
	existing := map[string]bool{}
	driver.getenv = func(name string) string { return environment[name] }
	driver.fileExists = func(path string) bool { return existing[path] }

	if _, err := driver.builderAddress(); err == nil {
		t.Error("builderAddress = nil error with no socket, want error")
	}
	existing["/run/buildkit/buildkitd.sock"] = true
	address, _ := driver.builderAddress()
	if address != "unix:///run/buildkit/buildkitd.sock" {
		t.Errorf("builderAddress = %q, want the system socket", address)
	}
	existing["/run/user/501/buildkit/buildkitd.sock"] = true
	address, _ = driver.builderAddress()
	if address != "unix:///run/user/501/buildkit/buildkitd.sock" {
		t.Errorf("builderAddress = %q, want the rootless socket", address)
	}
	environment[builderHostVariable] = "tcp://builder:1234"
	address, _ = driver.builderAddress()
	if address != "tcp://builder:1234" {
		t.Errorf("builderAddress = %q, want BUILDKIT_HOST", address)
	}
}

func TestKernelPathUnpacksOnce(t *testing.T) {
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	writer.Write([]byte("kernel image"))
	writer.Close()
	kernel := fstest.MapFS{
		kernelArchiveName(): {Data: compressed.Bytes()},
		kernelVersionFile:   {Data: []byte("6.18.54\n")},
	}
	driver := New(Options{StateDirectory: t.TempDir(), Kernel: kernel})
	path, err := driver.kernelPath()
	if err != nil {
		t.Fatalf("kernelPath = %v, want nil", err)
	}
	if !strings.Contains(path, "6.18.54-") {
		t.Errorf("kernelPath = %s, want the version in the path", path)
	}
	content, err := os.ReadFile(path)
	if err != nil || string(content) != "kernel image" {
		t.Errorf("kernel content = %q, %v, want \"kernel image\"", content,
			err)
	}
	again, err := driver.kernelPath()
	if err != nil || again != path {
		t.Errorf("kernelPath again = %s, %v, want %s", again, err, path)
	}
}

func TestKernelPathWithoutKernel(t *testing.T) {
	driver := New(Options{StateDirectory: t.TempDir(), Kernel: fstest.MapFS{}})
	_, err := driver.kernelPath()
	if err == nil || !strings.Contains(err.Error(), "make kernel") {
		t.Errorf("kernelPath = %v, want a `make kernel` error", err)
	}
}

func TestListAndDeleteImages(t *testing.T) {
	driver, _ := buildDriver(t)
	ctx := context.Background()
	for _, tag := range []string{"prison/base:aaa", "prison/box:bbb"} {
		if err := driver.Build(ctx, isolator.BuildSpec{Tag: tag, Context: "/tmp/ctx"}); err != nil {
			t.Fatalf("Build(%s): %v", tag, err)
		}
	}
	// Legacy directory with no `tag` file falls back to directory prefix decoding.
	legacyDir := filepath.Join(driver.vm.ImagesDirectory(), "prison_box_legacy123")
	writeFile(t, filepath.Join(legacyDir, ocilayout.LayoutDirectory, "index.json"),
		`{"manifests":[{"digest":"sha256:`+strings.Repeat("b", 64)+`"}]}`)

	got, err := driver.ListImages(ctx)
	if err != nil {
		t.Fatalf("ListImages: %v", err)
	}
	want := "prison/base:aaa prison/box:bbb prison/box:legacy123"
	if strings.Join(got, " ") != want {
		t.Fatalf("ListImages = %v, want %s", got, want)
	}

	if err := driver.DeleteImage(ctx, "prison/box:bbb"); err != nil {
		t.Fatalf("DeleteImage: %v", err)
	}
	present, err := driver.ImageExists(ctx, "prison/box:bbb")
	if err != nil || present {
		t.Errorf("ImageExists after DeleteImage = %v, %v, want false, nil", present, err)
	}

	if _, ok := any(driver).(isolator.BuilderLifecycle); ok {
		t.Error("firecracker Driver implements BuilderLifecycle, want false")
	}
	deleted, err := isolator.DeleteBuilder(ctx, driver)
	if err != nil || deleted {
		t.Errorf("DeleteBuilder = %v, %v, want false, nil", deleted, err)
	}
}

func TestBuildUsesLocalBuildKitCacheWhenConfigured(t *testing.T) {
	driver, builds := buildDriver(t)
	cacheRoot := t.TempDir()
	driver.getenv = func(name string) string {
		switch name {
		case builderHostVariable:
			return "unix:///run/test/buildkitd.sock"
		case buildCacheVariable:
			return cacheRoot
		default:
			return ""
		}
	}
	contextDirectory := t.TempDir()
	writeFile(t, filepath.Join(contextDirectory, "Dockerfile"),
		"FROM debian:bookworm-slim\nRUN echo cached\n")

	ctx := context.Background()
	spec := isolator.BuildSpec{
		Tag:     "prison-base:cached",
		Context: contextDirectory,
		Output:  &bytes.Buffer{},
	}
	if err := driver.Build(ctx, spec); err != nil {
		t.Fatalf("first Build = %v, want nil", err)
	}
	firstArguments := (*builds)[0].arguments
	exportValue := argumentAfter(firstArguments, "--export-cache")
	if !strings.HasPrefix(exportValue, "type=local,dest="+cacheRoot+"/") ||
		!strings.HasSuffix(exportValue, ",mode=max") {
		t.Fatalf("--export-cache = %q, want local max export under %s",
			exportValue, cacheRoot)
	}
	if argumentAfter(firstArguments, "--import-cache") != "" {
		t.Errorf("first Build passed --import-cache before index.json existed")
	}

	cacheDirectory := optionValue(exportValue, "dest")
	writeFile(t, filepath.Join(cacheDirectory, "index.json"), `{"manifests":[]}`)

	if err := driver.Build(ctx, spec); err != nil {
		t.Fatalf("second Build = %v, want nil", err)
	}
	secondArguments := (*builds)[1].arguments
	importValue := argumentAfter(secondArguments, "--import-cache")
	if importValue != "type=local,src="+cacheDirectory {
		t.Errorf("--import-cache = %q, want type=local,src=%s",
			importValue, cacheDirectory)
	}
	if argumentAfter(secondArguments, "--export-cache") != "" {
		t.Errorf("second Build passed --export-cache on an existing cache hit")
	}

	noCacheSpec := spec
	noCacheSpec.NoCache = true
	if err := driver.Build(ctx, noCacheSpec); err != nil {
		t.Fatalf("NoCache Build = %v, want nil", err)
	}
	thirdArguments := (*builds)[2].arguments
	if argumentAfter(thirdArguments, "--import-cache") != "" ||
		argumentAfter(thirdArguments, "--export-cache") != "" {
		t.Errorf("NoCache Build arguments = %v, want no cache flags",
			thirdArguments)
	}

	// Changing a build arg changes the cache key.
	argSpec := spec
	argSpec.Args = map[string]string{"PRISON_BASE": "prison/base:v2"}
	if err := driver.Build(ctx, argSpec); err != nil {
		t.Fatalf("arg Build = %v, want nil", err)
	}
	argCacheDir := optionValue(argumentAfter((*builds)[3].arguments, "--export-cache"), "dest")
	if argCacheDir == "" || argCacheDir == cacheDirectory {
		t.Errorf("arg cache dir = %q, want different from %q", argCacheDir, cacheDirectory)
	}

	// Changing a file in the context directory changes the cache key.
	writeFile(t, filepath.Join(contextDirectory, "extra.txt"), "v1")
	if err := driver.Build(ctx, spec); err != nil {
		t.Fatalf("context Build = %v, want nil", err)
	}
	ctxCacheDir := optionValue(argumentAfter((*builds)[4].arguments, "--export-cache"), "dest")
	if ctxCacheDir == "" || ctxCacheDir == cacheDirectory {
		t.Errorf("context cache dir = %q, want different from %q", ctxCacheDir, cacheDirectory)
	}

	// Changing the referenced base image layout digest changes the cache key.
	baseDir := driver.vm.LayoutPath("prison/base:v2")
	writeFile(t, filepath.Join(baseDir, "index.json"),
		`{"manifests":[{"digest":"sha256:`+strings.Repeat("1", 64)+`"}]}`)
	if err := driver.Build(ctx, argSpec); err != nil {
		t.Fatalf("base v1 Build = %v, want nil", err)
	}
	baseCache1 := optionValue(argumentAfter((*builds)[5].arguments, "--export-cache"), "dest")
	writeFile(t, filepath.Join(baseDir, "index.json"),
		`{"manifests":[{"digest":"sha256:`+strings.Repeat("2", 64)+`"}]}`)
	if err := driver.Build(ctx, argSpec); err != nil {
		t.Fatalf("base v2 Build = %v, want nil", err)
	}
	baseCache2 := optionValue(argumentAfter((*builds)[6].arguments, "--export-cache"), "dest")
	if baseCache1 == "" || baseCache2 == "" || baseCache1 == baseCache2 {
		t.Errorf("base digest cache dirs = %q and %q, want distinct", baseCache1, baseCache2)
	}
}

func TestBuildSupportsContextFS(t *testing.T) {
	driver, builds := buildDriver(t)
	var seenContext string
	origRun := driver.run
	driver.run = func(ctx context.Context, command vmdriver.Command) (int, error) {
		for _, arg := range command.Arguments {
			if value, ok := strings.CutPrefix(arg, "context="); ok {
				seenContext = value
				data, err := os.ReadFile(filepath.Join(value, "Dockerfile"))
				if err != nil || string(data) != "FROM scratch\n" {
					t.Errorf("staged Dockerfile = %q, %v", data, err)
				}
			}
		}
		return origRun(ctx, command)
	}
	spec := isolator.BuildSpec{
		Tag:       "prison-base:fs",
		ContextFS: fstest.MapFS{"Dockerfile": {Data: []byte("FROM scratch\n")}},
	}
	if err := driver.Build(t.Context(), spec); err != nil {
		t.Fatalf("Build(ContextFS) = %v, want nil", err)
	}
	if len(*builds) != 1 || seenContext == "" {
		t.Fatalf("builds = %d, seenContext = %q", len(*builds), seenContext)
	}
	if _, err := os.Stat(seenContext); !os.IsNotExist(err) {
		t.Errorf("staged context %s still exists after Build", seenContext)
	}
}

func TestEnsureDiskConcurrentPacksOnce(t *testing.T) {
	driver, _ := buildDriver(t)
	ctx := context.Background()
	if err := driver.Build(ctx, isolator.BuildSpec{
		Tag:     "prison-box:conc",
		Context: "/tmp/box",
	}); err != nil {
		t.Fatalf("Build = %v", err)
	}
	var packCalls atomic.Int32
	origRun := driver.run
	driver.run = func(ctx context.Context, command vmdriver.Command) (int, error) {
		packCalls.Add(1)
		time.Sleep(40 * time.Millisecond)
		return origRun(ctx, command)
	}

	const workers = 4
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := driver.ensureDisk(ctx, "prison-box:conc", &bytes.Buffer{})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("ensureDisk error: %v", err)
		}
	}
	if got := packCalls.Load(); got != 1 {
		t.Fatalf("pack calls = %d, want 1", got)
	}
}
