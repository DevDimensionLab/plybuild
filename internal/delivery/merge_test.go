package delivery

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func (f *fixture) moveMain(t *testing.T, name, text string) string {
	t.Helper()
	oid := commitFile(t, f.repo, name, text)
	run(t, f.repo, "push", f.remote, "main")
	return oid
}

func (f *fixture) requireMerge(t *testing.T, merge, epic, main string) {
	t.Helper()
	if got := run(t, f.repo, "rev-list", "--parents", "-n", "1", merge); got != merge+" "+epic+" "+main {
		t.Fatalf("merge %q, want %s with parents %s and %s", got, merge, epic, main)
	}
}

func TestAcceptMergesAMovedTargetIntoTheEpicAndChecksTheMerge(t *testing.T) {
	t.Parallel()
	f := checkFixture(t)
	main := f.moveMain(t, "other.txt", "other\n")
	rec, err := f.accept(t, "hiq_1")
	if err != nil {
		t.Fatal(err)
	}
	merged := run(t, f.epic, "rev-parse", "HEAD")
	f.requireMerge(t, merged, f.head, main)
	if rec.ApprovedOID != f.head || rec.CheckedOID != merged || rec.Status != StatusInstalled {
		t.Fatalf("record %+v, want approved %s and checked %s", rec, f.head, merged)
	}
	if want := f.epic + " " + merged + " " + main; f.read(t, "checks") != want {
		t.Fatalf("check ran as %q, want once as %q", f.read(t, "checks"), want)
	}
	if run(t, f.repo, "rev-parse", "main^") != main || run(t, f.repo, "rev-parse", "main^{tree}") != run(t, f.repo, "rev-parse", merged+"^{tree}") || run(t, f.remote, "rev-parse", "main") != rec.IntegratedOID {
		t.Fatal("the merge was not squashed onto the moved target and pushed")
	}
	if len(f.journals) != 1 || f.journals[0] != main+" "+rec.IntegratedOID {
		t.Fatalf("journals %v", f.journals)
	}
	f.requireCheckRun(t, CheckGreen, main, merged)
}

func TestAcceptStopsOnAConflictWithTheMovedTargetAndChangesNothing(t *testing.T) {
	t.Parallel()
	f := checkFixture(t)
	f.head = commitFile(t, f.epic, "shared.txt", "the Epic's line\n")
	main := f.moveMain(t, "shared.txt", "main's line\n")
	_, err := f.accept(t, "hiq_1")
	requireClass(t, err, ClassConflict)
	if run(t, f.epic, "rev-parse", "HEAD") != f.head || run(t, f.epic, "status", "--porcelain") != "" || run(t, f.repo, "rev-parse", "main") != main || run(t, f.remote, "rev-parse", "main") != main {
		t.Fatal("a conflict changed the Epic or the target")
	}
	if _, err := Load(f.dir, "epic.repo"); err == nil || f.read(t, "checks") != "" || f.integrations != 0 {
		t.Fatal("a conflict was checked, integrated or recorded")
	}
	f.requireCheckRun(t, CheckConflict, main, f.head)
}

func TestAcceptOnTheSameCardAfterARedCheckKeepsTheMergeAndMergesANewerTarget(t *testing.T) {
	t.Parallel()
	f := checkFixture(t)
	main := f.moveMain(t, "other.txt", "other\n")
	fails := filepath.Join(f.state, "check-fails")
	write(t, fails, "")
	_, err := f.accept(t, "hiq_1")
	requireClass(t, err, ClassCheckFailed)
	merged := run(t, f.epic, "rev-parse", "HEAD")
	f.requireMerge(t, merged, f.head, main)
	if run(t, f.repo, "rev-parse", "main") != main || run(t, f.remote, "rev-parse", "main") != main {
		t.Fatal("a red check moved the target")
	}
	if err := os.Remove(fails); err != nil {
		t.Fatal(err)
	}
	later := f.moveMain(t, "later.txt", "later\n")
	rec, err := f.accept(t, "hiq_1")
	if err != nil {
		t.Fatal(err)
	}
	f.requireMerge(t, rec.CheckedOID, merged, later)
	if rec.ApprovedOID != f.head || run(t, f.repo, "rev-parse", "main^") != later {
		t.Fatalf("record %+v, want approved %s on %s", rec, f.head, later)
	}
}

