package workspacedef

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/filelock"
)

const sample = `{
  "format_version": 1,
  "projects": [
    {
      "id": "ply",
      "name": "Ply",
      "wrapper": "ply",
      "repos": [{"id": "ply", "path": "ply/main"}]
    },
    {"id": "app", "name": "App", "wrapper": "app", "repos": [{"id": "app", "path": "app/main"}]}
  ]
}
`

func writeRoot(t *testing.T, contents string) string {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".ply"), 0o755); err != nil {
		t.Fatal(err)
	}
	if contents != "" {
		if err := os.WriteFile(filepath.Join(root, File), []byte(contents), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

type fileState struct {
	raw   []byte
	mtime time.Time
}

func stateOf(t *testing.T, root string) fileState {
	t.Helper()
	path := filepath.Join(root, File)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fileState{raw: raw, mtime: info.ModTime()}
}

func (s fileState) requireSame(t *testing.T, root string) {
	t.Helper()
	now := stateOf(t, root)
	if !bytes.Equal(now.raw, s.raw) || !now.mtime.Equal(s.mtime) {
		t.Fatalf("definitions changed:\n%s", now.raw)
	}
}

func requireKind(t *testing.T, err error, kind Kind) {
	t.Helper()
	var typed *Error
	if !errors.As(err, &typed) || typed.Kind != kind {
		t.Fatalf("error %v, want kind %s", err, kind)
	}
}

func basisOf(t *testing.T, root string) string {
	t.Helper()
	_, digest, err := Read(root)
	if err != nil {
		t.Fatal(err)
	}
	return digest
}

func addRepo(project, id, path string) func(*Definitions) (bool, error) {
	return func(d *Definitions) (bool, error) { return AddRepo(d, project, id, path, "", "") }
}

func accept(Definitions) error { return nil }

func TestReadAbsentAndPresent(t *testing.T) {
	defs, digest, err := Read(writeRoot(t, ""))
	if defs != nil || digest != Absent || err != nil {
		t.Fatalf("absent: %v %q %v", defs, digest, err)
	}
	root := writeRoot(t, sample)
	defs, digest, err = Read(root)
	if err != nil {
		t.Fatal(err)
	}
	if digest != fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(sample))) {
		t.Fatalf("digest %s", digest)
	}
	if len(defs.Projects) != 2 || defs.Projects[1].Repos[0].Path != "app/main" {
		t.Fatalf("decoded %+v", defs)
	}
}

func TestUpdatePreservesUnknownFields(t *testing.T) {
	raw := `{
		"format_version": 1,
		"extra": [null, 9007199254740993, {"x":true}],
		"projects": [{
			"id":"ply", "name":"Ply", "wrapper":"ply", "extra":"project",
			"repos":[{"id":"ply", "path":"ply/main", "extra":"repo"}],
			"companions":[{"role":"docs", "path":"docs", "extra":"companion"}],
			"knowledge":{"repo":"ply", "path":"knowledge", "extra":"knowledge"},
			"agents":[{"name":"planner", "extra":"agent",
				"handoff":{"file":"next.md", "form":"status_line", "extra":"handoff"}}]
		}]
	}`
	root := writeRoot(t, raw)
	basis := basisOf(t, root)
	result, err := Update(root, basis, func(d *Definitions) (bool, error) {
		return MoveRepo(d, "ply", "ply", "moved", "ply/moved", "")
	}, accept)
	if err != nil || !result.Changed {
		t.Fatalf("update = %+v, %v", result, err)
	}
	file := stateOf(t, root).raw
	var got any
	decoder := json.NewDecoder(bytes.NewReader(file))
	decoder.UseNumber()
	if err := decoder.Decode(&got); err != nil {
		t.Fatal(err)
	}
	doc := got.(map[string]any)
	project := doc["projects"].([]any)[0].(map[string]any)
	repo := project["repos"].([]any)[0].(map[string]any)
	agent := project["agents"].([]any)[0].(map[string]any)
	for label, object := range map[string]map[string]any{
		"project": project, "repo": repo, "agent": agent,
		"companion": project["companions"].([]any)[0].(map[string]any),
		"knowledge": project["knowledge"].(map[string]any),
		"handoff":   agent["handoff"].(map[string]any),
	} {
		if object["extra"] != label {
			t.Errorf("%s extra = %v", label, object["extra"])
		}
	}
	want := []any{nil, json.Number("9007199254740993"), map[string]any{"x": true}}
	if !reflect.DeepEqual(doc["extra"], want) || repo["id"] != "moved" || repo["path"] != "ply/moved" {
		t.Errorf("updated definitions: %s", file)
	}
}

func TestReadRejectsInOrder(t *testing.T) {
	for name, tc := range map[string]struct {
		contents string
		kind     Kind
	}{
		"invalid JSON":        {`{"format_version": 1, "projects": [}`, KindInvalid},
		"duplicate key":       {`{"format_version": 1, "format_version": 1, "projects": []}`, KindInvalid},
		"wrong type":          {`{"format_version": "1", "projects": []}`, KindSchema},
		"format 2":            {`{"format_version": 2, "projects": []}`, KindFormat},
		"projects null":       {`{"format_version": 1, "projects": null}`, KindFormat},
		"projects missing":    {`{"format_version": 1}`, KindFormat},
		"unknown then format": {`{"format_version": 2, "projects": [], "extra": 1}`, KindFormat},
		"remote with space":   {`{"format_version": 1, "projects": [{"id": "a", "name": "A", "wrapper": "a", "repos": [{"id": "a", "path": "a", "remote": "git@x:a b"}]}]}`, KindSchema},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := Read(writeRoot(t, tc.contents))
			requireKind(t, err, tc.kind)
		})
	}
}

func TestReadRejectsNonRegular(t *testing.T) {
	directory := writeRoot(t, "")
	if err := os.Mkdir(filepath.Join(directory, File), 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, err := Read(directory)
	requireKind(t, err, KindNotRegular)

	target := writeRoot(t, sample)
	link := writeRoot(t, "")
	if err := os.Symlink(filepath.Join(target, File), filepath.Join(link, File)); err != nil {
		t.Fatal(err)
	}
	_, _, err = Read(link)
	requireKind(t, err, KindNotRegular)
}

func TestReadReturnsRawInspectError(t *testing.T) {
	root := writeRoot(t, "")
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := Read(file)
	var typed *Error
	if err == nil || errors.As(err, &typed) || errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("error %v", err)
	}
}

func TestAddRepo(t *testing.T) {
	defs := Definitions{FormatVersion: 1, Projects: []Project{{ID: "ply", Repos: []Repo{{ID: "ply", Path: "ply/main"}}}}}
	if _, err := AddRepo(&defs, "other", "x", "x", "", ""); err == nil {
		t.Fatal("missing Project accepted")
	} else {
		requireKind(t, err, KindNotFound)
	}
	if changed, err := AddRepo(&defs, "ply", "ply", "ply/main", "", ""); changed || err != nil {
		t.Fatalf("identical: %v %v", changed, err)
	}
	if _, err := AddRepo(&defs, "ply", "ply", "ply/other", "", ""); err == nil {
		t.Fatal("different path accepted")
	} else {
		requireKind(t, err, KindConflict)
	}
	if changed, err := AddRepo(&defs, "ply", "map", "map", "", ""); !changed || err != nil {
		t.Fatalf("new: %v %v", changed, err)
	}
	if want := []Repo{{ID: "ply", Path: "ply/main"}, {ID: "map", Path: "map"}}; !reflect.DeepEqual(defs.Projects[0].Repos, want) {
		t.Fatalf("repos %+v", defs.Projects[0].Repos)
	}
}

// The remote of a member is filled once and never replaced.
func TestAddRepoRemote(t *testing.T) {
	defs := Definitions{FormatVersion: 1, Projects: []Project{{ID: "ply", Repos: []Repo{{ID: "ply", Path: "ply/main"}}}}}
	if changed, err := AddRepo(&defs, "ply", "ply", "ply/main", "git@github.com:o/ply.git", ""); !changed || err != nil {
		t.Fatalf("fill: %v %v", changed, err)
	}
	if changed, err := AddRepo(&defs, "ply", "ply", "ply/main", "git@github.com:o/ply.git", ""); changed || err != nil {
		t.Fatalf("same: %v %v", changed, err)
	}
	if changed, err := AddRepo(&defs, "ply", "ply", "ply/main", "", ""); changed || err != nil {
		t.Fatalf("without remote: %v %v", changed, err)
	}
	if _, err := AddRepo(&defs, "ply", "ply", "ply/main", "git@github.com:o/other.git", ""); err == nil {
		t.Fatal("other remote accepted")
	} else {
		requireKind(t, err, KindConflict)
	}
	if changed, err := AddRepo(&defs, "ply", "map", "map", "git@github.com:o/map.git", ""); !changed || err != nil {
		t.Fatalf("new: %v %v", changed, err)
	}
	want := []Repo{{ID: "ply", Path: "ply/main", Remote: "git@github.com:o/ply.git"}, {ID: "map", Path: "map", Remote: "git@github.com:o/map.git"}}
	if !reflect.DeepEqual(defs.Projects[0].Repos, want) {
		t.Fatalf("repos %+v", defs.Projects[0].Repos)
	}
}

// The category of a member is filled once; another category is a conflict
// that repo-category set resolves.
func TestAddRepoCategory(t *testing.T) {
	defs := Definitions{FormatVersion: 1, Projects: []Project{{ID: "ply", Repos: []Repo{{ID: "ply", Path: "ply/main"}}}}}
	if changed, err := AddRepo(&defs, "ply", "map", "map", "", "library"); !changed || err != nil {
		t.Fatalf("new: %v %v", changed, err)
	}
	if changed, err := AddRepo(&defs, "ply", "ply", "ply/main", "", "cli"); !changed || err != nil {
		t.Fatalf("fill: %v %v", changed, err)
	}
	if changed, err := AddRepo(&defs, "ply", "ply", "ply/main", "", "cli"); changed || err != nil {
		t.Fatalf("same: %v %v", changed, err)
	}
	if changed, err := AddRepo(&defs, "ply", "ply", "ply/main", "", ""); changed || err != nil {
		t.Fatalf("without category: %v %v", changed, err)
	}
	if _, err := AddRepo(&defs, "ply", "ply", "ply/main", "", "service"); err == nil {
		t.Fatal("other category accepted")
	} else {
		requireKind(t, err, KindConflict)
	}
	want := []Repo{{ID: "ply", Path: "ply/main", Category: "cli"}, {ID: "map", Path: "map", Category: "library"}}
	if !reflect.DeepEqual(defs.Projects[0].Repos, want) {
		t.Fatalf("repos %+v", defs.Projects[0].Repos)
	}
}

func TestSetRepo(t *testing.T) {
	defs := Definitions{FormatVersion: 1, Projects: []Project{{ID: "ply", Repos: []Repo{{ID: "ply", Path: "ply/main", Remote: "git@github.com:o/ply.git", Wrapper: "ply"}, {ID: "map", Path: "map"}}}}}
	for _, tc := range [][2]string{{"other", "ply"}, {"ply", "absent"}} {
		if _, err := SetRepo(&defs, tc[0], tc[1], category("cli")); err == nil {
			t.Fatalf("%v accepted", tc)
		} else {
			requireKind(t, err, KindNotFound)
		}
	}
	if changed, err := SetRepo(&defs, "ply", "ply", category("cli")); !changed || err != nil {
		t.Fatalf("set: %v %v", changed, err)
	}
	if changed, err := SetRepo(&defs, "ply", "ply", category("cli")); changed || err != nil {
		t.Fatalf("same: %v %v", changed, err)
	}
	if changed, err := SetRepo(&defs, "ply", "ply", category("service")); !changed || err != nil {
		t.Fatalf("replace: %v %v", changed, err)
	}
	want := []Repo{{ID: "ply", Path: "ply/main", Remote: "git@github.com:o/ply.git", Wrapper: "ply", Category: "service"}, {ID: "map", Path: "map"}}
	if !reflect.DeepEqual(defs.Projects[0].Repos, want) {
		t.Fatalf("repos %+v", defs.Projects[0].Repos)
	}
}

