package checkpoint

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// buildMergeFixture covers every row of the merge decision table. HEAD is
// `0001`.
func buildMergeFixture(t *testing.T) *Store {
	t.Helper()
	store := newTestStore(t)
	writeProjectFile(t, store, "t.txt", "base\n", 0o644)
	writeProjectFile(t, store, "gone.txt", "bye\n", 0o644)
	writeProjectFile(t, store, "o.txt", "base\n", 0o644)
	writeProjectFile(t, store, "c.txt", "a\nb\nc\n", 0o644)
	writeProjectFile(t, store, "same.txt", "s\n", 0o644)
	writeProjectFile(t, store, "m.txt", "1\n2\n3\n4\n5\n", 0o644)
	writeProjectFile(t, store, "de1.txt", "one\n", 0o644)
	writeProjectFile(t, store, "de2.txt", "two\n", 0o644)
	linkProject(t, store, "sl", "a")
	writeProjectFile(t, store, "b.bin", "\x00base", 0o644)
	writeProjectFile(t, store, "k", "kind\n", 0o644)
	writeProjectFile(t, store, "mode1.sh", "#!/bin/sh\n", 0o644)
	writeProjectFile(t, store, "mode2.sh", "x\n", 0o644)
	writeProjectFile(t, store, "mode3.sh", "1\n2\n3\n4\n5\n", 0o644)
	mkdirProject(t, store, "olddir")
	writeProjectFile(t, store, "untouched.txt", "u\n", 0o644)
	mustTake(t, store, "base")

	writeProjectFile(t, store, "t.txt", "theirs\n", 0o644)
	writeProjectFile(t, store, "added.txt", "added\n", 0o644)
	removeProject(t, store, "gone.txt")
	writeProjectFile(t, store, "c.txt", "a\nb2\nc\n", 0o644)
	writeProjectFile(t, store, "same.txt", "S\n", 0o644)
	writeProjectFile(t, store, "m.txt", "1\n2\n3\n4\nfive\n", 0o644)
	writeProjectFile(t, store, "de1.txt", "one edited\n", 0o644)
	removeProject(t, store, "de2.txt")
	removeProject(t, store, "sl")
	linkProject(t, store, "sl", "c")
	writeProjectFile(t, store, "b.bin", "\x00theirs", 0o644)
	removeProject(t, store, "k")
	linkProject(t, store, "k", "t.txt")
	chmodProject(t, store, "mode1.sh", 0o755)
	chmodProject(t, store, "mode2.sh", 0o755)
	writeProjectFile(t, store, "mode3.sh", "1\n2\n3\n4\nfive\n", 0o700)
	removeProject(t, store, "olddir")
	writeProjectFile(t, store, "newdir/f.txt", "f\n", 0o644)
	mustTake(t, store, "theirs")

	if _, err := store.RestoreWithoutAutomaticWithOptions("0001", RestoreOptions{}); err != nil {
		t.Fatalf("RestoreWithoutAutomaticWithOptions: %v", err)
	}
	writeProjectFile(t, store, "o.txt", "ours\n", 0o644)
	writeProjectFile(t, store, "c.txt", "a\nB\nc\n", 0o644)
	writeProjectFile(t, store, "same.txt", "S\n", 0o644)
	writeProjectFile(t, store, "m.txt", "one\n2\n3\n4\n5\n", 0o644)
	removeProject(t, store, "de1.txt")
	writeProjectFile(t, store, "de2.txt", "two edited\n", 0o644)
	removeProject(t, store, "sl")
	linkProject(t, store, "sl", "b")
	writeProjectFile(t, store, "b.bin", "\x00ours", 0o644)
	removeProject(t, store, "k")
	mkdirProject(t, store, "k")
	writeProjectFile(t, store, "mode2.sh", "x\ny\n", 0o644)
	writeProjectFile(t, store, "mode3.sh", "one\n2\n3\n4\n5\n", 0o755)
	return store
}