func TestAcceptOnTheSameCardAfterARedCheckWithoutANewerTarget(t *testing.T) {
	t.Parallel()
	f := checkFixture(t)
	f.moveMain(t, "other.txt", "other\n")
	fails := filepath.Join(f.state, "check-fails")
	write(t, fails, "")
	_, err := f.accept(t, "hiq_1")
	requireClass(t, err, ClassCheckFailed)
	merged := run(t, f.epic, "rev-parse", "HEAD")
	if err := os.Remove(fails); err != nil {
		t.Fatal(err)
	}
	rec, err := f.accept(t, "hiq_1")
	if err != nil || rec.ApprovedOID != f.head || rec.CheckedOID != merged {
		t.Fatalf("record %+v, %v; want approved %s and checked %s", rec, err, f.head, merged)
	}
}

func TestAcceptRefusesTheCardWhenTheEpicHasMoreThanCleanMergesOfTheTarget(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(t *testing.T, f *fixture){
		"a commit on top of the merge": func(t *testing.T, f *fixture) {
			commitFile(t, f.epic, "fix.txt", "fix\n")
		},
		"a merge with a change of its own": func(t *testing.T, f *fixture) {
			run(t, f.epic, "reset", "--hard", f.head)
			run(t, f.epic, "merge", "--no-ff", "--no-commit", "main")
			write(t, filepath.Join(f.epic, "extra.txt"), "added in the merge\n")
			run(t, f.epic, "add", "extra.txt")
			run(t, f.epic, "commit", "-m", "merge main with an extra file")
		},
		"a merge of another branch": func(t *testing.T, f *fixture) {
			run(t, f.epic, "reset", "--hard", f.head)
			run(t, f.repo, "branch", "side", f.base)
			side := run(t, f.repo, "commit-tree", f.base+"^{tree}", "-p", f.base, "-m", "side")
			run(t, f.epic, "merge", "--no-ff", "-m", "merge side", side)
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := checkFixture(t)
			main := f.moveMain(t, "other.txt", "other\n")
			fails := filepath.Join(f.state, "check-fails")
			write(t, fails, "")
			_, err := f.accept(t, "hiq_1")
			requireClass(t, err, ClassCheckFailed)
			if err := os.Remove(fails); err != nil {
				t.Fatal(err)
			}
			change(t, f)
			_, err = f.accept(t, "hiq_1")
			requireClass(t, err, string(workspace.ErrorApprovalChangeMismatch))
			if run(t, f.repo, "rev-parse", "main") != main || f.integrations != 0 {
				t.Fatal("a refused card moved the target")
			}
		})
	}
}