// A category is stored as written: reading never checks it against the list,
// so one unknown value stops neither reading nor another write.
func TestReadCategoryAsWrittenAndOmitItWhenAbsent(t *testing.T) {
	root := writeRoot(t, `{"format_version": 1, "projects": [{"id": "ply", "name": "Ply", "wrapper": "ply",
		"repos": [{"id": "ply", "path": "ply/main", "category": "cli"}, {"id": "odd", "path": "odd", "category": "future-kind"}, {"id": "bare", "path": "bare"}]}]}`)
	defs, basis, err := Read(root)
	if err != nil {
		t.Fatal(err)
	}
	repos := defs.Projects[0].Repos
	if repos[0].Category != "cli" || repos[1].Category != "future-kind" || repos[2].Category != "" {
		t.Fatalf("repos %+v", repos)
	}
	if _, err := Update(root, basis, addRepo("ply", "map", "map"), accept); err != nil {
		t.Fatal(err)
	}
	raw := string(stateOf(t, root).raw)
	if strings.Count(raw, `"category"`) != 2 || !strings.Contains(raw, `"category": "future-kind"`) {
		t.Fatalf("definitions:\n%s", raw)
	}
}

func TestCategoriesAreTheFixedList(t *testing.T) {
	want := []string{"ui", "service", "batch", "library", "contract", "cli", "infra", "docs", "other"}
	if got := Categories(); !reflect.DeepEqual(got, want) {
		t.Fatalf("categories %v", got)
	}
	for _, c := range want {
		if !ValidCategory(c) {
			t.Errorf("%s rejected", c)
		}
	}
	for _, c := range []string{"", "UI", "analysis", "ui "} {
		if ValidCategory(c) {
			t.Errorf("%q accepted", c)
		}
	}
}

func TestRemoveRepo(t *testing.T) {
	defs := Definitions{FormatVersion: 1, Projects: []Project{{ID: "ply", Repos: []Repo{{ID: "ply", Path: "ply/main"}, {ID: "map", Path: "map/main"}}}}}
	if _, err := RemoveRepo(&defs, "other", "map", "map/main"); err == nil {
		t.Fatal("missing Project accepted")
	} else {
		requireKind(t, err, KindNotFound)
	}
	if _, err := RemoveRepo(&defs, "ply", "map", "map/other"); err == nil {
		t.Fatal("different path accepted")
	} else {
		requireKind(t, err, KindConflict)
	}
	if changed, err := RemoveRepo(&defs, "ply", "absent", "absent/main"); changed || err != nil {
		t.Fatalf("absent: %v %v", changed, err)
	}
	if changed, err := RemoveRepo(&defs, "ply", "map", "map/main"); !changed || err != nil {
		t.Fatalf("exact: %v %v", changed, err)
	}
	if want := []Repo{{ID: "ply", Path: "ply/main"}}; !reflect.DeepEqual(defs.Projects[0].Repos, want) {
		t.Fatalf("repos %+v", defs.Projects[0].Repos)
	}
}

// RemoveRepo removes only the membership: the companions stay, also one at
// the repository's path (workspace project remove-member leaves the directory).
func TestRemoveRepoKeepsTheCompanions(t *testing.T) {
	companions := []Companion{{Role: "planning", Path: "ply/ply-plan"}, {Role: "planning", Path: "notes"}}
	defs := Definitions{FormatVersion: 1, Projects: []Project{{ID: "ply",
		Repos: []Repo{{ID: "ply", Path: "ply/main"}, {ID: "ply-plan", Path: "ply/ply-plan"}}, Companions: append([]Companion{}, companions...)}}}
	if changed, err := RemoveRepo(&defs, "ply", "ply-plan", "ply/ply-plan"); !changed || err != nil {
		t.Fatalf("remove: %v %v", changed, err)
	}
	if !reflect.DeepEqual(defs.Projects[0].Companions, companions) {
		t.Fatalf("companions %+v", defs.Projects[0].Companions)
	}
}

// RemoveCompanions removes the companions of project at path, whatever their
// role, and leaves other paths and other Projects alone.
func TestRemoveCompanions(t *testing.T) {
	other := []Companion{{Role: "planning", Path: "ply/ply-plan"}}
	defs := Definitions{FormatVersion: 1, Projects: []Project{
		{ID: "ply", Companions: []Companion{{Role: "planning", Path: "ply/ply-plan"}, {Role: "docs", Path: "ply/ply-plan"}, {Role: "planning", Path: "notes"}}},
		{ID: "app", Companions: append([]Companion{}, other...)}}}
	original := defs.Projects[0].Companions
	if !RemoveCompanions(&defs, "ply", "ply/ply-plan") {
		t.Fatal("no change")
	}
	if want := []Companion{{Role: "planning", Path: "notes"}}; !reflect.DeepEqual(defs.Projects[0].Companions, want) || !reflect.DeepEqual(defs.Projects[1].Companions, other) {
		t.Fatalf("companions %+v", defs.Projects)
	}
	if len(original) != 3 || original[0].Path != "ply/ply-plan" {
		t.Fatalf("the earlier slice was changed: %+v", original)
	}
	if RemoveCompanions(&defs, "ply", "ply/ply-plan") {
		t.Fatal("a second removal changed")
	}
}

func TestMoveRepo(t *testing.T) {
	defs := Definitions{FormatVersion: 1, Projects: []Project{{ID: "ply", Repos: []Repo{{ID: "ply", Path: "ply/main"}, {ID: "old", Path: "old", Remote: "git@github.com:o/old.git", Wrapper: "ply"}}}}}
	for _, tc := range []struct {
		project, id, newID string
		kind               Kind
	}{{"other", "old", "new", KindNotFound}, {"ply", "absent", "new", KindNotFound}, {"ply", "old", "ply", KindConflict}} {
		if _, err := MoveRepo(&defs, tc.project, tc.id, tc.newID, "new", ""); err == nil {
			t.Fatalf("%+v accepted", tc)
		} else {
			requireKind(t, err, tc.kind)
		}
	}
	if changed, err := MoveRepo(&defs, "ply", "old", "old", "old", "git@github.com:o/old.git"); changed || err != nil {
		t.Fatalf("unchanged: %v %v", changed, err)
	}
	if changed, err := MoveRepo(&defs, "ply", "old", "new", "ply/new", "git@github.com:o/new.git"); !changed || err != nil {
		t.Fatalf("moved: %v %v", changed, err)
	}
	if want := []Repo{{ID: "ply", Path: "ply/main"}, {ID: "new", Path: "ply/new", Remote: "git@github.com:o/new.git", Wrapper: "ply"}}; !reflect.DeepEqual(defs.Projects[0].Repos, want) {
		t.Fatalf("repos %+v", defs.Projects[0].Repos)
	}
}

func TestRenameAgent(t *testing.T) {
	defs := Definitions{FormatVersion: 1, Profiles: []Profile{{ID: "day", Agents: []string{"plyapp", "loop-plan"}}}, Projects: []Project{
		{ID: "ply", Repos: []Repo{{ID: "plyapp", Path: "plyapp"}}, Agents: []Agent{{Name: "plyapp", Role: "planner", Repo: "plyapp"}, {Name: "ply-plan", Repo: "plyapp"}}},
		{ID: "loop", Agents: []Agent{{Name: "loop-plan"}}},
	}}
	for _, tc := range []struct {
		project, name, newName string
		kind                   Kind
	}{{"absent", "plyapp", "new", KindNotFound}, {"ply", "absent", "new", KindNotFound}, {"loop", "plyapp", "new", KindNotFound},
		{"ply", "plyapp", "ply-plan", KindConflict}, {"ply", "plyapp", "loop-plan", KindConflict}, {"ply", "plyapp", "plyapp", KindConflict}} {
		if _, err := RenameAgent(&defs, tc.project, tc.name, tc.newName); err == nil {
			t.Fatalf("%+v accepted", tc)
		} else {
			requireKind(t, err, tc.kind)
		}
	}
	if changed, err := RenameAgent(&defs, "ply", "plyapp", "plyapp-utvikling"); !changed || err != nil {
		t.Fatalf("renamed: %v %v", changed, err)
	}
	if !slices.Equal(defs.Profiles[0].Agents, []string{"plyapp-utvikling", "loop-plan"}) {
		t.Fatalf("profile members %v", defs.Profiles[0].Agents)
	}
	// The repository with the same ID as the old name keeps it.
	want := []Agent{{Name: "plyapp-utvikling", Role: "planner", Repo: "plyapp"}, {Name: "ply-plan", Repo: "plyapp"}}
	if !reflect.DeepEqual(defs.Projects[0].Agents, want) || defs.Projects[0].Repos[0].ID != "plyapp" || defs.Projects[1].Agents[0].Name != "loop-plan" {
		t.Fatalf("definitions %+v", defs)
	}
}

func TestUpdateAddsRepoAndPreservesSemantics(t *testing.T) {
	root := writeRoot(t, sample)
	before, basis, err := Read(root)
	if err != nil {
		t.Fatal(err)
	}
	result, err := Update(root, basis, addRepo("ply", "ply-code-map", "ply-code-map"), accept)
	if err != nil || result != (Result{Effect: Completed, Changed: true}) {
		t.Fatalf("result %+v, error %v", result, err)
	}
	after, _, err := Read(root)
	if err != nil {
		t.Fatal(err)
	}
	before.Projects[0].Repos = append(before.Projects[0].Repos, Repo{ID: "ply-code-map", Path: "ply-code-map"})
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("semantics changed:\n%+v\n%+v", before, after)
	}
	raw, _ := os.ReadFile(filepath.Join(root, File))
	want, _ := json.MarshalIndent(after, "", "  ")
	if !bytes.Equal(raw, append(want, '\n')) {
		t.Fatalf("not indented JSON with newline:\n%s", raw)
	}
	info, _ := os.Stat(filepath.Join(root, File))
	if info.Mode().Perm() != 0o640 {
		t.Fatalf("mode %v", info.Mode())
	}
}

func TestUpdateUnchangedValidatesWithoutWriting(t *testing.T) {
	root := writeRoot(t, sample)
	state := stateOf(t, root)
	checked := 0
	check := func(Definitions) error { checked++; return nil }
	result, err := Update(root, basisOf(t, root), addRepo("ply", "ply", "ply/main"), check)
	if err != nil || result != (Result{Effect: Completed}) || checked != 1 {
		t.Fatalf("result %+v, error %v, %d checks", result, err, checked)
	}
	state.requireSame(t, root)

	failure := errors.New("current invalid")
	result, err = Update(root, basisOf(t, root), addRepo("ply", "ply", "ply/main"), func(Definitions) error { return failure })
	if !errors.Is(err, failure) || result.Effect != NotAttempted {
		t.Fatalf("result %+v, error %v", result, err)
	}
	state.requireSame(t, root)
}

func TestUpdateRequiresCallbacksBeforeLock(t *testing.T) {
	root := t.TempDir() // no .ply: acquiring the lock would fail first
	for _, tc := range []struct {
		mutate func(*Definitions) (bool, error)
		check  func(Definitions) error
	}{{nil, accept}, {addRepo("ply", "x", "x"), nil}} {
		result, err := Update(root, Absent, tc.mutate, tc.check)
		requireKind(t, err, KindUsage)
		if result.Effect != NotAttempted {
			t.Fatalf("result %+v", result)
		}
	}
	if _, err := os.Lstat(filepath.Join(root, ".ply")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("lock side effect: %v", err)
	}
}

