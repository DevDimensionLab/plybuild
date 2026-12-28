package delivery

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func checkFixture(t *testing.T) *fixture {
	t.Helper()
	return newFixtureWith(t, true, func(f *fixture) {
		f.check = []string{"sh", "-c", `echo "$PWD $PLY_DELIVERY_COMMIT $(git rev-parse main)" >> ` + f.state + `/checks; echo checking; test ! -f red.txt && test ! -f ` + f.state + `/check-fails`}
	})
}

func minuteClock() func() time.Time {
	at := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	return func() time.Time {
		at = at.Add(time.Minute)
		return at
	}
}

func (f *fixture) checkRuns(t *testing.T) []CheckRun {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(f.dir, "checks", "*.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	runs := []CheckRun{}
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.Lines(string(data)) {
			var run CheckRun
			if err := json.Unmarshal([]byte(line), &run); err != nil {
				t.Fatalf("%s: %q: %v", file, line, err)
			}
			runs = append(runs, run)
		}
	}
	return runs
}

func (f *fixture) requireCheckRun(t *testing.T, result, base, candidate string) CheckRun {
	t.Helper()
	runs := f.checkRuns(t)
	if len(runs) == 0 {
		t.Fatal("no check run is logged")
	}
	run := runs[len(runs)-1]
	if run.RepoID != "repo" || run.EpicID != "epic" || run.Result != result || run.BaseOID != base || run.CandidateOID != candidate {
		t.Fatalf("check run %+v, want %s of %s on %s", run, result, candidate, base)
	}
	return run
}

func TestAcceptRunsTheCheckInTheEpicWorktreeBeforeItIntegrates(t *testing.T) {
	t.Parallel()
	f := checkFixture(t)
	f.now = minuteClock()
	rec, err := f.accept(t, "hiq_1")
	if err != nil {
		t.Fatal(err)
	}
	if want := f.epic + " " + f.head + " " + f.base; f.read(t, "checks") != want {
		t.Fatalf("check ran as %q, want %q", f.read(t, "checks"), want)
	}
	if rec.Status != StatusInstalled || rec.ApprovedOID != f.head || rec.CheckedOID != f.head {
		t.Fatalf("record %+v", rec)
	}
	run := f.requireCheckRun(t, CheckGreen, f.base, f.head)
	if run.QueuedAt == "" || !(run.QueuedAt < run.StartedAt && run.StartedAt < run.EndedAt) || filepath.Base(filepath.Dir(f.logFile(t))) != "checks" || filepath.Base(f.logFile(t)) != run.EndedAt[:10]+".jsonl" {
		t.Fatalf("check run %+v in %s", run, f.logFile(t))
	}
	if exists(filepath.Join(f.dir, "checks", "epic.repo.log")) {
		t.Fatal("the output of a green check was kept")
	}
}

func (f *fixture) logFile(t *testing.T) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(f.dir, "checks", "*.jsonl"))
	if err != nil || len(files) != 1 {
		t.Fatalf("check logs %v, %v", files, err)
	}
	return files[0]
}

func TestAcceptStopsOnARedCheckWithMainUntouched(t *testing.T) {
	t.Parallel()
	f := checkFixture(t)
	write(t, filepath.Join(f.state, "check-fails"), "")
	_, err := f.accept(t, "hiq_1")
	requireClass(t, err, ClassCheckFailed)
	f.requireUnchanged(t, f.base)
	if run(t, f.epic, "rev-parse", "HEAD") != f.head || f.integrations != 0 || f.read(t, "installs") != "" {
		t.Fatal("a red check moved the Epic, integrated or installed")
	}
	output := filepath.Join(f.dir, "checks", "epic.repo.log")
	if data, _ := os.ReadFile(output); string(data) != "checking\n" || !strings.Contains(err.Error(), output) {
		t.Fatalf("output %q, error %q should name %s", data, err, output)
	}
	f.requireCheckRun(t, CheckRed, f.base, f.head)
}