var expectedMergeRows = map[string]string{
	"added.txt":    "added|",
	"b.bin":        "CONFLICT| (binary, contents differ, kept yours)",
	"c.txt":        "CONFLICT| (1 hunk(s))",
	"de1.txt":      "CONFLICT| (removed here, restored from the checkpoint)",
	"de2.txt":      "CONFLICT| (removed in the checkpoint, kept yours)",
	"gone.txt":     "removed|",
	"k":            "CONFLICT| (dir here, link in the checkpoint, kept yours)",
	"m.txt":        "merged|",
	"mode1.sh":     "updated|",
	"mode2.sh":     "merged|",
	"mode3.sh":     "merged| (permissions differ, kept 0755)",
	"newdir":       "added|/",
	"newdir/f.txt": "added|",
	"olddir":       "removed|/",
	"sl":           "CONFLICT| (symlink targets differ, kept yours)",
	"t.txt":        "updated|",
}

func checkMergeRows(t *testing.T, plan []MergePlanEntry) {
	t.Helper()
	seen := map[string]string{}
	previous := ""
	for _, item := range plan {
		if item.Path <= previous {
			t.Errorf("plan = %s after %s, want path order", item.Path, previous)
		}
		previous = item.Path
		seen[item.Path] = item.Label + "|" + item.Note
	}
	for path, want := range expectedMergeRows {
		if got, ok := seen[path]; !ok {
			t.Errorf("row %s = missing, want %q", path, want)
		} else if got != want {
			t.Errorf("row %s = %q, want %q", path, got, want)
		}
	}
	for path, got := range seen {
		if _, ok := expectedMergeRows[path]; !ok {
			t.Errorf("row %s = %q, want none", path, got)
		}
	}
}

func TestMergeDecisionTable(t *testing.T) {
	store := buildMergeFixture(t)
	beforeMerge, _, err := store.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}

	result, err := store.Merge("2", MergeOptions{})
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if result.BaseID != "0001" || result.TheirsID != "0002" {
		t.Errorf("Merge = base %s, theirs %s, want 0001 and 0002",
			result.BaseID, result.TheirsID)
	}
	checkMergeRows(t, result.Plan)
	if result.Merged != 10 || result.Conflicted != 6 {
		t.Errorf("Merge = %d merged, %d conflicted, want 10 and 6",
			result.Merged, result.Conflicted)
	}

	if result.Automatic != "0003" {
		t.Fatalf("Automatic = %q, want 0003", result.Automatic)
	}
	metadata, err := store.Metadata("0003")
	if err != nil || metadata.Label != "automatic, before merging 0002" {
		t.Errorf("Label = %q, %v, want %q", metadata.Label, err,
			"automatic, before merging 0002")
	}
	if !Compare(beforeMerge, mustManifest(t, store, "0003")).Empty() {
		t.Error("Compare(before, 0003) = changes, want none")
	}

	wantContents := map[string]string{
		"t.txt":        "theirs\n",
		"added.txt":    "added\n",
		"o.txt":        "ours\n",
		"same.txt":     "S\n",
		"m.txt":        "one\n2\n3\n4\nfive\n",
		"de1.txt":      "one edited\n",
		"de2.txt":      "two edited\n",
		"b.bin":        "\x00ours",
		"mode2.sh":     "x\ny\n",
		"mode3.sh":     "one\n2\n3\n4\nfive\n",
		"newdir/f.txt": "f\n",
		"c.txt": strings.Join([]string{
			"a",
			"<<<<<<< working tree",
			"B",
			"||||||| base 0001",
			"b",
			"=======",
			"b2",
			">>>>>>> checkpoint 0002",
			"c",
			"",
		}, "\n"),
	}
	for path, want := range wantContents {
		if got := readProject(t, store, path); got != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
	for _, path := range []string{"gone.txt", "olddir"} {
		if _, err := os.Lstat(filepath.Join(store.Project, path)); err == nil {
			t.Errorf("%s exists, want removed", path)
		}
	}
	if target, err := os.Readlink(
		filepath.Join(store.Project, "sl")); err != nil || target != "b" {
		t.Errorf("Readlink(sl) = %q, %v, want b", target, err)
	}
	if information, err := os.Lstat(
		filepath.Join(store.Project, "k")); err != nil || !information.IsDir() {
		t.Errorf("k = not a directory, %v, want the local directory", err)
	}
	for _, path := range []string{"mode1.sh", "mode2.sh", "mode3.sh"} {
		information, err := os.Stat(filepath.Join(store.Project, path))
		if err != nil || information.Mode().Perm() != 0o755 {
			t.Errorf("%s mode = %v, %v, want 0755",
				path, information.Mode(), err)
		}
	}
}