func TestAcceptRunsTheCheckOnTheTargetAloneWhenTheCandidateIsRed(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		mainFails  bool
		mainResult string
		says       string
	}{
		"the target alone is green": {false, CheckGreen, "is green"},
		"the target alone is red":   {true, CheckRed, "is red too"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := checkFixture(t)
			f.head = commitFile(t, f.epic, "red.txt", "makes the check red in the Epic\n")
			if tc.mainFails {
				write(t, filepath.Join(f.state, "check-fails"), "")
			}
			_, err := f.accept(t, "hiq_1")
			requireClass(t, err, ClassCheckFailed)
			ran := strings.Split(f.read(t, "checks"), "\n")
			if len(ran) != 2 || ran[0] != f.epic+" "+f.head+" "+f.base || !strings.HasSuffix(ran[1], " "+f.base+" "+f.base) {
				t.Fatalf("checks ran as %q, want the Epic and then the target alone", ran)
			}
			if dir := strings.Fields(ran[1])[0]; dir == f.repo || dir == f.epic || exists(dir) {
				t.Fatalf("the target's check ran in %s, want a temporary worktree that is gone", dir)
			}
			if worktrees := strings.Count(run(t, f.repo, "worktree", "list", "--porcelain"), "worktree "); worktrees != 2 {
				t.Fatalf("%d worktrees are registered, want the repository and the Epic", worktrees)
			}
			if !strings.Contains(err.Error(), tc.says) || !strings.Contains(err.Error(), filepath.Join(f.dir, "checks", "epic.repo.log")) {
				t.Fatalf("error %q should say that the target %s", err, tc.says)
			}
			mainOutput := filepath.Join(f.dir, "checks", "epic.repo.main.log")
			if tc.mainFails != exists(mainOutput) || tc.mainFails != strings.Contains(err.Error(), mainOutput) {
				t.Fatalf("output of the target's check exists %v, error %q", exists(mainOutput), err)
			}
			logged := f.requireCheckRun(t, CheckRed, f.base, f.head)
			if logged.MainResult == nil || *logged.MainResult != tc.mainResult {
				t.Fatalf("check run %+v, want main_result %s", logged, tc.mainResult)
			}
			f.requireUnchanged(t, f.base)
		})
	}
}

func TestAcceptCallsTheTargetRedWhenItsGreenCheckChangedItsWorktree(t *testing.T) {
	t.Parallel()
	f := newFixtureWith(t, true, func(f *fixture) {
		f.check = []string{"sh", "-c", "if test -f red.txt; then exit 1; fi; echo regenerated > shared.txt"}
	})
	f.head = commitFile(t, f.epic, "red.txt", "makes the check red in the Epic\n")
	_, err := f.accept(t, "hiq_1")
	requireClass(t, err, ClassCheckFailed)
	if !strings.Contains(err.Error(), "shared.txt") || strings.Contains(err.Error(), "is green") {
		t.Fatalf("error %q should say that the target's check changed shared.txt", err)
	}
	if logged := f.requireCheckRun(t, CheckRed, f.base, f.head); logged.MainResult == nil || *logged.MainResult != CheckRed {
		t.Fatalf("check run %+v, want main_result red", logged)
	}
	if run(t, f.repo, "status", "--porcelain") != "" || strings.Count(run(t, f.repo, "worktree", "list", "--porcelain"), "worktree ") != 2 {
		t.Fatal("the target's check left a change or a worktree behind")
	}
}

func TestAcceptSaysWhenTheTargetHasNoCheckOfItsOwn(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	f.check = []string{"sh", "-c", "exit 3"}
	write(t, filepath.Join(f.epic, RecipeFile), f.recipe())
	run(t, f.epic, "add", RecipeFile)
	run(t, f.epic, "commit", "-m", "add a check")
	f.head = run(t, f.epic, "rev-parse", "HEAD")
	_, err := f.accept(t, "hiq_1")
	requireClass(t, err, ClassCheckFailed)
	if !strings.Contains(err.Error(), "has no check") {
		t.Fatalf("error %q should say that the target has no check", err)
	}
	if logged := f.requireCheckRun(t, CheckRed, f.base, f.head); logged.MainResult == nil || *logged.MainResult != CheckNone {
		t.Fatalf("check run %+v, want main_result none", logged)
	}
}

func TestAcceptRetriesAFailedInstallOnANewCardForTheCheckedMerge(t *testing.T) {
	t.Parallel()
	f := checkFixture(t)
	f.moveMain(t, "other.txt", "other\n")
	broken := filepath.Join(f.state, "broken")
	write(t, broken, "")
	first, err := f.accept(t, "hiq_1")
	requireClass(t, err, ClassInstallFailed)
	if err := os.Remove(broken); err != nil {
		t.Fatal(err)
	}
	f.head, f.answers["hiq_2"] = first.CheckedOID, "godta"
	resumed, err := f.accept(t, "hiq_2")
	if err != nil || resumed.Status != StatusInstalled || resumed.ApprovedOID != first.CheckedOID || *resumed.QuestionID != "hiq_2" || f.read(t, "reapproved") != "1" {
		t.Fatalf("retry on a card for the merge: %+v, %v, reapproved %q", resumed, err, f.read(t, "reapproved"))
	}
}

