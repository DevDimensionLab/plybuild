package repoestablish

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/gitrepo"
)

// world is a stateful fake of every adapter; the wrapper is a real directory.
type world struct {
	t          *testing.T
	workspace  string
	setup      ProjectSetup
	calls      []string
	resolved   []Resolved
	repos      map[string]gitrepo.Repo
	created    map[string]bool   // by GitHub owner/name
	remotes    map[string]string // by repository directory and remote name
	defined    map[string]bool   // by repository ID
	wrappers   map[string]string // by repository ID
	companions map[string]bool   // planning companions by repository directory
	covering   []string          // planning companions that already plan for the repository
	committed  bool
	planned    bool
	fail       map[string]error
	before     map[string]func()
}

func newWorld(t *testing.T) *world {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	projectRoot := filepath.Join(root, "projects")
	if err := os.Mkdir(projectRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	return &world{t: t, workspace: root, setup: ProjectSetup{Root: projectRoot, GitHubOwner: "Org"},
		repos: map[string]gitrepo.Repo{}, created: map[string]bool{}, remotes: map[string]string{}, defined: map[string]bool{},
		wrappers: map[string]string{}, companions: map[string]bool{}, fail: map[string]error{}, before: map[string]func(){}}
}

func (w *world) request() Request {
	return Request{Workspace: w.workspace, Project: "ply", RepoName: "code-map", Category: "library"}
}

func (w *world) enter(name string) error {
	w.calls = append(w.calls, name)
	if hook := w.before[name]; hook != nil {
		hook()
	}
	return w.fail[name]
}

func (w *world) deps() Dependencies {
	return Dependencies{
		Prepare: func(ctx context.Context, req Request) (ProjectSetup, error) {
			if err := w.enter("prepare"); err != nil {
				return ProjectSetup{}, err
			}
			return w.setup, nil
		},
		Covering: func(ctx context.Context, r Resolved) ([]string, error) {
			return w.covering, w.fail["covering"]
		},
		Check: func(ctx context.Context, r Resolved) error {
			w.resolved = append(w.resolved, r)
			return w.enter("check")
		},
		Observe: func(ctx context.Context, dir string) (gitrepo.Repo, error) {
			if err := w.enter("observe " + dir); err != nil {
				return gitrepo.Repo{}, err
			}
			return w.repos[dir], nil
		},
		Init: func(ctx context.Context, dir, branch string) (bool, error) {
			if err := w.enter("init " + dir + " " + branch); err != nil {
				return false, err
			}
			if w.repos[dir].State == gitrepo.Root {
				return false, nil
			}
			w.repos[dir] = gitrepo.Repo{State: gitrepo.Root, Dir: dir, Toplevel: dir, Branch: branch}
			return true, nil
		},
		Commit: func(ctx context.Context, r Resolved) (bool, error) {
			w.resolved = append(w.resolved, r)
			if err := w.enter("commit " + r.RepoDir); err != nil {
				return false, err
			}
			changed := !w.committed
			w.committed = true
			return changed, nil
		},
		Plan: func(ctx context.Context, r Resolved) (bool, error) {
			w.resolved = append(w.resolved, r)
			if err := w.enter("plan " + r.Wrapper); err != nil {
				return false, err
			}
			changed := !w.planned
			w.planned = true
			return changed, nil
		},
		GitHub: func(ctx context.Context, owner, name string) (string, bool, error) {
			if err := w.enter("github " + owner + "/" + name); err != nil {
				return "", false, err
			}
			changed := !w.created[owner+"/"+name]
			w.created[owner+"/"+name] = true
			return "git@github.com:" + owner + "/" + name + ".git", changed, nil
		},
		Remote: func(ctx context.Context, dir, name, url string) (bool, error) {
			if err := w.enter("remote " + dir + " " + name + " " + url); err != nil {
				return false, err
			}
			changed := w.remotes[dir+" "+name] == ""
			w.remotes[dir+" "+name] = url
			return changed, nil
		},
		Define: func(ctx context.Context, r Resolved) (bool, error) {
			w.resolved = append(w.resolved, r)
			if err := w.enter("define " + r.RepoName); err != nil {
				return false, err
			}
			changed := !w.defined[r.RepoName]
			w.defined[r.RepoName] = true
			return changed, nil
		},
		SetWrapper: func(ctx context.Context, r Resolved) (bool, error) {
			w.resolved = append(w.resolved, r)
			if err := w.enter("metadata " + r.RepoName); err != nil {
				return false, err
			}
			changed := w.wrappers[r.RepoName] == ""
			w.wrappers[r.RepoName] = r.Wrapper
			return changed, nil
		},
		Companion: func(ctx context.Context, r Resolved, repo string) (bool, error) {
			w.resolved = append(w.resolved, r)
			if err := w.enter("companion " + r.RepoDir + " for " + repo); err != nil {
				return false, err
			}
			changed := !w.companions[r.RepoDir]
			w.companions[r.RepoDir] = true
			return changed, nil
		},
	}
}

func allSteps(changed bool) []StepResult {
	steps := []StepResult{}
	for _, step := range []Step{StepWrapper, StepInit, StepCommit, StepGitHub, StepRemote, StepDefine, StepMetadata, StepPlan,
		StepPlanGitHub, StepPlanRemote, StepPlanDefine, StepPlanMetadata, StepPlanCompanion} {
		steps = append(steps, StepResult{step, changed})
	}
	return steps
}

func requireStop(t *testing.T, err error, step Step, kind error) {
	t.Helper()
	var stopped *Error
	if !errors.As(err, &stopped) || stopped.Step != step || !errors.Is(err, kind) {
		t.Fatalf("error %v, want %v at %s", err, kind, step)
	}
}

func requireNoPath(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("%s exists: %v", path, err)
	}
}