func TestMergeDryRunWritesNothing(t *testing.T) {
	store := buildMergeFixture(t)
	before, _, err := store.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	result, err := store.Merge("2", MergeOptions{DryRun: true})
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	checkMergeRows(t, result.Plan)
	if result.Automatic != "" {
		t.Errorf("Automatic = %q, want empty", result.Automatic)
	}
	after, _, err := store.Scan()
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if changes := Compare(before, after); !changes.Empty() {
		t.Errorf("Compare = %+v, want no changes", changes)
	}
	checkpoints, err := store.List()
	if err != nil || len(checkpoints) != 2 {
		t.Errorf("List = %d checkpoints, %v, want 2",
			len(checkpoints), err)
	}
	if got := readProject(t, store, "c.txt"); got != "a\nB\nc\n" {
		t.Errorf("c.txt = %q, want it unchanged", got)
	}
}

func TestMergeReportWording(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "t.txt", "base\n", 0o644)
	writeProjectFile(t, store, "u.txt", "u\n", 0o644)
	mustTake(t, store, "base")
	writeProjectFile(t, store, "t.txt", "theirs\n", 0o644)
	mustTake(t, store, "theirs")
	writeProjectFile(t, store, "t.txt", "base\n", 0o644)
	if err := store.SetHead("0001"); err != nil {
		t.Fatalf("SetHead: %v", err)
	}
	header := strings.Join([]string{
		"merging checkpoint 0002 into the working tree.",
		"",
		"  base   checkpoint 0001",
		"  ours   the working tree",
		"  theirs checkpoint 0002",
		"",
		"  updated        t.txt",
		"",
		"1 path(s) merged, 0 conflicted.",
	}, "\n") + "\n"

	rehearsal, err := store.Merge("2", MergeOptions{DryRun: true})
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	var output bytes.Buffer
	if err := WriteMergeReport(&output, rehearsal, rehearsal.BaseID,
		rehearsal.TheirsID, true); err != nil {
		t.Fatalf("WriteMergeReport: %v", err)
	}
	want := header + "Dry run. Nothing was written.\n"
	if output.String() != want {
		t.Errorf("WriteMergeReport =\n%s\nwant:\n%s", output.String(), want)
	}

	result, err := store.Merge("2", MergeOptions{})
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	output.Reset()
	if err := WriteMergeReport(&output, result, result.BaseID,
		result.TheirsID, false); err != nil {
		t.Fatalf("WriteMergeReport: %v", err)
	}
	want = header + "\n" +
		"checkpoint 0003 is the tree from before this merge.\n"
	if output.String() != want {
		t.Errorf("WriteMergeReport =\n%s\nwant:\n%s", output.String(), want)
	}

	again, err := store.Merge("2", MergeOptions{BaseID: "1"})
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if len(again.Plan) != 0 || again.Automatic != "" {
		t.Errorf("Merge = %+v, want an empty plan", again)
	}
	output.Reset()
	if err := WriteMergeReport(&output, again, again.BaseID, again.TheirsID,
		false); err != nil {
		t.Fatalf("WriteMergeReport: %v", err)
	}
	want = "checkpoint 0002 has no new changes\n"
	if output.String() != want {
		t.Errorf("WriteMergeReport =\n%s\nwant:\n%s", output.String(), want)
	}
}