func TestAcceptIsRedWhenAGreenCheckChangedTheEpicWorktree(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ check, says string }{
		"a tracked file is regenerated": {"echo regenerated > shared.txt", "shared.txt"},
		"a file Git sees is left":       {"echo left > left.txt", "left.txt"},
		"a commit is added":             {"git commit -q --allow-empty -m added-by-the-check", "added-by-the-check"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureWith(t, true, func(f *fixture) { f.check = []string{"sh", "-c", tc.check} })
			_, err := f.accept(t, "hiq_1")
			requireClass(t, err, ClassCheckFailed)
			if !strings.Contains(err.Error(), tc.says) || !strings.Contains(err.Error(), filepath.Join(f.dir, "checks", "epic.repo.log")) {
				t.Fatalf("error %q should name %s and the output", err, tc.says)
			}
			f.requireUnchanged(t, f.base)
			if f.integrations != 0 || f.read(t, "installs") != "" {
				t.Fatal("a commit that was not what the check ran on was integrated or installed")
			}
			if logged := f.requireCheckRun(t, CheckRed, f.base, f.head); logged.MainResult != nil {
				t.Fatalf("check run %+v, want no check of the target", logged)
			}
		})
	}
}

func TestAcceptStopsACheckThatRunsPastItsTimeout(t *testing.T) {
	t.Parallel()
	expired := make(chan time.Time)
	close(expired)
	f := newFixtureWith(t, true, func(f *fixture) {
		f.check, f.checkTimeout = []string{"sh", "-c", "sleep 600"}, "20m"
	})
	limits := []time.Duration{}
	f.after = func(d time.Duration) <-chan time.Time {
		limits = append(limits, d)
		if len(limits) == 1 {
			return expired
		}
		return make(chan time.Time)
	}
	_, err := f.accept(t, "")
	requireClass(t, err, ClassCheckTimeout)
	f.requireUnchanged(t, f.base)
	if limits[0] != 20*time.Minute || !strings.Contains(err.Error(), filepath.Join(f.dir, "checks", "epic.repo.log")) {
		t.Fatalf("timeouts %v, error %q", limits, err)
	}
	f.requireCheckRun(t, CheckTimeout, f.base, f.head)
}

func TestAcceptWithoutACheckLogsThatNoneRan(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	if _, err := f.accept(t, ""); err != nil {
		t.Fatal(err)
	}
	f.requireCheckRun(t, CheckNone, f.base, f.head)
}

func TestRecipeCheckIsAnArgvListWithAnOptionalTimeout(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		recipe  string
		check   []string
		timeout time.Duration
		refused bool
	}{
		"check alone":             {recipe: `"check":["make","check"]`, check: []string{"make", "check"}},
		"check with timeout":      {recipe: `"check":["make","check"],"check_timeout":"20m"`, check: []string{"make", "check"}, timeout: 20 * time.Minute},
		"timeout without check":   {recipe: `"check_timeout":"20m"`, refused: true},
		"empty argument":          {recipe: `"check":["make",""]`, refused: true},
		"timeout not a duration":  {recipe: `"check":["make"],"check_timeout":"soon"`, refused: true},
		"timeout below a second":  {recipe: `"check":["make"],"check_timeout":"10ms"`, refused: true},
		"check as a shell string": {recipe: `"check":"make check"`, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			write(t, filepath.Join(dir, RecipeFile), `{"kind":"`+RecipeKind+`",`+tc.recipe+`}`)
			r, err := readRecipe(dir)
			if tc.refused {
				requireClass(t, err, ClassRecipe)
				return
			}
			if err != nil || strings.Join(r.Check, " ") != strings.Join(tc.check, " ") || r.checkTimeout() != tc.timeout {
				t.Fatalf("recipe %+v, %v", r, err)
			}
		})
	}
}