func TestRunResolvesOnceAndRunsStepsInOrderWithURLFlow(t *testing.T) {
	w := newWorld(t)
	result, err := Run(context.Background(), w.request(), w.deps())
	if err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(w.setup.Root, "code-map")
	repoDir := filepath.Join(wrapper, "main")
	url := "git@github.com:Org/code-map.git"
	want := Resolved{Workspace: w.workspace, Project: "ply", ProjectRoot: w.setup.Root, RepoName: "code-map", Wrapper: wrapper, RepoDir: repoDir,
		Leaf: "main", Branch: "main", Remote: "origin", GitHubOwner: "Org", Category: "library"}
	if result.Resolved != want || result.SSHURL != url || !reflect.DeepEqual(result.Steps, allSteps(true)) {
		t.Fatalf("result %+v", result)
	}
	// The planning repository is established as a repository of its own in the
	// same wrapper, without category: it is the planning companion.
	planDir, planURL := filepath.Join(wrapper, "code-map-plan"), "git@github.com:Org/code-map-plan.git"
	wantPlan := want
	wantPlan.RepoName, wantPlan.Leaf, wantPlan.RepoDir, wantPlan.Category = "code-map-plan", "code-map-plan", planDir, ""
	if PlanRepo(want) != wantPlan {
		t.Fatalf("planning repository %+v", PlanRepo(want))
	}
	onDev := want
	onDev.Branch = "dev"
	if PlanRepo(onDev) != wantPlan {
		t.Fatalf("planning repository of a repository on dev %+v", PlanRepo(onDev))
	}
	// check, commit, define, metadata and plan get the repository; the plan's define, metadata and companion get the planning
	// repository, and the companion also the repository it plans for.
	if !reflect.DeepEqual(w.resolved, []Resolved{want, want, want, want, want, wantPlan, wantPlan, wantPlan}) {
		t.Fatalf("adapters got %+v", w.resolved)
	}
	wantCalls := []string{"prepare", "check", "observe " + wrapper, "init " + repoDir + " main", "commit " + repoDir, "github Org/code-map",
		"remote " + repoDir + " origin " + url, "define code-map", "metadata code-map", "plan " + wrapper,
		"github Org/code-map-plan", "remote " + planDir + " origin " + planURL, "define code-map-plan", "metadata code-map-plan", "companion " + planDir + " for code-map"}
	if !reflect.DeepEqual(w.calls, wantCalls) {
		t.Fatalf("calls\n%q\nwant\n%q", w.calls, wantCalls)
	}
	if info, err := os.Lstat(wrapper); err != nil || !info.IsDir() {
		t.Fatalf("wrapper %v %v", info, err)
	}
}