func TestMergeConflictReportParagraph(t *testing.T) {
	store := buildMergeFixture(t)
	result, err := store.Merge("2", MergeOptions{})
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	var output bytes.Buffer
	if err := WriteMergeReport(&output, result, result.BaseID,
		result.TheirsID, false); err != nil {
		t.Fatalf("WriteMergeReport: %v", err)
	}
	text := output.String()
	for _, want := range []string{
		"  CONFLICT       c.txt (1 hunk(s))\n",
		"  merged         mode3.sh (permissions differ, kept 0755)\n",
		"10 path(s) merged, 6 conflicted.\n",
		"Edit the files to remove the conflict markers.\n",
		"checkpoint 0003 is the tree from before this merge",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("WriteMergeReport is missing %q:\n%s", want, text)
		}
	}
}

func TestMergeBaseResolution(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "t.txt", "base\n", 0o644)
	mustTake(t, store, "base")
	writeProjectFile(t, store, "t.txt", "theirs\n", 0o644)
	mustTake(t, store, "theirs")
	writeProjectFile(t, store, "t.txt", "base\n", 0o644)
	if err := store.clearHead(); err != nil {
		t.Fatalf("clearHead: %v", err)
	}

	_, err := store.Merge("2", MergeOptions{})
	if err == nil || !strings.Contains(err.Error(), "`--base <id>`") {
		t.Errorf("Merge without a base = %v, want a `--base` error", err)
	}
	_, err = store.Merge("2", MergeOptions{BaseID: "2"})
	if err == nil || !strings.Contains(err.Error(), "is the base of this tree") {
		t.Errorf("Merge with base 2 = %v, want an error", err)
	}
	result, err := store.Merge("2", MergeOptions{BaseID: "1", DryRun: true})
	if err != nil {
		t.Fatalf("Merge with --base: %v", err)
	}
	if len(result.Plan) != 1 || result.Plan[0].Label != "updated" {
		t.Errorf("Merge with --base = %+v, want t.txt updated",
			result.Plan)
	}
}

func TestPlanMergeCustomLabel(t *testing.T) {
	store := buildMergeFixture(t)
	plan, err := store.planMerge("0002", "0001", defaultOurLabel)
	if err != nil {
		t.Fatalf("planMerge: %v", err)
	}
	var conflicted *MergePlanEntry
	for index := range plan {
		if plan[index].Path == "c.txt" {
			conflicted = &plan[index]
		}
	}
	if conflicted == nil || conflicted.Action != MergeWriteLines ||
		conflicted.Lines[1] != "<<<<<<< working tree" {
		t.Errorf("planMerge c.txt = %+v, want conflict markers", conflicted)
	}
	result, err := store.Merge("2", MergeOptions{OurLabel: "my tree"})
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if !strings.Contains(readProject(t, store, "c.txt"),
		"<<<<<<< my tree\n") {
		t.Error("c.txt = no \"<<<<<<< my tree\" marker, want one")
	}
	if result.Conflicted != 6 {
		t.Errorf("Conflicted = %d, want 6", result.Conflicted)
	}
}

func TestMergeDoesNotWriteThroughALinkedDirectory(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "dir/f", "one\n", 0o644)
	mustTake(t, store, "base")
	writeProjectFile(t, store, "dir/f", "two\n", 0o644)
	mustTake(t, store, "theirs")
	if _, err := store.RestoreWithoutAutomaticWithOptions("0001", RestoreOptions{}); err != nil {
		t.Fatalf("RestoreWithoutAutomaticWithOptions: %v", err)
	}
	outside := filepath.Join(filepath.Dir(store.Project), "outside")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}
	removeProject(t, store, "dir")
	linkProject(t, store, "dir", "../outside")

	if _, err := store.Merge("0002", MergeOptions{}); err == nil {
		t.Error("Merge = nil, want an error")
	}
	if children, _ := os.ReadDir(outside); len(children) != 0 {
		t.Errorf("outside = %d entries, want none", len(children))
	}
}