func TestUpdateRejectsMissingAndChangedBasis(t *testing.T) {
	missing := writeRoot(t, "")
	result, err := Update(missing, Absent, addRepo("ply", "x", "x"), accept)
	requireKind(t, err, KindMissing)
	if result.Effect != NotAttempted {
		t.Fatalf("result %+v", result)
	}
	if _, err := os.Lstat(filepath.Join(missing, File)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("definitions created: %v", err)
	}

	root := writeRoot(t, sample)
	state := stateOf(t, root)
	result, err = Update(root, "sha256:stale", addRepo("ply", "x", "x"), accept)
	requireKind(t, err, KindConflict)
	if result.Effect != NotAttempted {
		t.Fatalf("result %+v", result)
	}
	state.requireSame(t, root)
}

func TestUpdateReturnsReadErrorsUnderLock(t *testing.T) {
	root := writeRoot(t, `{"format_version": 2, "projects": []}`)
	state := stateOf(t, root)
	result, err := Update(root, "sha256:any", addRepo("ply", "x", "x"), accept)
	requireKind(t, err, KindFormat)
	if result.Effect != NotAttempted {
		t.Fatalf("result %+v", result)
	}
	state.requireSame(t, root)
}

func TestUpdateCandidateCheckPreventsWrite(t *testing.T) {
	root := writeRoot(t, sample)
	state := stateOf(t, root)
	failure := errors.New("candidate invalid")
	calls := 0
	check := func(d Definitions) error {
		calls++
		if len(d.Projects[0].Repos) == 2 {
			return failure
		}
		return nil
	}
	result, err := Update(root, basisOf(t, root), addRepo("ply", "x", "x"), check)
	if !errors.Is(err, failure) || result.Effect != NotAttempted || calls != 2 {
		t.Fatalf("result %+v, error %v, %d checks", result, err, calls)
	}
	state.requireSame(t, root)
}

func TestUpdateMutatesACopy(t *testing.T) {
	root := writeRoot(t, sample)
	var current Definitions
	calls := 0
	check := func(d Definitions) error {
		calls++
		if calls == 1 {
			current = d
		}
		return nil
	}
	mutate := func(d *Definitions) (bool, error) {
		d.Projects[0].Repos[0].Path = "changed"
		return false, errors.New("stop")
	}
	if _, err := Update(root, basisOf(t, root), mutate, check); err == nil {
		t.Fatal("mutate error ignored")
	}
	if current.Projects[0].Repos[0].Path != "ply/main" {
		t.Fatalf("current definitions were mutated: %+v", current.Projects[0])
	}
}