func TestAcceptRetriesAFailedInstallUnderMandateForTheCommitItStartsWith(t *testing.T) {
	t.Parallel()
	f := checkFixture(t)
	f.moveMain(t, "other.txt", "other\n")
	broken := filepath.Join(f.state, "broken")
	write(t, broken, "")
	first, err := f.accept(t, "hiq_1")
	requireClass(t, err, ClassInstallFailed)
	if err := os.Remove(broken); err != nil {
		t.Fatal(err)
	}
	if first.ApprovedOID == first.CheckedOID || first.Basis != BasisApproval {
		t.Fatalf("first record %+v, want a card for the commit under the merge", first)
	}
	resumed, err := f.accept(t, "")
	if err != nil || resumed.Status != StatusInstalled || resumed.Basis != BasisMandate || resumed.QuestionID != nil || resumed.PublicationKey != nil {
		t.Fatalf("retry under mandate: %+v, %v", resumed, err)
	}
	if resumed.ApprovedOID != first.CheckedOID || resumed.CheckedOID != first.CheckedOID {
		t.Fatalf("record %+v, want approved and checked both %s", resumed, first.CheckedOID)
	}
}

func TestAcceptRetriesAFailedInstallAtTheCheckedMerge(t *testing.T) {
	t.Parallel()
	f := checkFixture(t)
	f.moveMain(t, "other.txt", "other\n")
	broken := filepath.Join(f.state, "broken")
	write(t, broken, "")
	first, err := f.accept(t, "hiq_1")
	requireClass(t, err, ClassInstallFailed)
	if err := os.Remove(broken); err != nil {
		t.Fatal(err)
	}
	if first.CheckedOID != run(t, f.epic, "rev-parse", "HEAD") || first.ApprovedOID != f.head {
		t.Fatalf("record %+v", first)
	}
	resumed, err := f.accept(t, "hiq_1")
	if err != nil || resumed.Status != StatusInstalled || resumed.IntegratedOID != first.IntegratedOID || f.integrations != 1 {
		t.Fatalf("retry %+v, %v", resumed, err)
	}
	if f.read(t, "checks") != f.epic+" "+first.CheckedOID+" "+run(t, f.repo, "rev-parse", "main^") {
		t.Fatalf("checks %q, want one", f.read(t, "checks"))
	}
}

func TestAcceptMergesAsGitDoesWhenTheEpicAndTheTargetShareTwoBestBases(t *testing.T) {
	t.Parallel()
	f := checkFixture(t)
	commitFile(t, f.repo, "one.txt", "old\n")
	shared := commitFile(t, f.repo, "two.txt", "old\n")
	run(t, f.repo, "switch", "-c", "x")
	x := commitFile(t, f.repo, "one.txt", "new\n")
	run(t, f.repo, "switch", "-c", "y", shared)
	y := commitFile(t, f.repo, "two.txt", "new\n")
	run(t, f.repo, "switch", "main")
	run(t, f.repo, "merge", "--ff-only", x)
	run(t, f.repo, "merge", "--no-ff", "-m", "merge y", y)
	main := run(t, f.repo, "rev-parse", "HEAD")
	run(t, f.repo, "push", f.remote, "main")

	run(t, f.epic, "reset", "--hard", y)
	run(t, f.epic, "merge", "--no-ff", "-m", "merge x", x)
	commitFile(t, f.epic, "one.txt", "old\n")
	f.head = commitFile(t, f.epic, "two.txt", "old\n")
	if bases := strings.Fields(run(t, f.repo, "merge-base", "--all", f.head, main)); len(bases) != 2 {
		t.Fatalf("merge bases %v, want two", bases)
	}
	asGit := run(t, f.repo, "merge-tree", "--write-tree", f.head, main)

	fails := filepath.Join(f.state, "check-fails")
	write(t, fails, "")
	_, err := f.accept(t, "hiq_1")
	requireClass(t, err, ClassCheckFailed)
	if got := run(t, f.epic, "rev-parse", "HEAD^{tree}"); got != asGit || f.read(t, "checks") == "" {
		t.Fatalf("merged tree %s, want the tree of git merge %s", got, asGit)
	}
	if run(t, f.epic, "show", "HEAD:one.txt") != "old" || run(t, f.epic, "show", "HEAD:two.txt") != "old" {
		t.Fatal("the merge lost what the Epic restored")
	}
	if err := os.Remove(fails); err != nil {
		t.Fatal(err)
	}
	rec, err := f.accept(t, "hiq_1")
	if err != nil || rec.ApprovedOID != f.head || run(t, f.repo, "rev-parse", "main^{tree}") != asGit {
		t.Fatalf("accept on the same card: %+v, %v", rec, err)
	}
}