func TestMergeSeparatesMissingBlobFromBinaryConflict(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "a.txt", "line1\n", 0o644)
	mustTake(t, store, "base")
	writeProjectFile(t, store, "a.txt", "theirs\n", 0o644)
	mustTake(t, store, "theirs")

	if _, err := store.RestoreWithoutAutomaticWithOptions(
		"0001", RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	writeProjectFile(t, store, "a.txt", "ours\n", 0o644)

	theirsManifest := mustManifest(t, store, "0002").Index()
	if err := os.Remove(
		mustBlobPath(t, store, theirsManifest["a.txt"].Digest)); err != nil {
		t.Fatal(err)
	}

	_, err := store.Merge("0002", MergeOptions{})
	if err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("Merge with missing theirs blob = %v, want missing error", err)
	}
	if got := readProject(t, store, "a.txt"); got != "ours\n" {
		t.Errorf("a.txt = %q, want ours preserved", got)
	}
	if checkpoints, _ := store.List(); len(checkpoints) != 2 {
		t.Errorf("List = %d checkpoints, want 2", len(checkpoints))
	}
}

func TestMergeSeparatesCorruptBaseBlobFromBinaryConflict(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "a.txt", "base\n", 0o644)
	mustTake(t, store, "base")
	writeProjectFile(t, store, "a.txt", "theirs\n", 0o644)
	mustTake(t, store, "theirs")

	if _, err := store.RestoreWithoutAutomaticWithOptions(
		"0001", RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	writeProjectFile(t, store, "a.txt", "ours\n", 0o644)

	baseManifest := mustManifest(t, store, "0001").Index()
	corrupt := append([]byte(nil), compressedBlobMagic...)
	corrupt = append(corrupt, []byte("corrupt-zlib")...)
	baseBlob := mustBlobPath(t, store, baseManifest["a.txt"].Digest)
	if err := os.WriteFile(baseBlob, corrupt, 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := store.Merge("0002", MergeOptions{})
	if err == nil || !strings.Contains(err.Error(), "a.txt") {
		t.Fatalf("Merge with corrupt base blob = %v, want error naming a.txt",
			err)
	}
}

func TestMergeInspectsTargetBlobsBeforeMutatingTree(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "a.txt", "a1\n", 0o644)
	writeProjectFile(t, store, "z.txt", "z1\n", 0o644)
	mustTake(t, store, "base")

	writeProjectFile(t, store, "a.txt", "a2\n", 0o644)
	writeProjectFile(t, store, "z.txt", "z2\n", 0o644)
	mustTake(t, store, "theirs")

	if _, err := store.RestoreWithoutAutomaticWithOptions(
		"0001", RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	theirsManifest := mustManifest(t, store, "0002").Index()
	if err := os.Remove(
		mustBlobPath(t, store, theirsManifest["z.txt"].Digest)); err != nil {
		t.Fatal(err)
	}

	_, err := store.Merge("0002", MergeOptions{})
	if err == nil || !strings.Contains(err.Error(), "z.txt") {
		t.Fatalf("Merge with missing target blob = %v, want error naming z.txt",
			err)
	}
	if got := readProject(t, store, "a.txt"); got != "a1\n" {
		t.Errorf("a.txt = %q, want a1 unchanged", got)
	}
	if got := readProject(t, store, "z.txt"); got != "z1\n" {
		t.Errorf("z.txt = %q, want z1 unchanged", got)
	}
	if checkpoints, _ := store.List(); len(checkpoints) != 2 {
		t.Errorf("List = %d checkpoints, want 2 (no automatic checkpoint)",
			len(checkpoints))
	}
}

func TestMergeProtectsBaseAndTheirsFromAutomaticPruningAtLimitOne(t *testing.T) {
	store := newTestStore(t)
	writeProjectFile(t, store, "a.txt", "1\n2\n3\n", 0o644)
	base, _, err := store.TakeWithOptions("auto base", TakeOptions{
		Automatic: true,
	})
	if err != nil {
		t.Fatalf("TakeWithOptions(base): %v", err)
	}

	writeProjectFile(t, store, "a.txt", "1\n2\nthree\n", 0o644)
	writeProjectFile(t, store, "added.txt", "from theirs\n", 0o644)
	theirs, _, err := store.TakeWithOptions("auto theirs", TakeOptions{
		Automatic: true,
	})
	if err != nil {
		t.Fatalf("TakeWithOptions(theirs): %v", err)
	}

	if _, err := store.RestoreWithoutAutomaticWithOptions(
		base.ID, RestoreOptions{}); err != nil {
		t.Fatalf("RestoreWithoutAutomaticWithOptions: %v", err)
	}
	writeProjectFile(t, store, "a.txt", "one\n2\n3\n", 0o644)

	result, err := store.Merge(theirs.ID, MergeOptions{
		BaseID:       base.ID,
		MaxAutomatic: 1,
	})
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if got := readProject(t, store, "a.txt"); got != "one\n2\nthree\n" {
		t.Errorf("a.txt = %q, want merged lines", got)
	}
	if got := readProject(t, store, "added.txt"); got != "from theirs\n" {
		t.Errorf("added.txt = %q, want from theirs", got)
	}
	for _, id := range []string{base.ID, theirs.ID, result.Automatic} {
		if _, err := store.Manifest(id); err != nil {
			t.Errorf("checkpoint %s missing after merge: %v", id, err)
		}
	}
}

func TestMergeEmptySideDoesNotAddTrailingNewline(t *testing.T) {
	if endsWithNewline(nil) || endsWithNewline([]byte{}) {
		t.Error("endsWithNewline(empty) = true, want false")
	}
	if endsWithNewline([]byte("abc")) {
		t.Error("endsWithNewline(\"abc\") = true, want false")
	}
	if !endsWithNewline([]byte("abc\n")) {
		t.Error("endsWithNewline(\"abc\\n\") = false, want true")
	}

	store := newTestStore(t)
	writeProjectFile(t, store, "f.txt", "base", 0o644)
	mustTake(t, store, "base")

	writeProjectFile(t, store, "f.txt", "theirs", 0o644)
	mustTake(t, store, "theirs")

	if _, err := store.RestoreWithoutAutomaticWithOptions(
		"0001", RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	writeProjectFile(t, store, "f.txt", "", 0o644)

	result, err := store.Merge("0002", MergeOptions{})
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if len(result.Plan) != 1 || result.Plan[0].TrailingNewline {
		t.Fatalf("Plan = %+v, want TrailingNewline=false", result.Plan)
	}
	if strings.HasSuffix(readProject(t, store, "f.txt"), "\n") {
		t.Errorf("merged f.txt ended with spurious newline: %q",
			readProject(t, store, "f.txt"))
	}
}

func TestMergeModeConflictWithoutFileBase(t *testing.T) {
	mode, note := resolveMergedMode(nil, 0o644, 0o755)
	if mode != 0o644 || note != " (permissions differ, kept 0644)" {
		t.Errorf("resolveMergedMode(nil) = %04o, %q", mode, note)
	}
	dirBase := &Entry{Kind: KindDirectory, Path: "x"}
	mode, note = resolveMergedMode(dirBase, 0o644, 0o755)
	if mode != 0o644 || note != " (permissions differ, kept 0644)" {
		t.Errorf("resolveMergedMode(dir) = %04o, %q", mode, note)
	}

	store := newTestStore(t)
	writeProjectFile(t, store, "keep.txt", "ok\n", 0o644)
	mustTake(t, store, "base")

	writeProjectFile(t, store, "script.sh", "#!/bin/sh\necho theirs\n", 0o755)
	mustTake(t, store, "theirs")

	if _, err := store.RestoreWithoutAutomaticWithOptions(
		"0001", RestoreOptions{}); err != nil {
		t.Fatal(err)
	}
	writeProjectFile(t, store, "script.sh", "#!/bin/sh\necho ours\n", 0o644)

	result, err := store.Merge("0002", MergeOptions{})
	if err != nil {
		t.Fatalf("Merge: %v", err)
	}
	if len(result.Plan) != 1 ||
		!strings.Contains(result.Plan[0].Note,
			"permissions differ, kept 0644") {
		t.Fatalf("Plan = %+v, want permissions differ note", result.Plan)
	}
	info, err := os.Stat(filepath.Join(store.Project, "script.sh"))
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Errorf("script.sh mode = %v, %v, want 0644", info.Mode(), err)
	}
}