func TestUpdateRejectsChangeBeforeReplace(t *testing.T) {
	root := writeRoot(t, sample)
	path := filepath.Join(root, File)
	edited := sample + " "
	hooks := systemHooks()
	hooks.beforeFresh = func() {
		if err := os.WriteFile(path, []byte(edited), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	replaced := false
	hooks.replace = func(string, []byte, fs.FileMode) error { replaced = true; return nil }
	result, err := update(root, basisOf(t, root), addRepo("ply", "x", "x"), accept, hooks)
	requireKind(t, err, KindConflict)
	if result.Effect != NotAttempted || replaced {
		t.Fatalf("result %+v, replaced %v", result, replaced)
	}
	if raw, _ := os.ReadFile(path); string(raw) != edited {
		t.Fatalf("edit lost: %s", raw)
	}
}

func TestUpdatePublicationOutcomes(t *testing.T) {
	failure := errors.New("replace failed")
	for name, tc := range map[string]struct {
		replace func(t *testing.T, path string, raw []byte) error
		want    Result
		kind    Kind
	}{
		"failed with basis readback": {
			replace: func(*testing.T, string, []byte) error { return failure },
			want:    Result{Effect: NoEffect}, kind: KindPublish,
		},
		"failed after candidate was published": {
			replace: func(t *testing.T, path string, raw []byte) error {
				if err := os.WriteFile(path, raw, 0o640); err != nil {
					t.Fatal(err)
				}
				return failure
			},
			want: Result{Effect: Completed, Changed: true},
		},
		"other content after failure": {
			replace: func(t *testing.T, path string, raw []byte) error {
				if err := os.WriteFile(path, []byte(`{"format_version": 1, "projects": []}`), 0o640); err != nil {
					t.Fatal(err)
				}
				return failure
			},
			want: Result{Effect: Unknown}, kind: KindReadback,
		},
		"unreadable after success": {
			replace: func(t *testing.T, path string, raw []byte) error {
				if err := os.WriteFile(path, []byte("{"), 0o640); err != nil {
					t.Fatal(err)
				}
				return nil
			},
			want: Result{Effect: Unknown}, kind: KindReadback,
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := writeRoot(t, sample)
			hooks := systemHooks()
			hooks.replace = func(path string, raw []byte, mode fs.FileMode) error {
				if mode != 0o640 {
					t.Fatalf("mode %v", mode)
				}
				return tc.replace(t, path, raw)
			}
			result, err := update(root, basisOf(t, root), addRepo("ply", "x", "x"), accept, hooks)
			if result != tc.want {
				t.Fatalf("result %+v, error %v", result, err)
			}
			if tc.kind == "" {
				if err != nil {
					t.Fatalf("error %v", err)
				}
				return
			}
			requireKind(t, err, tc.kind)
			if !errors.Is(err, failure) && name != "unreadable after success" {
				t.Fatalf("replace error not kept: %v", err)
			}
		})
	}
}

func TestConcurrentUpdatesWithSameBasis(t *testing.T) {
	root := writeRoot(t, sample)
	basis := basisOf(t, root)
	results := make([]Result, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, id := range []string{"first", "second"} {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			results[i], errs[i] = Update(root, basis, addRepo("ply", id, id), accept)
		}(i, id)
	}
	wg.Wait()
	completed, conflicted := -1, -1
	for i := range results {
		var typed *Error
		switch {
		case errs[i] == nil && results[i] == (Result{Effect: Completed, Changed: true}):
			completed = i
		case errors.As(errs[i], &typed) && typed.Kind == KindConflict && results[i].Effect == NotAttempted:
			conflicted = i
		}
	}
	if completed < 0 || conflicted < 0 {
		t.Fatalf("results %+v, errors %v", results, errs)
	}
	retry := []string{"first", "second"}[conflicted]
	if result, err := Update(root, basisOf(t, root), addRepo("ply", retry, retry), accept); err != nil || !result.Changed {
		t.Fatalf("retry %+v %v", result, err)
	}
	defs, _, _ := Read(root)
	if len(defs.Projects[0].Repos) != 3 {
		t.Fatalf("repos %+v", defs.Projects[0].Repos)
	}
}

func TestUpdateWaitsForProjectsLock(t *testing.T) {
	root := writeRoot(t, sample)
	basis := basisOf(t, root)
	lock, err := filelock.Acquire(filepath.Join(root, ".ply", "projects.lock"), filelock.Options{})
	if err != nil {
		t.Fatal(err)
	}
	state := stateOf(t, root)
	done := make(chan error, 1)
	go func() {
		_, err := Update(root, basis, addRepo("ply", "x", "x"), accept)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("update did not wait for the lock: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	state.requireSame(t, root)
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestUpdateReportsLockFailure(t *testing.T) {
	root := writeRoot(t, sample)
	lockPath := filepath.Join(root, ".ply", "projects.lock")
	if err := os.Mkdir(lockPath, 0o755); err != nil {
		t.Fatal(err)
	}
	state := stateOf(t, root)
	result, err := Update(root, basisOf(t, root), addRepo("ply", "x", "x"), accept)
	var lockErr *filelock.Error
	if !errors.As(err, &lockErr) || result.Effect != NotAttempted {
		t.Fatalf("result %+v, error %v", result, err)
	}
	state.requireSame(t, root)
}

func TestWithLockReturnsCallbackErrorUnchanged(t *testing.T) {
	root := writeRoot(t, sample)
	cause := errors.New("callback failed")
	if err := WithLock(root, func() error { return cause }); err != cause {
		t.Fatalf("error %v", err)
	}
	if err := WithLock(root, func() error { return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestWithLockRequiresCallbackAndLock(t *testing.T) {
	root := t.TempDir() // no .ply: acquiring the lock fails
	called := false
	err := WithLock(root, func() error { called = true; return nil })
	var lockErr *filelock.Error
	if !errors.As(err, &lockErr) || called {
		t.Fatalf("error %v, called %v", err, called)
	}
	requireKind(t, WithLock(root, nil), KindUsage)
	withPly := writeRoot(t, sample)
	requireKind(t, WithLock(withPly, nil), KindUsage)
	if _, err := os.Lstat(filepath.Join(withPly, ".ply", "projects.lock")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("lock side effect: %v", err)
	}
}

func TestWithLockSerializesWithUpdate(t *testing.T) {
	root := writeRoot(t, sample)
	basis := basisOf(t, root)
	state := stateOf(t, root)
	entered, leave := make(chan struct{}), make(chan struct{})
	held := make(chan error, 1)
	go func() {
		held <- WithLock(root, func() error {
			close(entered)
			<-leave
			return nil
		})
	}()
	<-entered
	started := make(chan struct{})
	done := make(chan Result, 1)
	go func() {
		close(started)
		result, err := Update(root, basis, addRepo("ply", "x", "x"), accept)
		if err != nil {
			t.Error(err)
		}
		done <- result
	}()
	<-started
	select {
	case result := <-done:
		t.Fatalf("update did not wait for WithLock: %+v", result)
	case <-time.After(200 * time.Millisecond):
	}
	state.requireSame(t, root)
	close(leave)
	if err := <-held; err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-done:
		if result != (Result{Effect: Completed, Changed: true}) {
			t.Fatalf("result %+v", result)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("update did not finish after release")
	}
}

func TestErrorMessage(t *testing.T) {
	cause := errors.New("cause")
	if got := (&Error{Kind: KindPublish, Path: "/w/" + File, Detail: "not replaced", Err: cause}).Error(); got != "publish /w/ply-workspace.json: not replaced: cause" {
		t.Fatalf("message %q", got)
	}
	if got := (&Error{Kind: KindNotFound, Detail: "Project x is not defined"}).Error(); got != "not_found: Project x is not defined" {
		t.Fatalf("message %q", got)
	}
}

func TestReadCompanionsAndRepoWrapperAndOmitsThemWhenEmpty(t *testing.T) {
	const withMetadata = `{
  "format_version": 1,
  "projects": [
    {
      "id": "ply",
      "name": "Ply",
      "wrapper": "ply",
      "repos": [{"id": "ply", "path": "ply/main", "wrapper": "ply"}],
      "companions": [{"role": "planning", "path": "ply/plan", "repos": ["ply"]}, {"role": "docs", "path": "/elsewhere/docs"}]
    }
  ]
}
`
	defs, _, err := Read(writeRoot(t, withMetadata))
	if err != nil {
		t.Fatal(err)
	}
	want := Project{ID: "ply", Name: "Ply", Wrapper: "ply", Repos: []Repo{{ID: "ply", Path: "ply/main", Wrapper: "ply"}},
		Companions: []Companion{{Role: "planning", Path: "ply/plan", Repos: []string{"ply"}}, {Role: "docs", Path: "/elsewhere/docs"}}}
	if !reflect.DeepEqual(defs.Projects[0], want) {
		t.Fatalf("decoded %+v", defs.Projects[0])
	}
	raw, err := json.Marshal(Project{ID: "ply", Name: "Ply", Wrapper: "ply", Repos: []Repo{{ID: "ply", Path: "ply/main"}}})
	if err != nil || string(raw) != `{"id":"ply","name":"Ply","wrapper":"ply","repos":[{"id":"ply","path":"ply/main"}]}` {
		t.Fatalf("empty metadata encoded as %s %v", raw, err)
	}
	// A companion without repositories covers the whole Project and has no repos member.
	raw, err = json.Marshal(Companion{Role: "planning", Path: "ply/plan", Repos: []string{}})
	if err != nil || string(raw) != `{"role":"planning","path":"ply/plan"}` {
		t.Fatalf("companion without repositories encoded as %s %v", raw, err)
	}
}

// A repository that leaves the Project leaves the repositories of its
// companions, and one that gets a new ID is renamed there. A companion left
// without repositories covers the whole Project.
func TestRemoveAndMoveRepoFollowCompanionRepos(t *testing.T) {
	defs := Definitions{FormatVersion: 1, Projects: []Project{{ID: "ply",
		Repos: []Repo{{ID: "ply", Path: "ply/main"}, {ID: "map", Path: "map"}, {ID: "old", Path: "old"}},
		Companions: []Companion{
			{Role: "planning", Path: "plan", Repos: []string{"ply", "old", "map"}},
			{Role: "planning", Path: "old-plan", Repos: []string{"old"}},
			{Role: "planning", Path: "all"},
		}}}}
	earlier := defs.Projects[0].Companions[0].Repos
	if changed, err := MoveRepo(&defs, "ply", "map", "code-map", "map", ""); !changed || err != nil {
		t.Fatalf("move: %v %v", changed, err)
	}
	if changed, err := RemoveRepo(&defs, "ply", "old", "old"); !changed || err != nil {
		t.Fatalf("remove: %v %v", changed, err)
	}
	want := []Companion{{Role: "planning", Path: "plan", Repos: []string{"ply", "code-map"}}, {Role: "planning", Path: "old-plan"}, {Role: "planning", Path: "all"}}
	if !reflect.DeepEqual(defs.Projects[0].Companions, want) {
		t.Fatalf("companions %+v", defs.Projects[0].Companions)
	}
	if !reflect.DeepEqual(earlier, []string{"ply", "old", "map"}) {
		t.Fatalf("the earlier slice was changed: %v", earlier)
	}
}

func TestUpdateMutatesACopyOfCompanions(t *testing.T) {
	root := writeRoot(t, `{"format_version": 1, "projects": [{"id": "ply", "name": "Ply", "wrapper": "ply", "repos": [{"id": "ply", "path": "ply/main"}], "companions": [{"role": "docs", "path": "docs", "repos": ["ply"]}]}]}`)
	var current Definitions
	calls := 0
	check := func(d Definitions) error {
		calls++
		if calls == 1 {
			current = d
		}
		return nil
	}
	mutate := func(d *Definitions) (bool, error) {
		d.Projects[0].Companions[0].Path = "changed"
		d.Projects[0].Companions[0].Repos[0] = "changed"
		return false, errors.New("stop")
	}
	if _, err := Update(root, basisOf(t, root), mutate, check); err == nil {
		t.Fatal("mutate error ignored")
	}
	if current.Projects[0].Companions[0].Path != "docs" || current.Projects[0].Companions[0].Repos[0] != "ply" {
		t.Fatalf("current definitions were mutated: %+v", current.Projects[0])
	}
}

func TestReadKnowledgeSourceAndOmitItWhenAbsent(t *testing.T) {
	root := writeRoot(t, `{"format_version": 1, "projects": [{"id": "ply", "name": "Ply", "wrapper": "ply", "repos": [{"id": "plane", "path": "plane/main"}], "knowledge": {"repo": "plane", "path": "knowledge"}}]}`)
	defs, _, err := Read(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := defs.Projects[0].Knowledge; got == nil || *got != (Knowledge{Repo: "plane", Path: "knowledge"}) {
		t.Fatalf("knowledge decoded as %+v", got)
	}
	copied := clone(*defs)
	copied.Projects[0].Knowledge.Path = "changed"
	if defs.Projects[0].Knowledge.Path != "knowledge" {
		t.Fatal("clone shares the knowledge source")
	}
	raw, err := json.Marshal(Project{ID: "ply", Name: "Ply", Wrapper: "ply", Repos: []Repo{}})
	if err != nil || string(raw) != `{"id":"ply","name":"Ply","wrapper":"ply","repos":[]}` {
		t.Fatalf("absent knowledge encoded as %s %v", raw, err)
	}
}

func TestUpdateKeepsKnowledgeSource(t *testing.T) {
	root := writeRoot(t, `{"format_version": 1, "projects": [{"id": "ply", "name": "Ply", "wrapper": "ply", "repos": [{"id": "ply", "path": "ply/main"}], "knowledge": {"repo": "ply", "path": "knowledge"}}]}`)
	if _, err := Apply(root, addRepo("ply", "plane", "plane/main"), accept); err != nil {
		t.Fatal(err)
	}
	defs, _, err := Read(root)
	if err != nil {
		t.Fatal(err)
	}
	if got := defs.Projects[0].Knowledge; got == nil || *got != (Knowledge{Repo: "ply", Path: "knowledge"}) {
		t.Fatalf("knowledge after update: %+v", got)
	}
}

const goToolchainSample = `{"format_version": 1, "projects": [{"id": "ply", "name": "Ply", "wrapper": "ply", "repos": [{"id": "ply", "path": "ply/main"}], "go_toolchain": "go1.27.4"}]}`

func TestReadGoToolchainAndOmitItWhenAbsent(t *testing.T) {
	defs, _, err := Read(writeRoot(t, goToolchainSample))
	if err != nil || defs.Projects[0].GoToolchain != "go1.27.4" {
		t.Fatalf("go_toolchain decoded as %+v %v", defs, err)
	}
	raw, err := json.Marshal(Project{ID: "ply", Name: "Ply", Wrapper: "ply", Repos: []Repo{}})
	if err != nil || string(raw) != `{"id":"ply","name":"Ply","wrapper":"ply","repos":[]}` {
		t.Fatalf("absent go_toolchain encoded as %s %v", raw, err)
	}
	for _, value := range []string{"1.27.4", "go1.27", "go1.27.4rc1", "go1.27.4 ", "default"} {
		root := writeRoot(t, strings.Replace(goToolchainSample, "go1.27.4", value, 1))
		var schema *Error
		if _, _, err := Read(root); !errors.As(err, &schema) || schema.Kind != KindSchema || !strings.Contains(schema.Detail, "go_toolchain") {
			t.Fatalf("go_toolchain %q was read: %v", value, err)
		}
	}
}

func TestUpdateKeepsGoToolchain(t *testing.T) {
	root := writeRoot(t, goToolchainSample)
	if _, err := Apply(root, addRepo("ply", "plane", "plane/main"), accept); err != nil {
		t.Fatal(err)
	}
	defs, _, err := Read(root)
	if err != nil || len(defs.Projects[0].Repos) != 2 || defs.Projects[0].GoToolchain != "go1.27.4" {
		t.Fatalf("go_toolchain after update: %+v %v", defs, err)
	}
}

func TestSetGoToolchain(t *testing.T) {
	defs := Definitions{FormatVersion: 1, Projects: []Project{{ID: "ply"}, {ID: "app"}}}
	if changed, err := SetGoToolchain(&defs, "ply", "go1.27.4"); err != nil || !changed || defs.Projects[0].GoToolchain != "go1.27.4" || defs.Projects[1].GoToolchain != "" {
		t.Fatalf("set: %v %v %+v", changed, err, defs.Projects)
	}
	if changed, err := SetGoToolchain(&defs, "ply", "go1.27.4"); err != nil || changed {
		t.Fatalf("same value: %v %v", changed, err)
	}
	if changed, err := SetGoToolchain(&defs, "ply", "go1.28.0"); err != nil || !changed || defs.Projects[0].GoToolchain != "go1.28.0" {
		t.Fatalf("new value: %v %v %+v", changed, err, defs.Projects)
	}
	var typed *Error
	for _, value := range []string{"", "1.27.4", "go1.27", "go1.27.4-x", "go1.27.4\n"} {
		if changed, err := SetGoToolchain(&defs, "ply", value); changed || !errors.As(err, &typed) || typed.Kind != KindUsage {
			t.Fatalf("value %q: %v %v", value, changed, err)
		}
	}
	if changed, err := SetGoToolchain(&defs, "other", "go1.27.4"); changed || !errors.As(err, &typed) || typed.Kind != KindNotFound {
		t.Fatalf("unknown Project: %v %v", changed, err)
	}
	if defs.Projects[0].GoToolchain != "go1.28.0" {
		t.Fatalf("a refused value was stored: %+v", defs.Projects)
	}
}

func TestAgentDefinitionsRoundTripAndClone(t *testing.T) {
	raw := strings.Replace(sample, `"name": "Ply",`, `"name": "Ply", "agents":[{"name":"planner","role":"planner","repo":"ply","work":"expert","enabled":true,"read":["next.md"],"prompt":"Continue","handoff":{"file":"next.md","form":"status_line"}},{"name":"invalid name","work":"unknown"}],`, 1)
	root := writeRoot(t, raw)
	defs, _, err := Read(root)
	if err != nil {
		t.Fatal(err)
	}
	// Values are checked for the selected agent, not by the workspace reader.
	copy := clone(*defs)
	before, _ := json.Marshal(defs)
	_, err = Apply(root, func(d *Definitions) (bool, error) { d.Projects[0].Name = "Changed"; return true, nil }, func(d Definitions) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	after, _, err := Read(root)
	if err != nil {
		t.Fatal(err)
	}
	after.Projects[0].Name = "Ply"
	got, _ := json.Marshal(after)
	if !bytes.Equal(got, before) {
		t.Fatalf("agents lost: %s", got)
	}
	// Mutating the cloned nested data must not change the source.
	copy.Projects[0].Agents[0].Read[0] = "changed"
	copy.Projects[0].Agents[0].Handoff.File = "changed"
	got, _ = json.Marshal(defs)
	if !bytes.Equal(got, before) {
		t.Fatal("clone aliases agent data")
	}
}

func TestAgentEqualityIgnoresUnknownFields(t *testing.T) {
	defs, err := decode(File, []byte(`{
		"format_version": 1,
		"projects": [{"agents": [{
			"name": "planner",
			"extra": true,
			"handoff": {"file": "next.md", "form": "mission", "extra": true}
		}]}]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	stored := defs.Projects[0].Agents[0]
	supplied := Agent{Name: "planner", Handoff: &AgentHandoff{File: "next.md", Form: "mission"}}
	if !stored.Equal(supplied) || !supplied.Equal(stored) {
		t.Fatal("unknown fields should not change the agent definition comparison")
	}
	supplied.Handoff.Form = "status_line"
	if stored.Equal(supplied) {
		t.Fatal("a changed handoff form should be detected")
	}
	supplied.Handoff = nil
	if stored.Equal(supplied) {
		t.Fatal("a removed handoff should be detected")
	}
}

// graph is a Project with the nodes and relations the relation tests share:
// core with part openapi, web with part contract, and cli.
func graph() Definitions {
	return Definitions{FormatVersion: 1, Projects: []Project{{ID: "loop",
		Repos: []Repo{
			{ID: "core", Path: "core", Category: "service", Parts: []Part{{Path: "openapi", Category: "contract"}}},
			{ID: "web", Path: "web", Category: "ui", Parts: []Part{{Path: "contract", Category: "contract"}}},
			{ID: "cli", Path: "cli", Category: "cli"},
		},
		Relations: []Relation{
			{Type: "contract_for", From: Node{Repo: "core", Path: "openapi"}, To: Node{Repo: "core"}},
			{Type: "backend", From: Node{Repo: "web"}, To: Node{Repo: "core"}},
			{Type: "copy_of", From: Node{Repo: "web", Path: "contract"}, To: Node{Repo: "core", Path: "openapi"}},
			{Type: "backend", From: Node{Repo: "cli"}, To: Node{Repo: "core"}},
		},
	}, {ID: "other", Repos: []Repo{{ID: "core2", Path: "core2"}}}}}
}

func TestRelationTypesAreTheFixedList(t *testing.T) {
	want := []string{"backend", "contract_for", "client_for", "infra_for", "copy_of", "runs", "reads", "shows", "tests_with", "installs", "uses_library"}
	if got := RelationTypes(); !reflect.DeepEqual(got, want) {
		t.Fatalf("relation types %v", got)
	}
	for _, relation := range append(want, "", "docs_of", "Backend") {
		if ValidRelationType(relation) != (len(relation) > 0 && relation != "docs_of" && relation != "Backend") {
			t.Errorf("%q", relation)
		}
	}
}

// A relation's strength is strong or loose. Without a stored one, a backend is
// strong and every other known type loose; an unknown type has none.
func TestRelationStrengthsAndDefaults(t *testing.T) {
	if got := Strengths(); !reflect.DeepEqual(got, []string{"strong", "loose"}) {
		t.Fatalf("strengths %v", got)
	}
	for strength, valid := range map[string]bool{"strong": true, "loose": true, "": false, "Strong": false, "weak": false} {
		if ValidStrength(strength) != valid {
			t.Errorf("%q", strength)
		}
	}
	for relation, want := range map[string]string{"backend": "strong", "copy_of": "loose", "runs": "loose", "installs": "loose", "future_type": "", "": ""} {
		if got := DefaultStrength(relation); got != want {
			t.Errorf("default strength of %q = %q, want %q", relation, got, want)
		}
	}
}

// A group has area system or support, and kind app or none.
func TestGroupAreasAndKindsAreTheFixedLists(t *testing.T) {
	if got := GroupAreas(); !reflect.DeepEqual(got, []string{"system", "support"}) {
		t.Fatalf("areas %v", got)
	}
	if got := GroupKinds(); !reflect.DeepEqual(got, []string{"app"}) {
		t.Fatalf("kinds %v", got)
	}
	for area, valid := range map[string]bool{"system": true, "support": true, "": false, "System": false} {
		if ValidGroupArea(area) != valid {
			t.Errorf("area %q", area)
		}
	}
	for kind, valid := range map[string]bool{"app": true, "": false, "service": false} {
		if ValidGroupKind(kind) != valid {
			t.Errorf("kind %q", kind)
		}
	}
}

// add expresses the whole relation: the same type and nodes with other
// properties replace them in place, and a flag left out is not set.
func TestAddRelationReplacesItsProperties(t *testing.T) {
	defs := graph()
	backend := Relation{Type: "backend", From: Node{Repo: "web"}, To: Node{Repo: "core"}}
	labelled := backend
	labelled.Strength, labelled.Label = "loose", "REST"
	if changed, err := AddRelation(&defs, "loop", labelled); !changed || err != nil {
		t.Fatalf("new properties: %v %v", changed, err)
	}
	if changed, err := AddRelation(&defs, "loop", labelled); changed || err != nil {
		t.Fatalf("same properties: %v %v", changed, err)
	}
	want := graph().Projects[0].Relations
	want[1] = labelled
	if got := defs.Projects[0].Relations; !reflect.DeepEqual(got, want) {
		t.Fatalf("relations %+v", got)
	}
	if changed, err := AddRelation(&defs, "loop", backend); !changed || err != nil {
		t.Fatalf("properties left out: %v %v", changed, err)
	}
	if got := defs.Projects[0].Relations; !reflect.DeepEqual(got, graph().Projects[0].Relations) {
		t.Fatalf("relations %+v", got)
	}
	if changed, err := RemoveRelation(&defs, "loop", labelled); !changed || err != nil || len(defs.Projects[0].Relations) != 3 {
		t.Fatalf("remove by type and nodes: %v %v %+v", changed, err, defs.Projects[0].Relations)
	}
}

// groupGraph is graph with the groups app (web and cli) and contracts
// (core:openapi), in that order.
func groupGraph() Definitions {
	defs := graph()
	defs.Projects[0].Groups = []Group{
		{ID: "app", Name: "App", Area: "system", Kind: "app", Members: []Node{{Repo: "web"}, {Repo: "cli"}}},
		{ID: "contracts", Area: "support", Members: []Node{{Repo: "core", Path: "openapi"}}},
	}
	return defs
}

// group set expresses the whole group: a new group goes last, an existing one
// keeps its place, and its members keep the order given. A node is in at most
// one group.
func TestSetAndRemoveGroup(t *testing.T) {
	defs := groupGraph()
	core := Group{ID: "core", Name: "Core", Area: "system", Members: []Node{{Repo: "core"}, {Repo: "web", Path: "contract"}}}
	if changed, err := SetGroup(&defs, "loop", core); !changed || err != nil {
		t.Fatalf("new: %v %v", changed, err)
	}
	if changed, err := SetGroup(&defs, "loop", core); changed || err != nil {
		t.Fatalf("same: %v %v", changed, err)
	}
	app := Group{ID: "app", Area: "support", Members: []Node{{Repo: "cli"}, {Repo: "web"}}}
	if changed, err := SetGroup(&defs, "loop", app); !changed || err != nil {
		t.Fatalf("change: %v %v", changed, err)
	}
	want := []Group{app, groupGraph().Projects[0].Groups[1], core}
	if got := defs.Projects[0].Groups; !reflect.DeepEqual(got, want) {
		t.Fatalf("groups %+v", got)
	}
	for name, test := range map[string]struct {
		group Group
		kind  Kind
		want  string
	}{
		"unknown repository":  {Group{ID: "x", Area: "system", Members: []Node{{Repo: "absent"}}}, KindNotFound, "absent is no repository or registered part of Project loop"},
		"unknown part":        {Group{ID: "x", Area: "system", Members: []Node{{Repo: "core", Path: "absent"}}}, KindNotFound, "core:absent is no repository"},
		"node in other group": {Group{ID: "x", Area: "system", Members: []Node{{Repo: "web"}}}, KindConflict, "web is in group app"},
		"named other group":   {Group{ID: "x", Area: "system", Members: []Node{{Repo: "core"}}}, KindConflict, "core is in group core (Core)"},
		"node twice":          {Group{ID: "core", Area: "system", Members: []Node{{Repo: "core"}, {Repo: "core"}}}, KindUsage, "core is named twice in group core"},
	} {
		if _, err := SetGroup(&defs, "loop", test.group); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: %v", name, err)
		} else {
			requireKind(t, err, test.kind)
		}
	}
	if _, err := SetGroup(&defs, "absent", core); err == nil {
		t.Fatal("unknown Project accepted")
	}
	if changed, err := RemoveGroup(&defs, "loop", "absent"); changed || err != nil {
		t.Fatalf("remove of a group that is not there: %v %v", changed, err)
	}
	if changed, err := RemoveGroup(&defs, "loop", "app"); !changed || err != nil {
		t.Fatalf("remove: %v %v", changed, err)
	}
	if got := defs.Projects[0].Groups; !reflect.DeepEqual(got, want[1:]) {
		t.Fatalf("groups %+v", got)
	}
}

// Removing a part or a repository takes it out of its group and returns the
// member; a group left without members stays. A new ID follows the members.
func TestRemoveAndMoveRepoFollowGroupMembers(t *testing.T) {
	defs := groupGraph()
	changed, _, members, err := RemovePart(&defs, "loop", "core", "openapi")
	if !changed || err != nil || !reflect.DeepEqual(members, []GroupMember{{Group: "contracts", Node: Node{Repo: "core", Path: "openapi"}}}) {
		t.Fatalf("remove part: %v %+v %v", changed, members, err)
	}
	if got := defs.Projects[0].Groups[1]; got.ID != "contracts" || got.Members == nil || len(got.Members) != 0 {
		t.Fatalf("emptied group %+v", got)
	}
	if got := RepoGroupMembers(&defs, "loop", "web"); !reflect.DeepEqual(got, []GroupMember{{Group: "app", Node: Node{Repo: "web"}}}) {
		t.Fatalf("members of web %+v", got)
	}
	if changed, err := MoveRepo(&defs, "loop", "cli", "tool", "tool", ""); !changed || err != nil {
		t.Fatalf("move: %v %v", changed, err)
	}
	if changed, err := RemoveRepo(&defs, "loop", "web", "web"); !changed || err != nil {
		t.Fatalf("remove repo: %v %v", changed, err)
	}
	if got := defs.Projects[0].Groups[0].Members; !reflect.DeepEqual(got, []Node{{Repo: "tool"}}) {
		t.Fatalf("members %+v", got)
	}
}

// A member that stays when group set replaces its group keeps its unknown
// fields, also when the group gets a new name and the members a new order.
func TestSetGroupKeepsUnknownFieldsOfMembersThatStay(t *testing.T) {
	root := writeRoot(t, `{"format_version": 1, "projects": [{"id": "loop", "name": "Loop", "wrapper": "loop",
		"repos": [{"id": "api", "path": "api"}, {"id": "web", "path": "web"}, {"id": "cli", "path": "cli"}],
		"groups": [{"id": "app", "name": "App", "area": "system", "extra": "group", "members": [{"repo": "api", "extra": "a"}, {"repo": "web", "extra": "w"}]}]}]}`)
	group := Group{ID: "app", Name: "Renamed", Area: "system", Members: []Node{{Repo: "cli"}, {Repo: "web"}, {Repo: "api"}}}
	if _, err := Update(root, basisOf(t, root), func(d *Definitions) (bool, error) { return SetGroup(d, "loop", group) }, accept); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Projects []struct {
			Groups []map[string]any `json:"groups"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(stateOf(t, root).raw, &doc); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"id": "app", "name": "Renamed", "area": "system", "extra": "group", "members": []any{
		map[string]any{"repo": "cli"}, map[string]any{"repo": "web", "extra": "w"}, map[string]any{"repo": "api", "extra": "a"}}}
	if !reflect.DeepEqual(doc.Projects[0].Groups, []map[string]any{want}) {
		t.Fatalf("written %s", stateOf(t, root).raw)
	}
}

// Groups are written as they are held, unknown members included, keep values
// as written when read, and are left out of the file when there are none.
func TestGroupsRoundTripAndAreOmittedWhenEmpty(t *testing.T) {
	root := writeRoot(t, `{"format_version": 1, "projects": [{"id": "loop", "name": "Loop", "wrapper": "loop",
		"repos": [{"id": "core", "path": "core"}, {"id": "web", "path": "web"}],
		"relations": [{"type": "backend", "strength": "future", "label": "REST", "from": {"repo": "web"}, "to": {"repo": "core"}}],
		"groups": [{"id": "app", "area": "future-area", "kind": "future-kind", "extra": "group", "members": [{"repo": "gone", "extra": "node"}, {"repo": "core"}]}]}]}`)
	defs, basis, err := Read(root)
	if err != nil {
		t.Fatal(err)
	}
	wantGroup := Group{ID: "app", Area: "future-area", Kind: "future-kind", Members: []Node{{Repo: "gone"}, {Repo: "core"}}}
	if p := defs.Projects[0]; len(p.Groups) != 1 || !p.Groups[0].Equal(wantGroup) || p.Relations[0].Strength != "future" || p.Relations[0].Label != "REST" {
		t.Fatalf("decoded %+v", p)
	}
	if _, err := Update(root, basis, func(d *Definitions) (bool, error) { return SetRepo(d, "loop", "web", category("ui")) }, accept); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Projects []struct {
			Relations []map[string]any `json:"relations"`
			Groups    []map[string]any `json:"groups"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(stateOf(t, root).raw, &doc); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"id": "app", "area": "future-area", "kind": "future-kind", "extra": "group", "members": []any{map[string]any{"repo": "gone", "extra": "node"}, map[string]any{"repo": "core"}}}
	wantRelation := map[string]any{"type": "backend", "strength": "future", "label": "REST", "from": map[string]any{"repo": "web"}, "to": map[string]any{"repo": "core"}}
	if p := doc.Projects[0]; !reflect.DeepEqual(p.Groups, []map[string]any{want}) || !reflect.DeepEqual(p.Relations, []map[string]any{wantRelation}) {
		t.Fatalf("written %s", stateOf(t, root).raw)
	}
	raw, err := json.Marshal(Project{ID: "loop", Name: "Loop", Wrapper: "loop", Repos: []Repo{{ID: "core", Path: "core"}},
		Relations: []Relation{{Type: "backend", From: Node{Repo: "core"}, To: Node{Repo: "core"}}}})
	if err != nil || string(raw) != `{"id":"loop","name":"Loop","wrapper":"loop","repos":[{"id":"core","path":"core"}],"relations":[{"type":"backend","from":{"repo":"core"},"to":{"repo":"core"}}]}` {
		t.Fatalf("no groups, strength or label encoded as %s %v", raw, err)
	}
}

// A part belongs to its repository: set creates it or changes its category
// and leaves the rest of the repository alone.
func TestSetPart(t *testing.T) {
	defs := graph()
	for _, tc := range [][2]string{{"absent", "core"}, {"loop", "absent"}} {
		if _, err := SetPart(&defs, tc[0], tc[1], "deploy", category("infra")); err == nil {
			t.Fatalf("%v accepted", tc)
		} else {
			requireKind(t, err, KindNotFound)
		}
	}
	if changed, err := SetPart(&defs, "loop", "core", "deploy", category("infra")); !changed || err != nil {
		t.Fatalf("new: %v %v", changed, err)
	}
	if changed, err := SetPart(&defs, "loop", "core", "deploy", category("infra")); changed || err != nil {
		t.Fatalf("same: %v %v", changed, err)
	}
	if changed, err := SetPart(&defs, "loop", "core", "openapi", category("docs")); !changed || err != nil {
		t.Fatalf("change: %v %v", changed, err)
	}
	want := Repo{ID: "core", Path: "core", Category: "service", Parts: []Part{{Path: "openapi", Category: "docs"}, {Path: "deploy", Category: "infra"}}}
	if !reflect.DeepEqual(defs.Projects[0].Repos[0], want) || !reflect.DeepEqual(defs.Projects[0].Repos[1:], graph().Projects[0].Repos[1:]) || len(defs.Projects[0].Relations) != 4 {
		t.Fatalf("project %+v", defs.Projects[0])
	}
}

// Removing a part removes the relations that touch it and returns them.
func TestRemovePartRemovesItsRelations(t *testing.T) {
	defs := graph()
	earlier := defs.Projects[0].Relations
	if changed, removed, _, err := RemovePart(&defs, "loop", "core", "absent"); changed || removed != nil || err != nil {
		t.Fatalf("absent part: %v %v %v", changed, removed, err)
	}
	if _, _, _, err := RemovePart(&defs, "loop", "absent", "openapi"); err == nil {
		t.Fatal("unknown repository accepted")
	} else {
		requireKind(t, err, KindNotFound)
	}
	changed, removed, _, err := RemovePart(&defs, "loop", "core", "openapi")
	if !changed || err != nil {
		t.Fatalf("remove: %v %v", changed, err)
	}
	wantRemoved := []Relation{
		{Type: "contract_for", From: Node{Repo: "core", Path: "openapi"}, To: Node{Repo: "core"}},
		{Type: "copy_of", From: Node{Repo: "web", Path: "contract"}, To: Node{Repo: "core", Path: "openapi"}},
	}
	wantKept := []Relation{
		{Type: "backend", From: Node{Repo: "web"}, To: Node{Repo: "core"}},
		{Type: "backend", From: Node{Repo: "cli"}, To: Node{Repo: "core"}},
	}
	if !reflect.DeepEqual(removed, wantRemoved) || !reflect.DeepEqual(defs.Projects[0].Relations, wantKept) || defs.Projects[0].Repos[0].Parts != nil {
		t.Fatalf("removed %+v, project %+v", removed, defs.Projects[0])
	}
	if len(earlier) != 4 || earlier[0].Type != "contract_for" || earlier[1].Type != "backend" {
		t.Fatalf("the earlier slice was changed: %+v", earlier)
	}
}

// A relation joins two nodes of one Project: a repository, or a registered
// part of one.
func TestAddAndRemoveRelation(t *testing.T) {
	defs := graph()
	infra := Relation{Type: "infra_for", From: Node{Repo: "cli"}, To: Node{Repo: "web", Path: "contract"}}
	for name, relation := range map[string]Relation{
		"unknown repository":      {Type: "backend", From: Node{Repo: "absent"}, To: Node{Repo: "core"}},
		"unknown part":            {Type: "backend", From: Node{Repo: "web"}, To: Node{Repo: "core", Path: "absent"}},
		"part of another repo":    {Type: "backend", From: Node{Repo: "cli", Path: "openapi"}, To: Node{Repo: "core"}},
		"repo of another Project": {Type: "backend", From: Node{Repo: "web"}, To: Node{Repo: "core2"}},
	} {
		if _, err := AddRelation(&defs, "loop", relation); err == nil {
			t.Fatalf("%s accepted", name)
		} else {
			requireKind(t, err, KindNotFound)
		}
	}
	if _, err := AddRelation(&defs, "absent", infra); err == nil {
		t.Fatal("unknown Project accepted")
	}
	if changed, err := AddRelation(&defs, "loop", infra); !changed || err != nil {
		t.Fatalf("add: %v %v", changed, err)
	}
	if changed, err := AddRelation(&defs, "loop", infra); changed || err != nil {
		t.Fatalf("same: %v %v", changed, err)
	}
	if got := defs.Projects[0].Relations; len(got) != 5 || !reflect.DeepEqual(got[4], infra) {
		t.Fatalf("relations %+v", got)
	}
	other := infra
	other.Type = "backend"
	if changed, err := RemoveRelation(&defs, "loop", other); changed || err != nil {
		t.Fatalf("remove of a relation that is not there: %v %v", changed, err)
	}
	if changed, err := RemoveRelation(&defs, "loop", infra); !changed || err != nil {
		t.Fatalf("remove: %v %v", changed, err)
	}
	if !reflect.DeepEqual(defs.Projects[0].Relations, graph().Projects[0].Relations) {
		t.Fatalf("relations %+v", defs.Projects[0].Relations)
	}
}

// A repository leaves with its parts and with the relations that touch it or
// one of its parts.
func TestRemoveRepoRemovesItsRelations(t *testing.T) {
	defs := graph()
	want := []Relation{
		{Type: "backend", From: Node{Repo: "web"}, To: Node{Repo: "core"}},
		{Type: "copy_of", From: Node{Repo: "web", Path: "contract"}, To: Node{Repo: "core", Path: "openapi"}},
	}
	if got := RepoRelations(&defs, "loop", "web"); !reflect.DeepEqual(got, want) {
		t.Fatalf("relations of web %+v", got)
	}
	if got := RepoRelations(&defs, "loop", "absent"); got != nil {
		t.Fatalf("relations of an unknown repository %+v", got)
	}
	if changed, err := RemoveRepo(&defs, "loop", "web", "web"); !changed || err != nil {
		t.Fatalf("remove: %v %v", changed, err)
	}
	wantKept := []Relation{
		{Type: "contract_for", From: Node{Repo: "core", Path: "openapi"}, To: Node{Repo: "core"}},
		{Type: "backend", From: Node{Repo: "cli"}, To: Node{Repo: "core"}},
	}
	if !reflect.DeepEqual(defs.Projects[0].Relations, wantKept) || len(defs.Projects[0].Repos) != 2 {
		t.Fatalf("project %+v", defs.Projects[0])
	}
}

func TestMoveRepoRefusesConflictingIncomingRelations(t *testing.T) {
	defs := graph()
	r := Relation{Type: "installs", From: Node{Repo: "core2"}, To: Node{Repo: "cli", Project: "loop"}}
	if _, err := AddRelation(&defs, "other", r); err != nil {
		t.Fatal(err)
	}
	if _, err := RemoveRepo(&defs, "loop", "cli", "cli"); err != nil {
		t.Fatal(err)
	}
	r.To.Repo, r.Strength = "core", "strong"
	if _, err := AddRelation(&defs, "other", r); err != nil {
		t.Fatal(err)
	}
	before := clone(defs)
	changed, err := MoveRepo(&defs, "loop", "core", "cli", "core", "")
	requireKind(t, err, KindConflict)
	for _, want := range []string{"installs", "core2", "cli", "Project loop", "Project other"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("conflict %q does not name %q", err, want)
		}
	}
	if changed || !reflect.DeepEqual(defs, before) {
		t.Fatal("refused move changed the definitions")
	}
}

// A repository that gets a new ID carries its parts, and the relations follow it.
func TestMoveRepoCarriesPartsAndRewritesRelations(t *testing.T) {
	defs := graph()
	if changed, err := MoveRepo(&defs, "loop", "core", "kernel", "kernel", ""); !changed || err != nil {
		t.Fatalf("move: %v %v", changed, err)
	}
	wantRepo := Repo{ID: "kernel", Path: "kernel", Category: "service", Parts: []Part{{Path: "openapi", Category: "contract"}}}
	wantRelations := []Relation{
		{Type: "contract_for", From: Node{Repo: "kernel", Path: "openapi"}, To: Node{Repo: "kernel"}},
		{Type: "backend", From: Node{Repo: "web"}, To: Node{Repo: "kernel"}},
		{Type: "copy_of", From: Node{Repo: "web", Path: "contract"}, To: Node{Repo: "kernel", Path: "openapi"}},
		{Type: "backend", From: Node{Repo: "cli"}, To: Node{Repo: "kernel"}},
	}
	if !reflect.DeepEqual(defs.Projects[0].Repos[0], wantRepo) || !reflect.DeepEqual(defs.Projects[0].Relations, wantRelations) {
		t.Fatalf("project %+v", defs.Projects[0])
	}
}

func TestRepoEqualComparesKnownFieldsWithParts(t *testing.T) {
	root := writeRoot(t, `{"format_version": 1, "projects": [{"id": "loop", "name": "Loop", "wrapper": "loop", "repos": [
		{"id": "core", "path": "core", "category": "service", "extra": 1, "parts": [{"path": "openapi", "category": "contract", "extra": 2}]}]}]}`)
	defs, _, err := Read(root)
	if err != nil {
		t.Fatal(err)
	}
	read := defs.Projects[0].Repos[0]
	same := Repo{ID: "core", Path: "core", Category: "service", Parts: []Part{{Path: "openapi", Category: "contract"}}}
	if !read.Equal(same) || !same.Equal(read) {
		t.Fatal("unknown fields make repositories differ")
	}
	for name, edit := range map[string]func(*Repo){
		"category":      func(r *Repo) { r.Category = "ui" },
		"part category": func(r *Repo) { r.Parts = []Part{{Path: "openapi", Category: "docs"}} },
		"part path":     func(r *Repo) { r.Parts = []Part{{Path: "api", Category: "contract"}} },
		"no parts":      func(r *Repo) { r.Parts = nil },
		"remote":        func(r *Repo) { r.Remote = "git@example.invalid:core.git" },
	} {
		other := same
		edit(&other)
		if read.Equal(other) {
			t.Errorf("%s: equal", name)
		}
	}
}

// Parts and relations are written as they are held, unknown members included,
// and are left out of the file when there are none.
func TestPartsAndRelationsRoundTripAndAreOmittedWhenEmpty(t *testing.T) {
	root := writeRoot(t, `{"format_version": 1, "projects": [{"id": "loop", "name": "Loop", "wrapper": "loop",
		"repos": [{"id": "core", "path": "core", "parts": [{"path": "openapi", "category": "future-kind", "extra": "part"}]}, {"id": "web", "path": "web"}],
		"relations": [{"type": "future_type", "extra": "relation", "from": {"repo": "web", "extra": "node"}, "to": {"repo": "gone", "path": "openapi"}}]}]}`)
	defs, basis, err := Read(root)
	if err != nil {
		t.Fatal(err)
	}
	want := []Relation{{Type: "future_type", From: Node{Repo: "web"}, To: Node{Repo: "gone", Path: "openapi"}}}
	if got := defs.Projects[0].Relations; len(got) != 1 || !got[0].Equal(want[0]) || defs.Projects[0].Repos[0].Parts[0].Category != "future-kind" {
		t.Fatalf("decoded %+v", defs.Projects[0])
	}
	if _, err := Update(root, basis, func(d *Definitions) (bool, error) { return SetRepo(d, "loop", "web", category("ui")) }, accept); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Projects []struct {
			Repos []struct {
				Parts []map[string]any `json:"parts"`
			} `json:"repos"`
			Relations []map[string]any `json:"relations"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(stateOf(t, root).raw, &doc); err != nil {
		t.Fatal(err)
	}
	wantPart := map[string]any{"path": "openapi", "category": "future-kind", "extra": "part"}
	wantRelation := map[string]any{"type": "future_type", "extra": "relation", "from": map[string]any{"repo": "web", "extra": "node"}, "to": map[string]any{"repo": "gone", "path": "openapi"}}
	if p := doc.Projects[0]; !reflect.DeepEqual(p.Repos[0].Parts, []map[string]any{wantPart}) || !reflect.DeepEqual(p.Relations, []map[string]any{wantRelation}) {
		t.Fatalf("written %s", stateOf(t, root).raw)
	}
	raw, err := json.Marshal(Project{ID: "loop", Name: "Loop", Wrapper: "loop", Repos: []Repo{{ID: "core", Path: "core"}}})
	if err != nil || string(raw) != `{"id":"loop","name":"Loop","wrapper":"loop","repos":[{"id":"core","path":"core"}]}` {
		t.Fatalf("empty parts and relations encoded as %s %v", raw, err)
	}
}

func TestUpdateMutatesACopyOfPartsAndRelations(t *testing.T) {
	root := writeRoot(t, `{"format_version": 1, "projects": [{"id": "loop", "name": "Loop", "wrapper": "loop",
		"repos": [{"id": "core", "path": "core", "parts": [{"path": "openapi", "category": "contract"}]}],
		"relations": [{"type": "contract_for", "from": {"repo": "core", "path": "openapi"}, "to": {"repo": "core"}}],
		"groups": [{"id": "api", "area": "system", "members": [{"repo": "core"}]}]}]}`)
	var current Definitions
	calls := 0
	check := func(d Definitions) error {
		calls++
		if calls == 1 {
			current = d
		}
		return nil
	}
	mutate := func(d *Definitions) (bool, error) {
		d.Projects[0].Repos[0].Parts[0].Category = "changed"
		d.Projects[0].Relations[0].Type = "changed"
		d.Projects[0].Groups[0].Members[0].Repo = "changed"
		return false, errors.New("stop")
	}
	if _, err := Update(root, basisOf(t, root), mutate, check); err == nil {
		t.Fatal("mutate error ignored")
	}
	if p := current.Projects[0]; p.Repos[0].Parts[0].Category != "contract" || p.Relations[0].Type != "contract_for" || p.Groups[0].Members[0].Repo != "core" {
		t.Fatalf("current definitions were mutated: %+v", p)
	}
}

// category is the properties that set only the category.
func category(value string) NodeProperties { return NodeProperties{Category: &value} }

// set changes only the properties given: a purpose or under construction left
// out stays, an empty purpose and false remove them, and a new part needs a
// category.
func TestSetRepoAndPartKeepThePropertiesLeftOut(t *testing.T) {
	defs := graph()
	purpose, yes, no, empty := "Plans trains", true, false, ""
	if changed, err := SetRepo(&defs, "loop", "core", NodeProperties{Purpose: &purpose, UnderConstruction: &yes}); !changed || err != nil {
		t.Fatalf("purpose: %v %v", changed, err)
	}
	if changed, err := SetRepo(&defs, "loop", "core", category("service")); changed || err != nil {
		t.Fatalf("same category: %v %v", changed, err)
	}
	want := graph().Projects[0].Repos[0]
	want.Purpose, want.UnderConstruction = purpose, true
	if got := defs.Projects[0].Repos[0]; !reflect.DeepEqual(got, want) {
		t.Fatalf("repo %+v", got)
	}
	if changed, err := SetPart(&defs, "loop", "core", "openapi", NodeProperties{Purpose: &purpose, UnderConstruction: &yes}); !changed || err != nil {
		t.Fatalf("part purpose: %v %v", changed, err)
	}
	if got := defs.Projects[0].Repos[0].Parts[0]; got != (Part{Path: "openapi", Category: "contract", Purpose: purpose, UnderConstruction: true}) {
		t.Fatalf("part %+v", got)
	}
	if _, err := SetPart(&defs, "loop", "core", "deploy", NodeProperties{Purpose: &purpose}); err == nil || !strings.Contains(err.Error(), "core:deploy is no registered part; a new part needs a category") {
		t.Fatalf("new part without category: %v", err)
	} else {
		requireKind(t, err, KindUsage)
	}
	for _, set := range []func() (bool, error){
		func() (bool, error) {
			return SetRepo(&defs, "loop", "core", NodeProperties{Purpose: &empty, UnderConstruction: &no})
		},
		func() (bool, error) {
			return SetPart(&defs, "loop", "core", "openapi", NodeProperties{Purpose: &empty, UnderConstruction: &no})
		},
	} {
		if changed, err := set(); !changed || err != nil {
			t.Fatalf("remove: %v %v", changed, err)
		}
	}
	if !reflect.DeepEqual(defs, graph()) {
		t.Fatalf("after removing purpose and under construction %+v", defs.Projects[0].Repos[0])
	}
}

// An external is a node outside the Project, with a name. A relation may end
// in one, never start in one, and an external is never a group member. An
// external is removed only when no relation ends in it.
func TestSetAndRemoveExternal(t *testing.T) {
	defs := graph()
	if changed, err := SetExternal(&defs, "loop", External{ID: "maps", Name: "Map service"}); !changed || err != nil {
		t.Fatalf("new: %v %v", changed, err)
	}
	if changed, err := SetExternal(&defs, "loop", External{ID: "pay", Name: "Payments"}); !changed || err != nil {
		t.Fatalf("second: %v %v", changed, err)
	}
	if changed, err := SetExternal(&defs, "loop", External{ID: "maps", Name: "Map service"}); changed || err != nil {
		t.Fatalf("same: %v %v", changed, err)
	}
	if changed, err := SetExternal(&defs, "loop", External{ID: "maps", Name: "Maps"}); !changed || err != nil {
		t.Fatalf("rename: %v %v", changed, err)
	}
	if got := defs.Projects[0].Externals; !reflect.DeepEqual(got, []External{{ID: "maps", Name: "Maps"}, {ID: "pay", Name: "Payments"}}) {
		t.Fatalf("externals %+v", got)
	}
	toMaps := Relation{Type: "reads", Strength: "strong", From: Node{Repo: "core"}, To: Node{External: "maps"}}
	if changed, err := AddRelation(&defs, "loop", toMaps); !changed || err != nil {
		t.Fatalf("relation to external: %v %v", changed, err)
	}
	for name, test := range map[string]struct {
		relation Relation
		kind     Kind
		want     string
	}{
		"unknown external": {Relation{Type: "reads", From: Node{Repo: "core"}, To: Node{External: "absent"}}, KindNotFound, "external absent is not defined in Project loop"},
		"from external":    {Relation{Type: "reads", From: Node{External: "maps"}, To: Node{Repo: "core"}}, KindUsage, "a relation starts in a repository or part, not in external maps"},
	} {
		if _, err := AddRelation(&defs, "loop", test.relation); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: %v", name, err)
		} else {
			requireKind(t, err, test.kind)
		}
	}
	if _, err := SetGroup(&defs, "loop", Group{ID: "x", Area: "system", Members: []Node{{External: "maps"}}}); err == nil || !strings.Contains(err.Error(), "external maps cannot be a group member") {
		t.Fatalf("external as group member: %v", err)
	}
	if _, err := RemoveExternal(&defs, "loop", "maps"); err == nil || !strings.Contains(err.Error(), "external maps has relations: reads core -> external maps") {
		t.Fatalf("remove with relation: %v", err)
	} else {
		requireKind(t, err, KindConflict)
	}
	if changed, err := RemoveRelation(&defs, "loop", toMaps); !changed || err != nil {
		t.Fatalf("remove relation: %v %v", changed, err)
	}
	if changed, err := RemoveExternal(&defs, "loop", "maps"); !changed || err != nil {
		t.Fatalf("remove: %v %v", changed, err)
	}
	if changed, err := RemoveExternal(&defs, "loop", "maps"); changed || err != nil {
		t.Fatalf("remove of an external that is not there: %v %v", changed, err)
	}
	if changed, err := RemoveExternal(&defs, "loop", "pay"); !changed || err != nil || defs.Projects[0].Externals != nil {
		t.Fatalf("remove last: %v %v %+v", changed, err, defs.Projects[0].Externals)
	}
	if _, err := SetExternal(&defs, "absent", External{ID: "maps", Name: "Maps"}); err == nil {
		t.Fatal("unknown Project accepted")
	}
}

// Purpose, under construction, externals and external ends are written as they
// are held with their unknown fields, and left out when not set; an external
// end has no repo.
func TestPurposeExternalsAndUnderConstructionRoundTrip(t *testing.T) {
	root := writeRoot(t, `{"format_version": 1, "projects": [{"id": "loop", "name": "Loop", "wrapper": "loop",
		"repos": [{"id": "core", "path": "core", "purpose": "Plans", "under_construction": true, "parts": [{"path": "api", "category": "contract", "purpose": "API", "under_construction": true}]}, {"id": "web", "path": "web"}],
		"externals": [{"id": "maps", "name": "Maps", "extra": "external"}],
		"relations": [{"type": "reads", "from": {"repo": "core"}, "to": {"external": "maps", "extra": "end"}}],
		"groups": [{"id": "app", "area": "system", "under_construction": true, "members": [{"repo": "core"}]}]}]}`)
	defs, basis, err := Read(root)
	if err != nil {
		t.Fatal(err)
	}
	p := defs.Projects[0]
	if r := p.Repos[0]; r.Purpose != "Plans" || !r.UnderConstruction || r.Parts[0].Purpose != "API" || !r.Parts[0].UnderConstruction || !p.Groups[0].UnderConstruction ||
		len(p.Externals) != 1 || p.Externals[0].Name != "Maps" || !p.Relations[0].To.Equal(Node{External: "maps"}) {
		t.Fatalf("decoded %+v", p)
	}
	if _, err := Update(root, basis, func(d *Definitions) (bool, error) { return SetRepo(d, "loop", "web", category("ui")) }, accept); err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Projects []map[string]any `json:"projects"`
	}
	if err := json.Unmarshal(stateOf(t, root).raw, &doc); err != nil {
		t.Fatal(err)
	}
	got := doc.Projects[0]
	if want := []any{map[string]any{"id": "maps", "name": "Maps", "extra": "external"}}; !reflect.DeepEqual(got["externals"], want) {
		t.Fatalf("externals written %s", stateOf(t, root).raw)
	}
	if want := map[string]any{"external": "maps", "extra": "end"}; !reflect.DeepEqual(got["relations"].([]any)[0].(map[string]any)["to"], want) {
		t.Fatalf("external end written %s", stateOf(t, root).raw)
	}
	if !strings.Contains(string(stateOf(t, root).raw), `"purpose": "API",`) {
		t.Fatalf("part purpose written %s", stateOf(t, root).raw)
	}
	raw, err := json.Marshal(Project{ID: "loop", Name: "Loop", Wrapper: "loop", Repos: []Repo{{ID: "core", Path: "core", Parts: []Part{{Path: "api", Category: "contract"}}}},
		Groups: []Group{{ID: "g", Area: "system", Members: []Node{{Repo: "core"}}}}})
	if err != nil || string(raw) != `{"id":"loop","name":"Loop","wrapper":"loop","repos":[{"id":"core","path":"core","parts":[{"path":"api","category":"contract"}]}],"groups":[{"id":"g","area":"system","members":[{"repo":"core"}]}]}` {
		t.Fatalf("nothing new encoded as %s %v", raw, err)
	}
}

// The owner of a Project names an agent defined in it; the error for another
// name lists the agents that are. An empty owner removes it.
func TestSetOwner(t *testing.T) {
	defs := Definitions{FormatVersion: 1, Projects: []Project{
		{ID: "ply", Agents: []Agent{{Name: "ply-plan"}, {Name: "plyapp-plan"}}},
		{ID: "loop", Agents: []Agent{{Name: "loop-plan"}}},
		{ID: "bare"},
	}}
	for _, tc := range []struct{ project, owner, want string }{
		{"ply", "loop-plan", "agent loop-plan is not defined in Project ply; defined agents: ply-plan, plyapp-plan"},
		{"bare", "ply-plan", "agent ply-plan is not defined in Project bare; it defines no agents"},
		{"absent", "ply-plan", "Project absent is not defined"},
	} {
		if _, err := SetOwner(&defs, tc.project, tc.owner); err == nil || !strings.HasSuffix(err.Error(), ": "+tc.want) {
			t.Errorf("%+v: %v", tc, err)
		} else {
			requireKind(t, err, KindNotFound)
		}
	}
	for _, step := range []struct {
		owner   string
		changed bool
	}{{"ply-plan", true}, {"ply-plan", false}, {"plyapp-plan", true}, {"", true}, {"", false}} {
		if changed, err := SetOwner(&defs, "ply", step.owner); changed != step.changed || err != nil || defs.Projects[0].Owner != step.owner {
			t.Fatalf("%+v: %v %v %q", step, changed, err, defs.Projects[0].Owner)
		}
	}
	if defs.Projects[1].Owner != "" || defs.Projects[2].Owner != "" {
		t.Fatalf("other Projects %+v", defs.Projects)
	}
}

// A renamed agent stays the owner of its Project under the new name; the
// owner of another Project is not touched.
func TestRenameAgentFollowsTheOwner(t *testing.T) {
	defs := Definitions{FormatVersion: 1, Projects: []Project{
		{ID: "ply", Owner: "ply-plan", Agents: []Agent{{Name: "ply-plan"}, {Name: "plyapp-plan"}}},
		{ID: "loop", Owner: "loop-plan", Agents: []Agent{{Name: "loop-plan"}}},
	}}
	if changed, err := RenameAgent(&defs, "ply", "plyapp-plan", "plyapp-utvikling"); !changed || err != nil || defs.Projects[0].Owner != "ply-plan" {
		t.Fatalf("rename of another agent: %v %v %q", changed, err, defs.Projects[0].Owner)
	}
	if changed, err := RenameAgent(&defs, "ply", "ply-plan", "plybuild-plan"); !changed || err != nil {
		t.Fatalf("rename of the owner: %v %v", changed, err)
	}
	if defs.Projects[0].Owner != "plybuild-plan" || defs.Projects[1].Owner != "loop-plan" {
		t.Fatalf("owners %q %q", defs.Projects[0].Owner, defs.Projects[1].Owner)
	}
}

// An owner is kept as written when the definition it names is gone, and is
// written back unchanged by an update of something else.
func TestOwnerWithoutDefinitionIsReadAndKept(t *testing.T) {
	root := writeRoot(t, `{"format_version":1,"projects":[{"id":"ply","name":"Ply","wrapper":"ply","owner":"gone-plan","repos":[{"id":"ply","path":"ply/main"}]}]}`)
	result, err := Update(root, basisOf(t, root), func(d *Definitions) (bool, error) {
		if d.Projects[0].Owner != "gone-plan" {
			t.Fatalf("read owner %q", d.Projects[0].Owner)
		}
		return MoveRepo(d, "ply", "ply", "ply", "ply/moved", "")
	}, accept)
	if err != nil || !result.Changed || !strings.Contains(string(stateOf(t, root).raw), `"owner": "gone-plan"`) {
		t.Fatalf("update = %+v, %v: %s", result, err, stateOf(t, root).raw)
	}
}

func TestRelationTargetProjectIsPartOfItsIdentity(t *testing.T) {
	defs := graph()
	local := defs.Projects[0].Relations[1]
	qualified := local
	qualified.To.Project = "loop"
	if changed, err := AddRelation(&defs, "loop", qualified); changed || err != nil {
		t.Fatalf("same local target: changed %v, err %v", changed, err)
	}
	if changed, err := RemoveRelation(&defs, "loop", qualified); !changed || err != nil {
		t.Fatalf("remove local target by explicit Project: changed %v, err %v", changed, err)
	}
	if _, err := AddRelation(&defs, "loop", qualified); err != nil {
		t.Fatal(err)
	}
	relations := defs.Projects[0].Relations
	if got := relations[len(relations)-1]; !got.Equal(local) {
		t.Fatalf("stored local relation = %+v", got)
	}

	// A dangling target may share an ID with a current local repository.
	foreign := local
	foreign.To.Project = "other"
	defs.Projects[0].Relations = append(relations, foreign)
	if got := RepoRelations(&defs, "loop", "core"); len(got) != len(relations) {
		t.Fatalf("relations affected by local removal = %+v", got)
	}
	if _, err := MoveRepo(&defs, "loop", "core", "api", "api", ""); err != nil {
		t.Fatal(err)
	}
	if changed, err := RemoveRelation(&defs, "loop", local); changed || err != nil {
		t.Fatalf("local removal matched the foreign target: changed %v, err %v", changed, err)
	}
	if changed, err := RemoveRelation(&defs, "loop", foreign); !changed || err != nil {
		t.Fatalf("remove dangling foreign target: changed %v, err %v", changed, err)
	}
}

func TestOnlyRepositoryRelationTargetsCanNameAProject(t *testing.T) {
	defs := graph()
	for _, r := range []Relation{
		{Type: "reads", From: Node{Repo: "web", Project: "loop"}, To: Node{Repo: "core"}},
		{Type: "reads", From: Node{Repo: "web"}, To: Node{External: "maps", Project: "loop"}},
	} {
		_, err := AddRelation(&defs, "loop", r)
		requireKind(t, err, KindUsage)
		_, err = RemoveRelation(&defs, "loop", r)
		requireKind(t, err, KindUsage)
	}
	_, err := SetGroup(&defs, "loop", Group{ID: "app", Area: "system", Members: []Node{{Repo: "web", Project: "loop"}}})
	requireKind(t, err, KindUsage)
}

func TestProfileIDsAndClone(t *testing.T) {
	d := Definitions{}
	for _, id := range []string{"-day", "day\nnight", strings.Repeat("x", 65)} {
		if _, err := d.SaveProfile(Profile{ID: id, Name: "Day", Agents: []string{}}); err == nil {
			t.Errorf("accepted id %q", id)
		}
	}
	d.Profiles = []Profile{{ID: "day", Agents: []string{"one"}}}
	copy := clone(d)
	copy.Profiles[0].ID = "night"
	copy.Profiles[0].Agents[0] = "two"
	if d.Profiles[0].ID != "day" || d.Profiles[0].Agents[0] != "one" {
		t.Fatalf("clone modified original %+v", d.Profiles)
	}
}

func TestCompanionPartTargetsFollowRegistrationChanges(t *testing.T) {
	d := Definitions{Projects: []Project{{
		ID: "demo",
		Repos: []Repo{
			{ID: "apps", Path: "apps", Parts: []Part{{Path: "a"}, {Path: "b"}}},
			{ID: "tools", Path: "tools"},
		},
		Companions: []Companion{{Role: "planning", Path: "plan", Repos: []string{"apps:a", "apps:b", "tools"}}},
	}}}
	c := func() Companion { return d.Projects[0].Companions[0] }
	if c().Covers("apps") {
		t.Fatal("a part plan covered the entire repository")
	}
	if _, err := MoveRepo(&d, "demo", "apps", "shared", "apps", ""); err != nil {
		t.Fatal(err)
	}
	if got := c().Repos; !reflect.DeepEqual(got, []string{"shared:a", "shared:b", "tools"}) {
		t.Fatalf("move: %v", got)
	}
	if _, _, _, err := RemovePart(&d, "demo", "shared", "a"); err != nil {
		t.Fatal(err)
	}
	if got := c().Repos; !reflect.DeepEqual(got, []string{"shared:b", "tools"}) {
		t.Fatalf("remove part: %v", got)
	}
	if _, err := RemoveRepo(&d, "demo", "shared", "apps"); err != nil {
		t.Fatal(err)
	}
	if got := c().Repos; !reflect.DeepEqual(got, []string{"tools"}) {
		t.Fatalf("remove repo: %v", got)
	}
}

func TestRemovingLastPartTargetUnregistersOnlyItsPlanningCompanion(t *testing.T) {
	d := Definitions{Projects: []Project{{
		ID: "demo",
		Repos: []Repo{
			{ID: "apps", Path: "apps", Parts: []Part{{Path: "a"}, {Path: "b"}}},
			{ID: "plan", Path: "plan"},
		},
		Companions: []Companion{
			{Role: "planning", Path: "plan", Repos: []string{"apps:a"}},
			{Role: "docs", Path: "plan"},
			{Role: "planning", Path: "both", Repos: []string{"apps:a", "apps:b"}},
			{Role: "planning", Path: "whole-repo", Repos: []string{"apps"}},
			{Role: "planning", Path: "whole-project"},
		},
	}}}
	if _, _, _, err := RemovePart(&d, "demo", "apps", "a"); err != nil {
		t.Fatal(err)
	}
	want := []Companion{
		{Role: "docs", Path: "plan"},
		{Role: "planning", Path: "both", Repos: []string{"apps:b"}},
		{Role: "planning", Path: "whole-repo", Repos: []string{"apps"}},
		{Role: "planning", Path: "whole-project"},
	}
	if got := d.Projects[0].Companions; !reflect.DeepEqual(got, want) {
		t.Errorf("after removing one part: %+v", got)
	}
	if _, err := RemoveRepo(&d, "demo", "apps", "apps"); err != nil {
		t.Fatal(err)
	}
	want = []Companion{
		{Role: "docs", Path: "plan"},
		{Role: "planning", Path: "whole-repo"},
		{Role: "planning", Path: "whole-project"},
	}
	if got := d.Projects[0].Companions; !reflect.DeepEqual(got, want) {
		t.Errorf("after removing the host repository: %+v", got)
	}
	if got := d.Projects[0].Repos; !reflect.DeepEqual(got, []Repo{{ID: "plan", Path: "plan"}}) {
		t.Fatalf("registered planning repository: %+v", got)
	}
}

func TestAddingCoveredPlanningTargetsKeepsStoredOrder(t *testing.T) {
	c := Companion{Repos: []string{"web:forms", "api"}}
	if c.AddTargets([]string{"api:spec", "web:forms"}) || !reflect.DeepEqual(c.Repos, []string{"web:forms", "api"}) {
		t.Fatalf("covered targets rewrote %v", c.Repos)
	}
}