func TestAcceptReportsARedCandidateAlsoWhenTheTargetsOwnCheckCannotRun(t *testing.T) {
	t.Parallel()
	f := newFixtureWith(t, true, func(f *fixture) {
		f.check, f.checkTimeout = []string{"sh", "-c", "echo checking; exit 3"}, "soon"
	})
	f.checkTimeout = "1m"
	write(t, filepath.Join(f.epic, RecipeFile), f.recipe())
	run(t, f.epic, "add", RecipeFile)
	run(t, f.epic, "commit", "-m", "give check_timeout a duration")
	f.head = run(t, f.epic, "rev-parse", "HEAD")
	_, err := f.accept(t, "hiq_1")
	requireClass(t, err, ClassCheckFailed)
	if !strings.Contains(err.Error(), filepath.Join(f.dir, "checks", "epic.repo.log")) || !strings.Contains(err.Error(), ClassRecipe) {
		t.Fatalf("error %q should name the output and why the target's check could not run", err)
	}
	if logged := f.requireCheckRun(t, CheckRed, f.base, f.head); logged.MainResult != nil {
		t.Fatalf("check run %+v, want no result for the target", logged)
	}
	f.requireUnchanged(t, f.base)
}

func importSameHistoryIntoTargetAndEpic(t *testing.T, f *fixture) {
	t.Helper()
	imported := run(t, f.repo, "commit-tree", f.base+"^{tree}", "-m", "a history of its own")
	run(t, f.repo, "merge", "--allow-unrelated-histories", "--no-ff", "-m", "import into main", imported)
	run(t, f.repo, "push", f.remote, "main")
	run(t, f.epic, "merge", "--allow-unrelated-histories", "--no-ff", "-m", "import into the Epic", imported)
}

func TestAcceptTakesTheExactEpicHeadBeforeItReadsOlderMerges(t *testing.T) {
	t.Parallel()
	for name, approval := range map[string]string{"a card for the Epic head": "hiq_1", "a mandate": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := checkFixture(t)
			importSameHistoryIntoTargetAndEpic(t, f)
			f.head = run(t, f.epic, "rev-parse", "HEAD")
			rec, err := f.accept(t, approval)
			if err != nil || rec.ApprovedOID != f.head || rec.Status != StatusInstalled {
				t.Fatalf("accept of an Epic whose head merges a history of its own: %+v, %v", rec, err)
			}
		})
	}
}

func TestAcceptRefusesACardForACommitUnderAMergeItCannotRebuild(t *testing.T) {
	t.Parallel()
	f := checkFixture(t)
	importSameHistoryIntoTargetAndEpic(t, f)
	_, err := f.accept(t, "hiq_1")
	requireClass(t, err, string(workspace.ErrorApprovalChangeMismatch))
	if f.integrations != 0 || f.read(t, "checks") != "" {
		t.Fatal("a card that does not cover the Epic head was checked or integrated")
	}
}