func TestRunPrecedenceOverrideConfigConvention(t *testing.T) {
	for name, tc := range map[string]struct {
		overrides Overrides
		setup     ProjectSetup
		want      [4]string // owner, leaf, branch, remote
	}{
		"convention": {Overrides{}, ProjectSetup{GitHubOwner: "Cfg"}, [4]string{"Cfg", "main", "main", "origin"}},
		"config":     {Overrides{}, ProjectSetup{GitHubOwner: "Cfg", Leaf: "trunk", Branch: "dev", Remote: "up"}, [4]string{"Cfg", "trunk", "dev", "up"}},
		"override": {Overrides{GitHubOwner: "Flag", Leaf: "l", Branch: "b", Remote: "r"}, ProjectSetup{GitHubOwner: "Cfg", Leaf: "trunk", Branch: "dev", Remote: "up"},
			[4]string{"Flag", "l", "b", "r"}},
		"owner override only": {Overrides{GitHubOwner: "Flag"}, ProjectSetup{}, [4]string{"Flag", "main", "main", "origin"}},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			tc.setup.Root = w.setup.Root
			w.setup = tc.setup
			req := w.request()
			req.Overrides = tc.overrides
			result, err := Run(context.Background(), req, w.deps())
			r := result.Resolved
			if err != nil || [4]string{r.GitHubOwner, r.Leaf, r.Branch, r.Remote} != tc.want || r.RepoDir != filepath.Join(r.Wrapper, tc.want[1]) {
				t.Fatalf("resolved %+v, error %v", r, err)
			}
			if req.Overrides != tc.overrides {
				t.Fatalf("request changed: %+v", req)
			}
		})
	}
	w := newWorld(t)
	w.setup.GitHubOwner = ""
	result, err := Run(context.Background(), w.request(), w.deps())
	requireStop(t, err, StepPrepare, ErrInvalid)
	if !reflect.DeepEqual(w.calls, []string{"prepare"}) || result.Steps != nil || result.Resolved != (Resolved{}) {
		t.Fatalf("calls %q, result %+v", w.calls, result)
	}
	requireNoPath(t, filepath.Join(w.setup.Root, "code-map"))
	// The error names the defaults file of the Project root and says what it lacks.
	defaults := filepath.Join(w.setup.Root, DefaultsFile)
	if !strings.Contains(err.Error(), defaults+" does not exist") || !strings.Contains(err.Error(), "--github-owner") {
		t.Fatalf("missing defaults file: %v", err)
	}
	if err := os.WriteFile(defaults, []byte(`{"format_version": 1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = Run(context.Background(), w.request(), w.deps())
	if requireStop(t, err, StepPrepare, ErrInvalid); !strings.Contains(err.Error(), defaults+" has no github_owner") {
		t.Fatalf("defaults file without owner: %v", err)
	}
}

func TestRunRejectsStaticRequestWithoutPrepare(t *testing.T) {
	w := newWorld(t)
	for name, edit := range map[string]func(*Request){
		"empty project":      func(r *Request) { r.Project = "" },
		"relative workspace": func(r *Request) { r.Workspace = "ws" },
		"unclean workspace":  func(r *Request) { r.Workspace += "/." },
		"empty repo":         func(r *Request) { r.RepoName = "" },
		"dot dot":            func(r *Request) { r.RepoName = ".." },
		"dot":                func(r *Request) { r.RepoName = "." },
		"separator":          func(r *Request) { r.RepoName = "a/b" },
		"absolute":           func(r *Request) { r.RepoName = "/abs" },
		"no category":        func(r *Request) { r.Category = "" },
		"unknown category":   func(r *Request) { r.Category = "analysis" },
	} {
		req := w.request()
		edit(&req)
		_, err := Run(context.Background(), req, w.deps())
		if requireStop(t, err, StepPrepare, ErrInvalid); len(w.calls) != 0 {
			t.Fatalf("%s: calls %q", name, w.calls)
		}
		if strings.Contains(name, "category") && !strings.Contains(err.Error(), "--category") || name == "unknown category" && !strings.Contains(err.Error(), `"analysis" is not one of ui, service, batch, library, contract, cli, infra, docs, other`) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	for name, overrides := range map[string]Overrides{
		"leaf dot dot": {Leaf: ".."}, "leaf separator": {Leaf: "a/b"}, "branch dash": {Branch: "-x"}, "remote dash": {Remote: "-x"},
	} {
		req := w.request()
		req.Overrides = overrides
		w.calls = nil
		_, err := Run(context.Background(), req, w.deps())
		if requireStop(t, err, StepPrepare, ErrInvalid); !reflect.DeepEqual(w.calls, []string{"prepare"}) {
			t.Fatalf("%s: calls %q", name, w.calls)
		}
	}
	requireNoPath(t, filepath.Join(w.setup.Root, "code-map"))
}

// A repository that a planning companion already plans for gets no planning
// repository of its own: the planning steps are left out and the result names
// the companion. Its own planning repository is no such companion, so a rerun
// goes through its steps as before.
func TestRunLeavesOutThePlanningRepositoryWhenACompanionPlansForTheRepository(t *testing.T) {
	w := newWorld(t)
	w.covering = []string{"/plans/all", "/plans/code"}
	result, err := Run(context.Background(), w.request(), w.deps())
	if err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(w.setup.Root, "code-map")
	repoDir := filepath.Join(wrapper, "main")
	if result.Resolved.PlannedBy != "/plans/all, /plans/code" || !reflect.DeepEqual(result.Steps, allSteps(true)[:7]) {
		t.Fatalf("result %+v", result)
	}
	wantCalls := []string{"prepare", "check", "observe " + wrapper, "init " + repoDir + " main", "commit " + repoDir, "github Org/code-map",
		"remote " + repoDir + " origin git@github.com:Org/code-map.git", "define code-map", "metadata code-map"}
	if !reflect.DeepEqual(w.calls, wantCalls) {
		t.Fatalf("calls\n%q\nwant\n%q", w.calls, wantCalls)
	}
	// The check sees that the repository is planned for, so it does not ask for a planning template.
	if w.resolved[0].PlannedBy != "/plans/all, /plans/code" {
		t.Fatalf("check got %+v", w.resolved[0])
	}
	requireNoPath(t, filepath.Join(wrapper, "code-map-plan"))

	own := newWorld(t)
	own.covering = []string{"/plans/all", filepath.Join(own.setup.Root, "code-map", "code-map-plan")}
	result, err = Run(context.Background(), own.request(), own.deps())
	if err != nil || result.Resolved.PlannedBy != "" || !reflect.DeepEqual(result.Steps, allSteps(true)) {
		t.Fatalf("with its own planning repository registered: %+v, error %v", result, err)
	}

	failing := newWorld(t)
	failing.fail["covering"] = errors.New("unreadable definitions")
	result, err = Run(context.Background(), failing.request(), failing.deps())
	if requireStop(t, err, StepCheck, ErrInvalid); !reflect.DeepEqual(failing.calls, []string{"prepare"}) || result.Steps != nil {
		t.Fatalf("calls %q, result %+v", failing.calls, result)
	}
}

func TestRunFullRerunIsUnchangedToTheEnd(t *testing.T) {
	w := newWorld(t)
	if _, err := Run(context.Background(), w.request(), w.deps()); err != nil {
		t.Fatal(err)
	}
	w.calls = nil
	result, err := Run(context.Background(), w.request(), w.deps())
	if err != nil || !reflect.DeepEqual(result.Steps, allSteps(false)) {
		t.Fatalf("rerun %+v, error %v", result, err)
	}
	// The wrapper now exists, so nesting is observed at the repository directory.
	if w.calls[2] != "observe "+result.Resolved.RepoDir || w.calls[len(w.calls)-1] != "companion "+PlanRepo(result.Resolved).RepoDir+" for code-map" {
		t.Fatalf("calls %q", w.calls)
	}
}

func TestRunWithMissingDependencyMakesNoCallsAndNoDirectory(t *testing.T) {
	for _, field := range []string{"Prepare", "Covering", "Check", "Observe", "Init", "GitHub", "Remote", "Define", "SetWrapper", "Companion"} {
		w := newWorld(t)
		d := w.deps()
		reflect.ValueOf(&d).Elem().FieldByName(field).Set(reflect.Zero(reflect.ValueOf(d).FieldByName(field).Type()))
		_, err := Run(context.Background(), w.request(), d)
		if requireStop(t, err, StepPrepare, ErrInvalid); len(w.calls) != 0 {
			t.Fatalf("%s: calls %q", field, w.calls)
		}
		requireNoPath(t, filepath.Join(w.setup.Root, "code-map"))
	}
	w := newWorld(t)
	var noContext context.Context
	if _, err := Run(noContext, w.request(), w.deps()); !errors.Is(err, ErrInvalid) || len(w.calls) != 0 {
		t.Fatalf("nil context: %v, calls %q", err, w.calls)
	}
}

func TestRunPrecheckStopsWithoutEffect(t *testing.T) {
	for name, tc := range map[string]struct {
		arrange func(*world)
		step    Step
		kind    error
	}{
		"symlink wrapper": {func(w *world) {
			if err := os.Symlink(w.workspace, filepath.Join(w.setup.Root, "code-map")); err != nil {
				w.t.Fatal(err)
			}
		}, StepCheck, ErrConflict},
		"file wrapper": {func(w *world) {
			if err := os.WriteFile(filepath.Join(w.setup.Root, "code-map"), nil, 0o644); err != nil {
				w.t.Fatal(err)
			}
		}, StepCheck, ErrConflict},
		"missing project root": {func(w *world) { w.setup.Root = filepath.Join(w.workspace, "gone") }, StepCheck, ErrInvalid},
		"project root symlink": {func(w *world) {
			link := filepath.Join(w.workspace, "alias")
			if err := os.Symlink(w.setup.Root, link); err != nil {
				w.t.Fatal(err)
			}
			w.setup.Root = link
		}, StepCheck, ErrInvalid},
		"wrapper outside workspace": {func(w *world) { w.setup.Root = filepath.Dir(w.workspace) }, StepPrepare, ErrInvalid},
		"relative project root":     {func(w *world) { w.setup.Root = "projects" }, StepPrepare, ErrInvalid},
		"nested wrapper": {func(w *world) {
			w.repos[filepath.Join(w.setup.Root, "code-map")] = gitrepo.Repo{State: gitrepo.Nested}
		}, StepCheck, ErrConflict},
		"nested repository": {func(w *world) {
			wrapper := filepath.Join(w.setup.Root, "code-map")
			if err := os.Mkdir(wrapper, 0o755); err != nil {
				w.t.Fatal(err)
			}
			w.repos[filepath.Join(wrapper, "main")] = gitrepo.Repo{State: gitrepo.Nested}
		}, StepCheck, ErrConflict},
		"repository on other branch": {func(w *world) {
			wrapper := filepath.Join(w.setup.Root, "code-map")
			if err := os.Mkdir(wrapper, 0o755); err != nil {
				w.t.Fatal(err)
			}
			w.repos[filepath.Join(wrapper, "main")] = gitrepo.Repo{State: gitrepo.Root, Branch: "dev"}
		}, StepCheck, ErrConflict},
		"check conflict":     {func(w *world) { w.fail["check"] = fmt.Errorf("%w: metadata differs", ErrConflict) }, StepCheck, ErrConflict},
		"check unclassified": {func(w *world) { w.fail["check"] = errors.New("boom") }, StepCheck, ErrInvalid},
		"check unknown":      {func(w *world) { w.fail["check"] = fmt.Errorf("%w: probe", ErrUnknown) }, StepCheck, ErrInvalid},
		"prepare conflict":   {func(w *world) { w.fail["prepare"] = fmt.Errorf("%w: x", ErrConflict) }, StepPrepare, ErrConflict},
		"prepare other":      {func(w *world) { w.fail["prepare"] = errors.New("boom") }, StepPrepare, ErrInvalid},
		"observe failure": {func(w *world) {
			w.fail["observe "+filepath.Join(w.setup.Root, "code-map")] = fmt.Errorf("%w: git", ErrUnknown)
		}, StepCheck, ErrInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			tc.arrange(w)
			result, err := Run(context.Background(), w.request(), w.deps())
			requireStop(t, err, tc.step, tc.kind)
			if errors.Is(err, ErrUnknown) || result.Steps != nil {
				t.Fatalf("error %v, steps %+v", err, result.Steps)
			}
			for _, call := range w.calls {
				if call != "prepare" && call != "check" && !strings.HasPrefix(call, "observe ") {
					t.Fatalf("effect call %q", call)
				}
			}
		})
	}
}

func TestRunStopsAtEachEffectStepWithConfirmedStepsOnly(t *testing.T) {
	names := []string{"init", "commit", "github", "remote", "define", "metadata", "plan", "plan-github", "plan-remote", "plan-define", "plan-metadata", "plan-companion"}
	for index, name := range names {
		for _, kind := range []error{ErrConflict, ErrInvalid, ErrUnknown} {
			t.Run(fmt.Sprintf("%s %v", name, kind), func(t *testing.T) {
				w := newWorld(t)
				d := failAt(w.deps(), name, fmt.Errorf("%w: injected", kind))
				result, err := Run(context.Background(), w.request(), d)
				step := allSteps(true)[index+1].Step
				requireStop(t, err, step, kind)
				if want := allSteps(true)[:index+1]; !reflect.DeepEqual(result.Steps, want) {
					t.Fatalf("steps %+v, want %+v", result.Steps, want)
				}
				if (result.SSHURL != "") != (index > 2) {
					t.Fatalf("SSH URL %q at %s", result.SSHURL, name)
				}
			})
		}
	}
	t.Run("unclassified effect error is unknown", func(t *testing.T) {
		w := newWorld(t)
		d := failAt(w.deps(), "define", context.Canceled)
		_, err := Run(context.Background(), w.request(), d)
		requireStop(t, err, StepDefine, ErrUnknown)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cause lost: %v", err)
		}
	})
	t.Run("unknown in first effect step leaves no steps", func(t *testing.T) {
		w := newWorld(t)
		w.before["check"] = func() {
			if err := os.Chmod(w.setup.Root, 0o555); err != nil {
				t.Fatal(err)
			}
		}
		t.Cleanup(func() { _ = os.Chmod(w.setup.Root, 0o755) })
		result, err := Run(context.Background(), w.request(), w.deps())
		requireStop(t, err, StepWrapper, ErrUnknown)
		if len(result.Steps) != 0 || result.Resolved.Wrapper == "" {
			t.Fatalf("result %+v", result)
		}
	})
}

// failAt makes the effect function of one step fail after nothing. A plan-
// step fails only for the planning repository, and its repository step only
// for the repository.
func failAt(d Dependencies, name string, err error) Dependencies {
	plan := strings.HasPrefix(name, "plan-")
	hit := func(repo string) bool { return strings.HasSuffix(repo, "-plan") == plan }
	github, remote, define, metadata := d.GitHub, d.Remote, d.Define, d.SetWrapper
	switch strings.TrimPrefix(name, "plan-") {
	case "init":
		d.Init = func(context.Context, string, string) (bool, error) { return false, err }
	case "commit":
		d.Commit = func(context.Context, Resolved) (bool, error) { return false, err }
	case "plan":
		d.Plan = func(context.Context, Resolved) (bool, error) { return false, err }
	case "github":
		d.GitHub = func(ctx context.Context, owner, repo string) (string, bool, error) {
			if hit(repo) {
				return "", false, err
			}
			return github(ctx, owner, repo)
		}
	case "remote":
		d.Remote = func(ctx context.Context, dir, remoteName, url string) (bool, error) {
			if hit(dir) {
				return false, err
			}
			return remote(ctx, dir, remoteName, url)
		}
	case "define":
		d.Define = func(ctx context.Context, r Resolved) (bool, error) {
			if hit(r.RepoName) {
				return false, err
			}
			return define(ctx, r)
		}
	case "companion":
		d.Companion = func(context.Context, Resolved, string) (bool, error) { return false, err }
	case "metadata":
		d.SetWrapper = func(ctx context.Context, r Resolved) (bool, error) {
			if hit(r.RepoName) {
				return false, err
			}
			return metadata(ctx, r)
		}
	}
	return d
}

func TestRunRerunAfterEachBoundaryResumes(t *testing.T) {
	names := []string{"wrapper", "init", "commit", "github", "remote", "define", "metadata", "plan", "plan-github", "plan-remote", "plan-define", "plan-metadata", "plan-companion"}
	for k := 1; k <= len(names); k++ {
		t.Run(names[k-1], func(t *testing.T) {
			w := newWorld(t)
			d := w.deps()
			if k < len(names) {
				d = failAt(d, names[k], fmt.Errorf("%w: stop after %d", ErrConflict, k))
			}
			if _, err := Run(context.Background(), w.request(), d); k < len(names) && err == nil {
				t.Fatal("first run did not stop")
			}
			result, err := Run(context.Background(), w.request(), w.deps())
			if err != nil {
				t.Fatal(err)
			}
			want := allSteps(false)
			for i := k; i < len(want); i++ {
				want[i].Changed = true
			}
			if !reflect.DeepEqual(result.Steps, want) {
				t.Fatalf("steps %+v, want %+v", result.Steps, want)
			}
		})
	}
}

func TestRunCancellationStopsBeforeTheNextStep(t *testing.T) {
	for _, tc := range []struct {
		cancelIn string
		next     Step
		last     string
	}{
		{"", StepPrepare, ""},
		{"prepare", StepCheck, "prepare"},
		{"init", StepCommit, "init"},
		{"define", StepMetadata, "define"},
	} {
		t.Run(string(tc.next), func(t *testing.T) {
			w := newWorld(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancelIn == "" {
				cancel()
			}
			switch tc.cancelIn {
			case "prepare":
				w.before[tc.cancelIn] = cancel
			case "define":
				w.before["define code-map"] = cancel
			case "init":
				w.before["init "+filepath.Join(w.setup.Root, "code-map", "main")+" main"] = cancel
			}
			result, err := Run(ctx, w.request(), w.deps())
			requireStop(t, err, tc.next, context.Canceled)
			if errors.Is(err, ErrUnknown) || errors.Is(err, ErrInvalid) || errors.Is(err, ErrConflict) {
				t.Fatalf("cancellation classified as sentinel: %v", err)
			}
			last := ""
			if len(w.calls) > 0 {
				last = strings.Fields(w.calls[len(w.calls)-1])[0]
			}
			if last != tc.last {
				t.Fatalf("calls %q", w.calls)
			}
			if tc.next == StepCommit && !reflect.DeepEqual(result.Steps, allSteps(true)[:2]) {
				t.Fatalf("steps %+v", result.Steps)
			}
		})
	}
}

func TestRunWrapperMkdir(t *testing.T) {
	t.Run("existing directory is unchanged", func(t *testing.T) {
		w := newWorld(t)
		if err := os.Mkdir(filepath.Join(w.setup.Root, "code-map"), 0o755); err != nil {
			t.Fatal(err)
		}
		result, err := Run(context.Background(), w.request(), w.deps())
		if err != nil || result.Steps[0] != (StepResult{StepWrapper, false}) || !result.Steps[1].Changed {
			t.Fatalf("steps %+v, error %v", result.Steps, err)
		}
	})
	t.Run("symlink swapped in after precheck is a conflict", func(t *testing.T) {
		w := newWorld(t)
		wrapper := filepath.Join(w.setup.Root, "code-map")
		target := filepath.Join(w.workspace, "elsewhere")
		w.before["observe "+wrapper] = func() {
			if err := os.Mkdir(target, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, wrapper); err != nil {
				t.Fatal(err)
			}
		}
		result, err := Run(context.Background(), w.request(), w.deps())
		requireStop(t, err, StepWrapper, ErrConflict)
		if len(result.Steps) != 0 {
			t.Fatalf("steps %+v", result.Steps)
		}
	})
	t.Run("project root swapped after precheck is unknown", func(t *testing.T) {
		w := newWorld(t)
		root := w.setup.Root
		moved := filepath.Join(w.workspace, "moved")
		other := filepath.Join(w.workspace, "other")
		w.before["observe "+filepath.Join(root, "code-map")] = func() {
			if err := os.Rename(root, moved); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(other, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(other, root); err != nil {
				t.Fatal(err)
			}
		}
		result, err := Run(context.Background(), w.request(), w.deps())
		requireStop(t, err, StepWrapper, ErrUnknown)
		if len(result.Steps) != 0 {
			t.Fatalf("steps %+v", result.Steps)
		}
		if _, err := os.Lstat(filepath.Join(other, "code-map")); err != nil {
			t.Fatalf("mkdir went elsewhere as staged: %v", err)
		}
	})
}
