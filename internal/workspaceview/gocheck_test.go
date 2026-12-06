package workspaceview

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// goWork is a go.work that lists the directories given with use.
func goWork(dirs ...string) string {
	return "go 1.27\n\nuse (\n\t" + strings.Join(dirs, "\n\t") + "\n)\n"
}

func goMod(lines ...string) string {
	return "module example.test/m\n\n" + strings.Join(lines, "\n") + "\n"
}

func writeGoMods(t *testing.T, repo string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		p := filepath.Join(repo, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func commitGoRepo(t *testing.T, repo, message string) string {
	t.Helper()
	inventoryGit(t, repo, "add", ".")
	inventoryGit(t, repo, "commit", "-m", message)
	return inventoryGit(t, repo, "rev-parse", "HEAD")
}

func goProject(t *testing.T, d taskwork.Dependencies, root, target string, repos ...string) {
	t.Helper()
	in := workspace.ProjectAddInput{ProjectID: "project", Name: "Go", Wrapper: root}
	for _, id := range repos {
		in.Repos = append(in.Repos, workspace.RepoInput{RepoID: workspace.RepoID(id), Path: filepath.Join(root, id)})
	}
	if _, err := workspace.AddProject(d.Dependencies, in); err != nil {
		t.Fatal(err)
	}
	if target == "" {
		return
	}
	if changed, err := workspace.SetProjectGoToolchain(d.Dependencies, "project", target); err != nil || !changed {
		t.Fatalf("set target: %v %v", changed, err)
	}
}

func extraGoRepo(t *testing.T, root, id string) string {
	t.Helper()
	repo := filepath.Join(root, id)
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	inventoryGit(t, repo, "init", "-b", "main")
	return repo
}

// goRows renders every row as repo:reason and repo:path:go:toolchain:status,
// followed by :detail when the row has one.
func goRows(r GoCheckResult) []string {
	text := func(s *string) string {
		if s == nil {
			return "<null>"
		}
		return *s
	}
	out := []string{}
	for _, repo := range r.Repos {
		if repo.GoMods == nil {
			out = append(out, repo.Repo+":gomods is null")
		}
		if repo.Reason != nil || len(repo.GoMods) == 0 {
			out = append(out, repo.Repo+":"+text(repo.Reason))
		}
		for _, m := range repo.GoMods {
			row := fmt.Sprintf("%s:%s:%s:%s:%s", repo.Repo, m.Path, text(m.Go), text(m.Toolchain), m.Status)
			if m.Detail != "" {
				row += ":" + m.Detail
			}
			out = append(out, row)
		}
	}
	return out
}

func checkGoJSON(t *testing.T, d taskwork.Dependencies, o ModuleOptions) GoCheckResult {
	t.Helper()
	out, err := CheckGo(d, o)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(b, &keys); err != nil || string(keys["kind"]) != `"PlyGoCheck@1"` || string(keys["schema_version"]) != "1" || keys["target"] == nil || keys["status"] == nil || keys["repos"] == nil || keys["project"] == nil {
		t.Fatalf("readback %s %v", b, err)
	}
	return out
}

// Every status of a go.mod, several go.mod in one repo through go.work, and a
// commit instead of the work tree.
func TestCheckGoReportsEachStatusFromACommit(t *testing.T) {
	d, root, repo := moduleRepo(t)
	writeGoMods(t, repo, map[string]string{
		"go.work":               goWork(".", "./tools", "./old", "./broken", "./twice", "./nomodule", "./banana", "./noname", "./unclosed", "./block"),
		"go.mod":                goMod("go 1.27", "", "toolchain go1.27.4 // the target"),
		"tools/go.mod":          goMod("go 1.26.0"),
		"old/go.mod":            goMod("go 1.26", "toolchain go1.26.10"),
		"broken/go.mod":         goMod("go 1.27 1.28", "toolchain go1.27.4"),
		"twice/go.mod":          goMod("go 1.27", "toolchain go1.27.4", "toolchain go1.27.4"),
		"nomodule/go.mod":       "go 1.27\ntoolchain go1.27.4\n",
		"banana/go.mod":         goMod("go banana", "toolchain go1.27.4"),
		"noname/go.mod":         "module\ngo 1.27\ntoolchain go1.27.4\n",
		"unclosed/go.mod":       goMod("go 1.27", "toolchain go1.27.4", "require ("),
		"block/go.mod":          "module (\nexample.test/m\n)\ngo 1.27\ntoolchain go1.27.4\n",
		"vendor/dep/go.mod":     goMod("go 1.20"),
		"a/testdata/m/go.mod":   goMod("go 1.20"),
		".hidden/go.mod":        goMod("go 1.20"),
		"build/go.mod":          goMod("go 1.20"),
		"x/node_modules/go.mod": goMod("go 1.20"),
		"y/go.mod.bak":          goMod("go 1.20"),
		"README.md":             "toolchain go1.1.1\n",
	})
	if err := os.Mkdir(filepath.Join(repo, "l"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../go.mod", filepath.Join(repo, "l", "go.mod")); err != nil {
		t.Fatal(err)
	}
	commitGoRepo(t, repo, "first")
	// The work tree differs from HEAD and is not read.
	writeGoMods(t, repo, map[string]string{"go.mod": goMod("go 1.27", "toolchain go1.20.1"), "uncommitted/go.mod": goMod("go 1.20"), "go.work": goWork("./uncommitted")})
	goProject(t, d, root, "go1.27.4", "repo")

	out := checkGoJSON(t, d, ModuleOptions{ProjectID: "project"})
	want := []string{
		"repo:banana/go.mod:<null>:<null>:unparsable",
		"repo:block/go.mod:1.27:go1.27.4:ok",
		"repo:broken/go.mod:<null>:<null>:unparsable",
		"repo:go.mod:1.27:go1.27.4:ok",
		"repo:nomodule/go.mod:<null>:<null>:unparsable",
		"repo:noname/go.mod:<null>:<null>:unparsable",
		"repo:old/go.mod:1.26:go1.26.10:differs",
		"repo:tools/go.mod:1.26.0:<null>:toolchain_missing",
		"repo:twice/go.mod:<null>:<null>:unparsable",
		"repo:unclosed/go.mod:<null>:<null>:unparsable",
	}
	if got := goRows(out); !reflect.DeepEqual(got, want) {
		t.Fatalf("rows\n got %v\nwant %v", got, want)
	}
	if out.Project != "project" || out.Target == nil || *out.Target != "go1.27.4" || out.Status != "deviations" || !out.Failed() {
		t.Fatalf("result %+v", out)
	}
}

func TestCheckGoIsOKWhenEveryToolchainIsTheTarget(t *testing.T) {
	d, root, repo := moduleRepo(t)
	writeGoMods(t, repo, map[string]string{"go.mod": goMod("go 1.27.4", "toolchain go1.27.4"), "sub/go.mod": goMod("go 1.25", "toolchain go1.27.4"), "go.work": goWork("./sub")})
	commitGoRepo(t, repo, "first")
	docs := extraGoRepo(t, root, "docs")
	writeGoMods(t, docs, map[string]string{"README.md": "no Go here\n", "pom.xml": "<project/>\n"})
	commitGoRepo(t, docs, "docs")
	goProject(t, d, root, "go1.27.4", "repo", "docs")

	out := checkGoJSON(t, d, ModuleOptions{ProjectID: "project"})
	want := []string{"docs:<null>", "repo:go.mod:1.27.4:go1.27.4:ok", "repo:sub/go.mod:1.25:go1.27.4:ok"}
	if got := goRows(out); !reflect.DeepEqual(got, want) || out.Status != "ok" || out.Failed() {
		t.Fatalf("rows %v status %s failed %v", got, out.Status, out.Failed())
	}
	b, err := json.Marshal(out.Repos[0])
	if err != nil || string(b) != `{"repo":"docs","reason":null,"gomods":[]}` {
		t.Fatalf("repo without go.mod: %s %v", b, err)
	}
	b, err = json.Marshal(out.Repos[1].GoMods[0])
	if err != nil || string(b) != `{"path":"go.mod","go":"1.27.4","toolchain":"go1.27.4","status":"ok"}` {
		t.Fatalf("go.mod row: %s %v", b, err)
	}
	only := checkGoJSON(t, d, ModuleOptions{ProjectID: "project", RepoID: "docs"})
	if got := goRows(only); !reflect.DeepEqual(got, []string{"docs:<null>"}) || only.Status != "ok" {
		t.Fatalf("--repo rows %v status %s", got, only.Status)
	}
}

func TestCheckGoReadsTheNamedCommit(t *testing.T) {
	d, root, repo := moduleRepo(t)
	writeGoMods(t, repo, map[string]string{"go.mod": goMod("go 1.26", "toolchain go1.26.10")})
	first := commitGoRepo(t, repo, "first")
	writeGoMods(t, repo, map[string]string{"go.mod": goMod("go 1.27", "toolchain go1.27.4")})
	commitGoRepo(t, repo, "second")
	goProject(t, d, root, "go1.27.4", "repo")

	if out := checkGoJSON(t, d, ModuleOptions{ProjectID: "project", RepoID: "repo"}); out.Status != "ok" {
		t.Fatalf("HEAD: %v", goRows(out))
	}
	out := checkGoJSON(t, d, ModuleOptions{ProjectID: "project", RepoID: "repo", Commit: first[:10]})
	if got := goRows(out); !reflect.DeepEqual(got, []string{"repo:go.mod:1.26:go1.26.10:differs"}) || out.Status != "deviations" {
		t.Fatalf("older commit %v status %s", got, out.Status)
	}
	out = checkGoJSON(t, d, ModuleOptions{ProjectID: "project", RepoID: "repo", Commit: "no-such-ref"})
	if got := goRows(out); !reflect.DeepEqual(got, []string{"repo:commit_unknown"}) || out.Status != "deviations" || !out.Failed() {
		t.Fatalf("unknown commit %v status %s failed %v", got, out.Status, out.Failed())
	}
}

// A nested go.mod that go.work does not list is not part of the build of the
// repo and is not read, as go itself does not enter nested modules.
func TestCheckGoIgnoresNestedGoMod(t *testing.T) {
	d, root, repo := moduleRepo(t)
	writeGoMods(t, repo, map[string]string{
		"go.mod":                 goMod("go 1.27", "toolchain go1.27.4"),
		"fixtures/at9/go.mod":    goMod("go 1.20"),
		"tools/go.mod":           goMod("go 1.26", "toolchain go1.26.10"),
		"broken/go.mod":          "not a go.mod\n",
		"fixtures/at9/go.work":   goWork("./deeper"),
		"fixtures/deeper/go.mod": goMod("go 1.20"),
	})
	commitGoRepo(t, repo, "first")
	// Neither a go.mod nor a go.work in the root: no Go repo, also with nested go.mod.
	nested := extraGoRepo(t, root, "nested")
	writeGoMods(t, nested, map[string]string{"a/go.mod": goMod("go 1.20"), "a/go.work": goWork(".")})
	commitGoRepo(t, nested, "nested")
	goProject(t, d, root, "go1.27.4", "repo", "nested")

	out := checkGoJSON(t, d, ModuleOptions{ProjectID: "project"})
	want := []string{"nested:<null>", "repo:go.mod:1.27:go1.27.4:ok"}
	if got := goRows(out); !reflect.DeepEqual(got, want) || out.Status != "ok" || out.Failed() {
		t.Fatalf("rows %v status %s failed %v", got, out.Status, out.Failed())
	}
}

// The modules go.work in the root lists with use are read, with or without a
// go.mod in the root, and a module listed twice gives one row.
func TestCheckGoReadsTheModulesOfGoWork(t *testing.T) {
	d, root, repo := moduleRepo(t)
	writeGoMods(t, repo, map[string]string{
		"go.work":             "go 1.27\n\nuse ./a\n\nuse (\n\t./b/c // nested\n\ta\n\t./vendor/v\n)\n",
		"a/go.mod":            goMod("go 1.27", "toolchain go1.27.4"),
		"b/c/go.mod":          goMod("go 1.26", "toolchain go1.26.10"),
		"vendor/v/go.mod":     goMod("go 1.26"),
		"b/go.mod":            goMod("go 1.20"),
		"unlisted/sub/go.mod": goMod("go 1.20"),
	})
	commitGoRepo(t, repo, "first")
	both := extraGoRepo(t, root, "both")
	writeGoMods(t, both, map[string]string{
		"go.work":      goWork(".", "./tools"),
		"go.mod":       goMod("go 1.27", "toolchain go1.27.4"),
		"tools/go.mod": goMod("go 1.27", "toolchain go1.27.4"),
	})
	commitGoRepo(t, both, "both")
	// go.work does not have to list the root for its go.mod to be read.
	rootOnly := extraGoRepo(t, root, "rootonly")
	writeGoMods(t, rootOnly, map[string]string{
		"go.work":      goWork("./tools"),
		"go.mod":       goMod("go 1.27", "toolchain go1.27.4"),
		"tools/go.mod": goMod("go 1.27", "toolchain go1.27.4"),
	})
	commitGoRepo(t, rootOnly, "rootonly")
	goProject(t, d, root, "go1.27.4", "repo", "both", "rootonly")

	out := checkGoJSON(t, d, ModuleOptions{ProjectID: "project"})
	want := []string{
		"both:go.mod:1.27:go1.27.4:ok",
		"both:tools/go.mod:1.27:go1.27.4:ok",
		"repo:a/go.mod:1.27:go1.27.4:ok",
		"repo:b/c/go.mod:1.26:go1.26.10:differs",
		"repo:vendor/v/go.mod:1.26:<null>:toolchain_missing",
		"rootonly:go.mod:1.27:go1.27.4:ok",
		"rootonly:tools/go.mod:1.27:go1.27.4:ok",
	}
	if got := goRows(out); !reflect.DeepEqual(got, want) || out.Status != "deviations" {
		t.Fatalf("rows\n got %v\nwant %v\nstatus %s", got, want, out.Status)
	}
}

// A use path without a go.mod in the commit, and a go.work that cannot be
// parsed, give an unparsable row that says why.
func TestCheckGoExplainsAnInvalidUsePath(t *testing.T) {
	d, root, repo := moduleRepo(t)
	writeGoMods(t, repo, map[string]string{
		"go.work":         goWork(".", "./missing", "./nomod", "../outside", "./ok"),
		"nomod/README.md": "no go.mod here\n",
		"ok/go.mod":       goMod("go 1.27", "toolchain go1.27.4"),
	})
	if err := os.Symlink("../ok/go.mod", filepath.Join(repo, "nomod", "go.mod")); err != nil {
		t.Fatal(err)
	}
	commitGoRepo(t, repo, "first")
	broken := extraGoRepo(t, root, "broken")
	writeGoMods(t, broken, map[string]string{"go.work": "go 1.27\nbanana ./a\n", "go.mod": goMod("go 1.27", "toolchain go1.27.4"), "a/go.mod": goMod("go 1.20")})
	commitGoRepo(t, broken, "broken")
	goProject(t, d, root, "go1.27.4", "repo", "broken")

	out := checkGoJSON(t, d, ModuleOptions{ProjectID: "project"})
	want := []string{
		"broken:go.mod:1.27:go1.27.4:ok",
		"broken:go.work:<null>:<null>:unparsable:go.work:2: unknown directive: banana",
		"repo:../outside/go.mod:<null>:<null>:unparsable:go.work lists use ../outside, and the commit has no regular file ../outside/go.mod",
		"repo:go.mod:<null>:<null>:unparsable:go.work lists use ., and the commit has no regular file go.mod",
		"repo:missing/go.mod:<null>:<null>:unparsable:go.work lists use ./missing, and the commit has no regular file missing/go.mod",
		"repo:nomod/go.mod:<null>:<null>:unparsable:go.work lists use ./nomod, and the commit has no regular file nomod/go.mod",
		"repo:ok/go.mod:1.27:go1.27.4:ok",
	}
	if got := goRows(out); !reflect.DeepEqual(got, want) || out.Status != "deviations" || !out.Failed() {
		t.Fatalf("rows\n got %v\nwant %v\nstatus %s", got, want, out.Status)
	}
	b, err := json.Marshal(out.Repos[1].GoMods[2])
	if err != nil || string(b) != `{"path":"missing/go.mod","go":null,"toolchain":null,"status":"unparsable","detail":"go.work lists use ./missing, and the commit has no regular file missing/go.mod"}` {
		t.Fatalf("row with detail: %s %v", b, err)
	}
}

// A repo that cannot be read gets a reason, makes the check deviate and does
// not stop the others.
func TestCheckGoKeepsEveryRepoRow(t *testing.T) {
	d, root, repo := moduleRepo(t)
	extraGoRepo(t, root, "empty")
	gone := extraGoRepo(t, root, "gone")
	writeGoMods(t, repo, map[string]string{"go.mod": goMod("go 1.27", "toolchain go1.27.4")})
	commitGoRepo(t, repo, "first")
	goProject(t, d, root, "go1.27.4", "repo", "empty", "gone")
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}

	out := checkGoJSON(t, d, ModuleOptions{ProjectID: "project"})
	want := []string{"empty:no_commit", "gone:repo_unavailable", "repo:go.mod:1.27:go1.27.4:ok"}
	if got := goRows(out); !reflect.DeepEqual(got, want) {
		t.Fatalf("rows %v", got)
	}
	if out.Status != "deviations" || !out.Failed() {
		t.Fatalf("status %s failed %v", out.Status, out.Failed())
	}
}

// Without a target the lines are still shown, and a go.mod with a toolchain
// line has status target_missing.
func TestCheckGoWithoutATarget(t *testing.T) {
	d, root, repo := moduleRepo(t)
	writeGoMods(t, repo, map[string]string{"go.mod": goMod("go 1.27", "toolchain go1.27.4"), "tools/go.mod": goMod("go 1.26.0"), "broken/go.mod": "not a go.mod\n", "go.work": goWork("./tools", "./broken")})
	commitGoRepo(t, repo, "first")
	goProject(t, d, root, "", "repo")

	out := checkGoJSON(t, d, ModuleOptions{ProjectID: "project"})
	want := []string{"repo:broken/go.mod:<null>:<null>:unparsable", "repo:go.mod:1.27:go1.27.4:target_missing", "repo:tools/go.mod:1.26.0:<null>:toolchain_missing"}
	if got := goRows(out); !reflect.DeepEqual(got, want) {
		t.Fatalf("rows %v", got)
	}
	if out.Target != nil || out.Status != "target_missing" || !out.Failed() {
		t.Fatalf("result %+v", out)
	}
	b, err := json.Marshal(out)
	if err != nil || !strings.Contains(string(b), `"target":null,"status":"target_missing"`) {
		t.Fatalf("json %s %v", b, err)
	}
	// A repo with a reason does not change the top status without a target.
	out = checkGoJSON(t, d, ModuleOptions{ProjectID: "project", RepoID: "repo", Commit: "no-such-ref"})
	if got := goRows(out); !reflect.DeepEqual(got, []string{"repo:commit_unknown"}) || out.Status != "target_missing" || !out.Failed() {
		t.Fatalf("unknown commit %v status %s failed %v", got, out.Status, out.Failed())
	}
}

func TestCheckGoRefusesUnknownProjectAndRepo(t *testing.T) {
	d, root, repo := moduleRepo(t)
	writeGoMods(t, repo, map[string]string{"go.mod": goMod("go 1.27", "toolchain go1.27.4")})
	commitGoRepo(t, repo, "first")
	goProject(t, d, root, "go1.27.4", "repo")
	for o, want := range map[ModuleOptions]string{
		{ProjectID: "other"}:                    "other",
		{ProjectID: "project", RepoID: "other"}: "other",
		{}:                                      "--project is required",
		{ProjectID: "project", Commit: "HEAD"}:  "--commit requires --repo",
	} {
		if _, err := CheckGo(d, o); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%+v: %v", o, err)
		}
	}
}

// The go.mod grammar is that of golang.org/x/mod/modfile: unparsable is what
// it rejects, and a go.mod without a module line.
func TestGoModRow(t *testing.T) {
	for _, c := range []struct {
		name, raw, goLine, toolchain, status string
	}{
		{"both", "module m\ngo 1.27\ntoolchain go1.27.4\n", "1.27", "go1.27.4", "ok"},
		{"comments and CRLF", "// header\r\nmodule m // c\r\n\r\ngo 1.26.0 // min\r\ntoolchain go1.27.4//pin\r\n", "1.26.0", "go1.27.4", "ok"},
		{"only go", "module m\ngo 1.21\nrequire (\n\texample.test/toolchain v1.0.0\n\texample.test/go v1.0.0\n)\n", "1.21", "", "toolchain_missing"},
		{"neither", "module m\n", "", "", "toolchain_missing"},
		{"module block", "module (\n\tm\n)\ngo 1.27\ntoolchain go1.26.10\n", "1.27", "go1.26.10", "differs"},
		{"module block without a space", "module(\n\tm\n)\ngo 1.27\ntoolchain go1.27.4\n", "1.27", "go1.27.4", "ok"},
		{"empty", "", "", "", "unparsable"},
		{"no module", "go 1.27\n", "", "", "unparsable"},
		{"module without name", "module\ngo 1.27\ntoolchain go1.27.4\n", "", "", "unparsable"},
		{"two go lines", "module m\ngo 1.27\ngo 1.26\n", "", "", "unparsable"},
		{"go without version", "module m\ngo\n", "", "", "unparsable"},
		{"go with a word", "module m\ngo banana\ntoolchain go1.27.4\n", "", "", "unparsable"},
		{"toolchain with two words", "module m\ntoolchain go1.27.4 go1.27.5\n", "", "", "unparsable"},
		{"unclosed block", "module m\ngo 1.27\ntoolchain go1.27.4\nrequire (\n", "", "", "unparsable"},
		{"unknown directive", "module m\ngo 1.27\ntoolchain go1.27.4\nbanana 1\n", "", "", "unparsable"},
		{"not UTF-8", "module m\ngo 1.27\n\xff\n", "", "", "unparsable"},
	} {
		text := func(s *string) string {
			if s == nil {
				return ""
			}
			return *s
		}
		m := goModRow("go.mod", []byte(c.raw), "go1.27.4")
		if text(m.Go) != c.goLine || text(m.Toolchain) != c.toolchain || m.Status != c.status {
			t.Errorf("%s: %q %q %q", c.name, text(m.Go), text(m.Toolchain), m.Status)
		}
	}
}
