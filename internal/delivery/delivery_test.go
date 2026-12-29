package delivery

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/testutil"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func TestMain(m *testing.M) { os.Exit(testutil.Isolate(m)) }

// fixture: a repository whose own checkout has main, the default branch of
// a bare remote, and an Epic worktree on branch epic with one commit. The
// recipe's install appends the delivered commit to installs and writes it
// (or "wrong" when broken exists) to installed, then fails when exit-fails
// exists; it notes the operation and a reapproval.
type fixture struct {
	root, repo, epic, remote, dir, state string
	base, head                           string
	answers                              map[string]string // question ID to option; empty is unanswered
	squashes                             []Squash
	journals                             []string
	integrations                         int
	pushFailures                         int
	check                                []string
	checkTimeout                         string
	after                                func(time.Duration) <-chan time.Time
	now                                  func() time.Time
	turns, left                          int
	onTurn                               func()
	turnErr                              error
	recordedWhenLeft                     bool
}

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func commitFile(t *testing.T, dir, name, text string) string {
	t.Helper()
	write(t, filepath.Join(dir, name), text)
	run(t, dir, "add", name)
	run(t, dir, "commit", "-m", "change "+name)
	return run(t, dir, "rev-parse", "HEAD")
}

func (f *fixture) recipe() string {
	installed := filepath.Join(f.state, "installed")
	recipe, _ := json.Marshal(Recipe{
		Kind:            RecipeKind,
		Install:         []string{"sh", "-c", fmt.Sprintf(`cd %s; echo "$PLY_DELIVERY_COMMIT" >> installs; echo "${PLY_DELIVERY_REAPPROVED-unset}" > reapproved; echo "$PLY_DELIVERY_OPERATION" > operation; if test -f broken; then echo wrong; else echo "$PLY_DELIVERY_COMMIT"; fi > %s; test ! -f exit-fails`, f.state, installed)},
		InstalledCommit: []string{"sh", "-c", "cat " + installed + " 2>/dev/null || true"},
		Check:           f.check,
		CheckTimeout:    f.checkTimeout,
	})
	return string(recipe)
}

func newFixture(t *testing.T, withRecipe bool) *fixture {
	t.Helper()
	return newFixtureWith(t, withRecipe, func(*fixture) {})
}

func newFixtureWith(t *testing.T, withRecipe bool, prepare func(*fixture)) *fixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{root: root, repo: filepath.Join(root, "repo"), epic: filepath.Join(root, "epic"), remote: filepath.Join(root, "remote.git"), dir: filepath.Join(root, "deliveries"), state: filepath.Join(root, "state"), answers: map[string]string{"hiq_1": "godta"}}
	if err := os.Mkdir(f.state, 0o755); err != nil {
		t.Fatal(err)
	}
	prepare(f)
	run(t, root, "init", "--bare", "-b", "main", f.remote)
	run(t, root, "init", "-b", "main", f.repo)
	run(t, f.repo, "config", "user.name", "Fixture")
	run(t, f.repo, "config", "user.email", "fixture@example.invalid")
	if withRecipe {
		write(t, filepath.Join(f.repo, RecipeFile), f.recipe())
	}
	write(t, filepath.Join(f.repo, "shared.txt"), "base\n")
	run(t, f.repo, "add", ".")
	run(t, f.repo, "commit", "-m", "base")
	f.base = run(t, f.repo, "rev-parse", "HEAD")
	run(t, f.repo, "push", f.remote, "main")
	run(t, f.repo, "worktree", "add", "-b", "epic", f.epic)
	f.head = commitFile(t, f.epic, "epic.txt", "epic\n")
	return f
}

func (f *fixture) ports(t *testing.T) Ports {
	repo := workspace.RepoRecord{ID: "repo", Locator: f.repo, Remote: f.remote}
	git := taskwork.SystemDependencies().WorkGit
	return Ports{
		Question: func(id string) (humaninput.Question, error) {
			q := humaninput.Question{QuestionID: id, PublicationKey: "review/" + id, Scope: humaninput.Scope{ProjectID: "project"}}
			option, ok := f.answers[id]
			if !ok {
				return humaninput.Question{}, &humaninput.Error{Code: humaninput.CodeNotFound}
			}
			if option != "" {
				q.Answer = &humaninput.Answer{OptionID: &option, RecordedAtUTC: "2026-12-20T12:00:00Z"}
			}
			return q, nil
		},
		ReviewHasChange: func(key, repoID, oid string) (bool, error) {
			return strings.HasPrefix(key, "review/") && repoID == "repo" && oid == f.head, nil
		},
		Integrate: func(ref, targetOID, epicOID, message string) (string, error) {
			f.integrations++
			if got := run(t, f.repo, "rev-parse", ref); got != targetOID {
				return "", fmt.Errorf("target %s moved to %s", targetOID, got)
			}
			if got := run(t, f.repo, "rev-parse", "refs/heads/epic"); got != epicOID {
				return "", fmt.Errorf("Epic %s moved to %s", epicOID, got)
			}
			squash := run(t, f.repo, "commit-tree", epicOID+"^{tree}", "-p", targetOID, "-m", message)
			f.squashes = append(f.squashes, Squash{EpicOID: epicOID, SquashOID: squash, TargetRef: ref})
			run(t, f.repo, "merge", "--ff-only", squash)
			return squash, nil
		},
		Journal: func(ref, base, epic, squash string) error {
			f.journals = append(f.journals, base+" "+squash)
			return nil
		},
		Push: func(ref, expected, result string) (string, error) {
			if f.pushFailures > 0 {
				f.pushFailures--
				return "", errors.New("network down")
			}
			return git.PushIntegratedRef(repo, ref, expected, result)
		},
		Now: func() time.Time {
			if f.now != nil {
				return f.now()
			}
			return time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
		},
		Squashes:           func() ([]Squash, error) { return f.squashes, nil },
		BacklogWorkStarted: func() (map[string]time.Time, error) { return map[string]time.Time{}, nil },
		StartedAgents:      func(string) (map[string]bool, error) { return nil, nil },
		Turn: func() (func(), error) {
			f.turns++
			if f.turnErr != nil {
				return nil, f.turnErr
			}
			if f.onTurn != nil {
				f.onTurn()
			}
			return func() {
				f.left++
				_, err := Load(f.dir, "epic.repo")
				f.recordedWhenLeft = err == nil
			}, nil
		},
		After: func(d time.Duration) <-chan time.Time {
			if f.after != nil {
				return f.after(d)
			}
			return time.After(d)
		},
		Log: io.Discard,
	}
}

func (f *fixture) input(approval string) AcceptInput {
	return AcceptInput{Dir: f.dir, ProjectID: "project", RepoID: "repo", EpicID: "epic", EpicWorktree: f.epic, EpicRef: "refs/heads/epic", Target: f.repo, Remote: f.remote, Approval: approval, Mandate: approval == "", Message: "Deliver epic"}
}

func (f *fixture) accept(t *testing.T, approval string) (Record, error) {
	return Accept(f.input(approval), f.ports(t))
}

func (f *fixture) revert(t *testing.T) (Record, error) {
	return Revert(RevertInput{Dir: f.dir, ID: "epic.repo", Target: f.repo, Remote: f.remote}, f.ports(t))
}

func (f *fixture) read(t *testing.T, name string) string {
	t.Helper()
	data, _ := os.ReadFile(filepath.Join(f.state, name))
	return strings.TrimSpace(string(data))
}

func requireClass(t *testing.T, err error, class string) {
	t.Helper()
	var de *Error
	var we *workspace.WorkItemError
	switch {
	case errors.As(err, &de) && de.Class == class:
	case errors.As(err, &we) && string(we.Class) == class:
	default:
		t.Fatalf("want %s, got %v", class, err)
	}
}

func (f *fixture) requireUnchanged(t *testing.T, main string) {
	t.Helper()
	if got := run(t, f.repo, "rev-parse", "main"); got != main {
		t.Fatalf("main moved to %s", got)
	}
	if got := run(t, f.remote, "rev-parse", "main"); got != f.base {
		t.Fatalf("remote moved to %s", got)
	}
	if _, err := Load(f.dir, "epic.repo"); err == nil {
		t.Fatal("a refused delivery was recorded")
	}
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

func TestAcceptIntegratesInstallsAndPushes(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	rec, err := f.accept(t, "")
	if err != nil {
		t.Fatal(err)
	}
	main := run(t, f.repo, "rev-parse", "main")
	if rec.Status != StatusInstalled || rec.Basis != BasisMandate || rec.QuestionID != nil || rec.ApprovedOID != f.head || rec.IntegratedOID != main || *rec.InstalledCommit != main || rec.InstalledAt == nil || *rec.PushedOID != main || rec.TargetRef != "refs/heads/main" || rec.UpdatedAt == "" {
		t.Fatalf("record %+v", rec)
	}
	if run(t, f.remote, "rev-parse", "main") != main || run(t, f.repo, "rev-parse", "main^") != f.base || len(f.journals) != 1 {
		t.Fatal("target not squashed onto base, journaled and pushed")
	}
	if exists(filepath.Join(f.state, "tested")) {
		t.Fatal("test ran although the target had not moved")
	}
	list, err := List(f.dir)
	if err != nil || len(list) != 1 || list[0].ID != "epic.repo" || list[0].BacklogItems == nil {
		t.Fatalf("list %+v %v", list, err)
	}
	again, err := f.accept(t, "")
	if err != nil || again.Status != StatusInstalled || f.integrations != 1 || f.read(t, "installs") != main {
		t.Fatalf("repeat %+v %v", again, err)
	}
}

func TestAcceptDoesNotReportNewCommitAsInstalled(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	first, err := f.accept(t, "hiq_1")
	if err != nil {
		t.Fatal(err)
	}
	commitFile(t, f.epic, "epic.txt", "follow-up\n")
	run(t, f.epic, "rebase", "--onto", first.IntegratedOID, first.ApprovedOID)
	head := run(t, f.epic, "rev-parse", "HEAD")
	_, err = f.accept(t, "hiq_1")
	requireStateError(t, err, first.IntegratedOID, head, "new Epic from refs/heads/main")
	f.head, f.answers["hiq_2"] = head, "godta"
	_, err = f.accept(t, "hiq_2")
	requireStateError(t, err, first.IntegratedOID, head, "new Epic from refs/heads/main")
	if f.read(t, "installs") != first.IntegratedOID || run(t, f.remote, "rev-parse", "main") != first.IntegratedOID {
		t.Fatal("refused delivery installed or pushed a commit")
	}
}

func requireStateError(t *testing.T, err error, details ...string) {
	t.Helper()
	requireClass(t, err, ClassState)
	for _, detail := range details {
		if !strings.Contains(err.Error(), detail) {
			t.Errorf("error %q should contain %q", err, detail)
		}
	}
}

func TestAcceptReturnsStoredDeliveryWithoutNewContent(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	first, err := f.accept(t, "")
	if err != nil {
		t.Fatal(err)
	}
	f.answers["hiq_9"] = "avvis"
	checkStored := func() {
		t.Helper()
		again, err := f.accept(t, "hiq_9")
		if err != nil || !reflect.DeepEqual(again, first) || f.read(t, "installs") != first.IntegratedOID {
			t.Fatalf("repeat accept: %+v, %v; want stored %+v", again, err, first)
		}
	}
	checkStored()
	run(t, f.epic, "reset", "--hard", first.IntegratedOID)
	checkStored()
	next := commitFile(t, f.repo, "other.txt", "later target change\n")
	run(t, f.repo, "push", f.remote, "main")
	run(t, f.epic, "commit", "--allow-empty", "-m", "same delivered content")
	checkStored()
	run(t, f.epic, "reset", "--hard", next)
	run(t, f.epic, "commit", "--allow-empty", "-m", "same current target content")
	checkStored()
}

func TestAcceptRequiresApprovedCommitToResumeFailedInstall(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	broken := filepath.Join(f.state, "broken")
	write(t, broken, "")
	first, err := f.accept(t, "hiq_1")
	requireClass(t, err, ClassInstallFailed)
	if err := os.Remove(broken); err != nil {
		t.Fatal(err)
	}
	checkStopped := func(approval, head string) {
		t.Helper()
		_, err := f.accept(t, approval)
		requireStateError(t, err, first.IntegratedOID, head, "restore", first.ApprovedOID, "new Epic from refs/heads/main")
	}
	newHead := commitFile(t, f.epic, "epic.txt", "follow-up\n")
	checkStopped("", newHead)
	checkStopped("hiq_1", newHead)
	f.head, f.answers["hiq_2"] = newHead, "godta"
	checkStopped("hiq_2", newHead)
	run(t, f.epic, "reset", "--hard", first.IntegratedOID)
	checkStopped("", first.IntegratedOID)
	run(t, f.epic, "branch", "-m", "saved-epic")
	checkStopped("", "(missing)")
	run(t, f.epic, "branch", "-m", "epic")
	if f.read(t, "installs") != first.IntegratedOID || run(t, f.remote, "rev-parse", "main") != f.base {
		t.Fatal("refused retry installed or pushed a commit")
	}
	run(t, f.epic, "reset", "--hard", first.ApprovedOID)
	resumed, err := f.accept(t, "")
	if err != nil || resumed.Status != StatusInstalled || resumed.IntegratedOID != first.IntegratedOID {
		t.Fatalf("retry at approved commit: %+v, %v", resumed, err)
	}
}

func TestAcceptRefusesCheckoutOffTheRemoteDefaultBranch(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	run(t, f.repo, "switch", "-c", "other")
	_, err := f.accept(t, "")
	requireClass(t, err, ClassState)
	if f.integrations != 0 {
		t.Fatal("integrated into another branch")
	}
}

func TestAcceptStopsWhenTheCheckoutHasCommitsTheRemoteLacks(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	main := commitFile(t, f.repo, "other.txt", "other\n")
	_, err := f.accept(t, "hiq_1")
	requireClass(t, err, ClassTargetMoved)
	f.requireUnchanged(t, main)
	if run(t, f.epic, "rev-parse", "HEAD") != f.head || f.integrations != 0 {
		t.Fatal("the Epic changed or was integrated")
	}
}

// Only the checked commit is delivered, even when the Epic moves meanwhile.
func TestAcceptDeliversOnlyTheApprovedCommit(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	ports := f.ports(t)
	reviewHasChange := ports.ReviewHasChange
	ports.ReviewHasChange = func(key, repoID, oid string) (bool, error) {
		commitFile(t, f.epic, "late.txt", "late\n")
		return reviewHasChange(key, repoID, oid)
	}
	if _, err := Accept(f.input("hiq_1"), ports); err == nil {
		t.Fatal("delivered although the Epic moved after the check")
	}
	f.requireUnchanged(t, f.base)
}

func TestAcceptRechecksApprovalAfterItsTurnStarts(t *testing.T) {
	t.Parallel()
	f := newFixture(t, false)
	f.onTurn = func() { f.answers["hiq_1"] = "avvis" }

	_, err := f.accept(t, "hiq_1")
	requireClass(t, err, string(workspace.ErrorApprovalNotGodta))
	if f.turns != 1 || f.left != 1 {
		t.Fatalf("turns: %d entered, %d left", f.turns, f.left)
	}
	f.requireUnchanged(t, f.base)
}

func TestAcceptRecordsInstallFailedAndContinues(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	write(t, filepath.Join(f.state, "broken"), "")
	_, err := f.accept(t, "")
	requireClass(t, err, ClassInstallFailed)
	rec, err := Load(f.dir, "epic.repo")
	if err != nil || rec.Status != StatusInstallFailed || *rec.InstalledCommit != "wrong" || rec.Failure == nil || rec.PushedOID != nil {
		t.Fatalf("record %+v %v", rec, err)
	}
	if run(t, f.remote, "rev-parse", "main") != f.base {
		t.Fatal("pushed after a failed install")
	}
	if err := os.Remove(filepath.Join(f.state, "broken")); err != nil {
		t.Fatal(err)
	}
	rec, err = f.accept(t, "")
	if err != nil || rec.Status != StatusInstalled || *rec.InstalledCommit != rec.IntegratedOID || rec.Failure != nil || f.integrations != 1 {
		t.Fatalf("continue %+v %v", rec, err)
	}
	if run(t, f.remote, "rev-parse", "main") != rec.IntegratedOID {
		t.Fatal("continued delivery not pushed")
	}
}

// A retry after a stopped install checks the card it is given; a new godta
// card is a reapproval the recipe sees.
func TestAcceptRetryChecksTheNewCard(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	write(t, filepath.Join(f.state, "broken"), "")
	_, err := f.accept(t, "hiq_1")
	requireClass(t, err, ClassInstallFailed)
	if f.read(t, "reapproved") != "" {
		t.Fatal("first attempt marked as reapproved")
	}
	f.answers["hiq_2"] = "avvis"
	_, err = f.accept(t, "hiq_2")
	requireClass(t, err, string(workspace.ErrorApprovalNotGodta))
	f.answers["hiq_3"] = "godta"
	rec, err := f.accept(t, "hiq_3")
	requireClass(t, err, ClassInstallFailed)
	if f.read(t, "reapproved") != "1" || *rec.QuestionID != "hiq_3" {
		t.Fatalf("new card not used: %+v", rec)
	}
	if err := os.Remove(filepath.Join(f.state, "broken")); err != nil {
		t.Fatal(err)
	}
	rec, err = f.accept(t, "")
	if err != nil || rec.Basis != BasisMandate || rec.QuestionID != nil || rec.Status != StatusInstalled {
		t.Fatalf("mandate retry %+v %v", rec, err)
	}
}

// Nothing says installed before the push; a retry installs again but does
// not integrate again.
func TestAcceptRecordsOnlyAfterPush(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	f.pushFailures = 1
	_, err := f.accept(t, "")
	if err == nil {
		t.Fatal("push failure not reported")
	}
	if _, err := Load(f.dir, "epic.repo"); err == nil {
		t.Fatal("recorded before the push")
	}
	commitFile(t, f.epic, "epic.txt", "follow-up\n")
	_, err = f.accept(t, "")
	requireClass(t, err, ClassTargetMoved)
	run(t, f.epic, "reset", "--hard", f.head)
	rec, err := f.accept(t, "")
	if err != nil || rec.Status != StatusInstalled || f.integrations != 1 || len(strings.Fields(f.read(t, "installs"))) != 2 || len(f.journals) != 2 {
		t.Fatalf("retry %+v %v, %d integrations, installs %q", rec, err, f.integrations, f.read(t, "installs"))
	}
	if run(t, f.remote, "rev-parse", "main") != rec.IntegratedOID {
		t.Fatal("retry not pushed")
	}
	again, err := f.accept(t, "")
	if err != nil || !reflect.DeepEqual(again, rec) {
		t.Fatalf("repeat after push retry: %+v, %v; want %+v", again, err, rec)
	}
}

func TestDeliveryAcceptResumesAfterAPartialBacklogUpdateAndRevertWarns(t *testing.T) {
	t.Parallel()
	f := newFixture(t, false)
	dir := filepath.Join(f.root, "backlog")
	store := backlog.Open(dir)
	add := func(title string) backlog.Item {
		t.Helper()
		item, err := store.Add(title, "Epic work", "fixture")
		if err != nil {
			t.Fatal(err)
		}
		return item
	}
	first, second := add("First"), add("Second")
	path := filepath.Join(dir, second.ID+".json")
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ports := f.ports(t)
	ports.Backlog = func() (backlog.Store, error) { return store, nil }
	var log bytes.Buffer
	ports.Log = &log
	accept := func() (Record, error) {
		return Accept(AcceptInput{
			Dir: f.dir, ProjectID: "project", RepoID: "repo", EpicID: "epic",
			EpicWorktree: f.epic, EpicRef: "refs/heads/epic", Target: f.repo, Remote: f.remote,
			BacklogItems: []string{first.ID, second.ID}, Mandate: true, Message: "Deliver epic",
		}, ports)
	}
	check := func(id string, status backlog.Status, notes int) {
		t.Helper()
		item, err := store.Read(id)
		if err != nil || item.Status != status || len(item.Notes) != notes {
			t.Fatalf("backlog item %s: %+v, %v", id, item, err)
		}
	}

	f.pushFailures = 1
	if _, err := accept(); err == nil {
		t.Fatal("push failure not reported")
	}
	check(first.ID, backlog.StatusOpen, 0)
	check(second.ID, backlog.StatusOpen, 0)

	write(t, path, "invalid JSON")
	partial, err := accept()
	if err == nil || !strings.Contains(err.Error(), second.ID) || run(t, f.remote, "rev-parse", "main") != partial.IntegratedOID {
		t.Fatalf("accept should report the failed backlog write after push: %+v, %v", partial, err)
	}
	check(first.ID, backlog.StatusDone, 1)
	write(t, path, string(saved))
	rec, err := accept()
	if err != nil || rec.Status != StatusIntegrated || f.integrations != 1 {
		t.Fatalf("accept retry: %+v, %v, integrations %d", rec, err, f.integrations)
	}
	check(first.ID, backlog.StatusDone, 1)
	check(second.ID, backlog.StatusDone, 1)

	saved, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	revert := func() (Record, error) {
		return Revert(RevertInput{Dir: f.dir, ID: rec.ID, Target: f.repo, Remote: f.remote}, ports)
	}
	write(t, path, "invalid JSON")
	reverted, err := revert()
	if err != nil || reverted.Status != StatusReverted || reverted.RevertOID == nil || run(t, f.remote, "rev-parse", "main") != *reverted.RevertOID || !strings.Contains(log.String(), second.ID) {
		t.Fatalf("revert should push and warn about the failed backlog update: %+v, %v, log %q", reverted, err, log.String())
	}
	check(first.ID, backlog.StatusOpen, 2)
	write(t, path, string(saved))
	check(second.ID, backlog.StatusDone, 1)
}

func TestRevertAddsRevertCommitInstallsAndPushes(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	run(t, f.repo, "config", "revert.reference", "true")
	delivered, err := f.accept(t, "")
	if err != nil {
		t.Fatal(err)
	}
	f.pushFailures = 1
	if _, err := f.revert(t); err == nil {
		t.Fatal("push failure not reported")
	}
	if rec, _ := Load(f.dir, "epic.repo"); rec.Status != StatusInstalled || rec.RevertOID != nil || rec.RevertIntent == nil || rec.RevertIntent.ParentOID != delivered.IntegratedOID || rec.RevertIntent.RemoteOID != delivered.IntegratedOID {
		t.Fatalf("reverted before the push, or no intent: %+v", rec)
	}
	rec, err := f.revert(t)
	if err != nil {
		t.Fatal(err)
	}
	main := run(t, f.repo, "rev-parse", "main")
	if rec.Status != StatusReverted || *rec.RevertOID != main || *rec.InstalledCommit != main || rec.RevertedAt == nil || *rec.PushedOID != main {
		t.Fatalf("record %+v", rec)
	}
	if run(t, f.repo, "rev-parse", "main^") != delivered.IntegratedOID || run(t, f.repo, "rev-parse", "main^{tree}") != run(t, f.repo, "rev-parse", f.base+"^{tree}") {
		t.Fatal("revert is not one commit on top restoring the base tree")
	}
	if run(t, f.remote, "rev-parse", "main") != main || f.read(t, "operation") != "revert" {
		t.Fatal("revert not pushed or not installed as a revert")
	}
	_, err = f.revert(t)
	requireClass(t, err, ClassState)
	_, err = f.accept(t, "")
	requireClass(t, err, ClassState)
}

// A delivery that brought the recipe cannot be reverted by Ply: the revert
// would remove the install while the delivered version keeps running.
func TestRevertRefusesToRemoveTheRecipe(t *testing.T) {
	t.Parallel()
	f := newFixture(t, false)
	write(t, filepath.Join(f.epic, RecipeFile), f.recipe())
	run(t, f.epic, "add", RecipeFile)
	run(t, f.epic, "commit", "-m", "recipe")
	f.head = run(t, f.epic, "rev-parse", "HEAD")
	rec, err := f.accept(t, "")
	if err != nil || rec.Status != StatusInstalled {
		t.Fatalf("accept %+v %v", rec, err)
	}
	_, err = f.revert(t)
	requireClass(t, err, ClassState)
	if run(t, f.repo, "rev-parse", "main") != rec.IntegratedOID || f.read(t, "installed") != rec.IntegratedOID {
		t.Fatal("refused revert changed the target or the installation")
	}
}

// An integration cut off before its record continues from the squash the
// Epic binding recorded.
func TestAcceptContinuesFromRecordedSquash(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	p := f.ports(t)
	p.Journal = func(string, string, string, string) error { return errors.New("journal unavailable") }
	_, err := Accept(AcceptInput{Dir: f.dir, ProjectID: "project", RepoID: "repo", EpicID: "epic", EpicWorktree: f.epic, EpicRef: "refs/heads/epic", Target: f.repo, Remote: f.remote, Mandate: true, Message: "Deliver epic"}, p)
	if err == nil || f.integrations != 1 {
		t.Fatalf("interrupted run: %v", err)
	}
	rec, err := f.accept(t, "")
	if err != nil || rec.Status != StatusInstalled || f.integrations != 1 || rec.IntegratedOID != f.squashes[0].SquashOID || rec.ApprovedOID != f.head || len(f.journals) != 1 {
		t.Fatalf("continue %+v %v", rec, err)
	}
}

func TestAcceptRefusesApprovalWithoutGodta(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		answer string
		later  bool
		class  workspace.WorkItemErrorClass
	}{
		"avvis":      {"avvis", false, workspace.ErrorApprovalNotGodta},
		"unanswered": {"", false, workspace.ErrorApprovalMissing},
		"other head": {"godta", true, workspace.ErrorApprovalChangeMismatch},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t, true)
			if tc.later {
				commitFile(t, f.epic, "later.txt", "later\n")
			}
			f.answers["hiq_1"] = tc.answer
			_, err := f.accept(t, "hiq_1")
			requireClass(t, err, string(tc.class))
			f.requireUnchanged(t, f.base)
		})
	}
}

// A revert pushes over the remote tip it observed, also when later commits
// were pushed after the delivery.
func TestRevertPushesOverALaterCommit(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	delivered, err := f.accept(t, "")
	if err != nil {
		t.Fatal(err)
	}
	later := commitFile(t, f.repo, "later.txt", "later\n")
	run(t, f.repo, "push", f.remote, "main")
	rec, err := f.revert(t)
	if err != nil {
		t.Fatal(err)
	}
	if run(t, f.repo, "rev-parse", "main^") != later || run(t, f.remote, "rev-parse", "main") != *rec.RevertOID || run(t, f.repo, "show", "main:later.txt") != "later" {
		t.Fatalf("revert of %s not pushed on top of %s", delivered.IntegratedOID, later)
	}
	if _, err := os.Stat(filepath.Join(f.repo, "epic.txt")); err == nil {
		t.Fatal("the delivered change is still there")
	}
}

// An install that exits non-zero has not installed, even when
// installed_commit already reports the commit; the next accept installs again.
func TestAcceptInstallsAgainAfterAFailedInstallStep(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	write(t, filepath.Join(f.state, "exit-fails"), "")
	_, err := f.accept(t, "")
	requireClass(t, err, ClassInstallFailed)
	if run(t, f.remote, "rev-parse", "main") != f.base {
		t.Fatal("pushed after a failed install step")
	}
	if err := os.Remove(filepath.Join(f.state, "exit-fails")); err != nil {
		t.Fatal(err)
	}
	rec, err := f.accept(t, "")
	if err != nil || rec.Status != StatusInstalled || len(strings.Fields(f.read(t, "installs"))) != 2 {
		t.Fatalf("retry %+v %v, installs %q", rec, err, f.read(t, "installs"))
	}
}

// The recipe sees the delivery's own operation and reapproval, never ones
// inherited from the caller. Not parallel: it sets the process environment.
func TestRecipeGetsOnlyTheDeliverysOwnVariables(t *testing.T) {
	t.Setenv("PLY_DELIVERY_REAPPROVED", "1")
	t.Setenv("PLY_DELIVERY_OPERATION", "inherited")
	f := newFixture(t, true)
	if _, err := f.accept(t, "hiq_1"); err != nil {
		t.Fatal(err)
	}
	if f.read(t, "reapproved") != "" || f.read(t, "operation") != "accept" {
		t.Fatalf("recipe saw reapproved %q, operation %q", f.read(t, "reapproved"), f.read(t, "operation"))
	}
}

// A delivery whose install step failed may have replaced what runs without
// confirmation; Ply does not revert it.
func TestRevertStopsAfterAnUnconfirmedInstall(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	write(t, filepath.Join(f.state, "exit-fails"), "")
	_, err := f.accept(t, "")
	requireClass(t, err, ClassInstallFailed)
	main := run(t, f.repo, "rev-parse", "main")
	_, err = f.revert(t)
	requireClass(t, err, ClassState)
	if rec, _ := Load(f.dir, "epic.repo"); run(t, f.repo, "rev-parse", "main") != main || rec.RevertIntent != nil || len(strings.Fields(f.read(t, "installs"))) != 1 {
		t.Fatal("the refused revert changed the target, the record or the installation")
	}
}

// A revert never publishes a local commit the remote does not have, other
// than the delivery's own squash.
func TestRevertStopsOnAnUnpushedForeignCommit(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	delivered, err := f.accept(t, "")
	if err != nil {
		t.Fatal(err)
	}
	foreign := commitFile(t, f.repo, "foreign.txt", "foreign\n")
	_, err = f.revert(t)
	requireClass(t, err, ClassState)
	if run(t, f.repo, "rev-parse", "main") != foreign || run(t, f.remote, "rev-parse", "main") != delivered.IntegratedOID {
		t.Fatal("the refused revert changed the target or the remote")
	}
}

// The delivery's own unpushed squash after install_failed may be reverted.
func TestRevertOfAnUnpushedDeliveryAfterAFailedCheck(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	write(t, filepath.Join(f.state, "broken"), "")
	_, err := f.accept(t, "")
	requireClass(t, err, ClassInstallFailed)
	if err := os.Remove(filepath.Join(f.state, "broken")); err != nil {
		t.Fatal(err)
	}
	rec, err := f.revert(t)
	if err != nil || rec.Status != StatusReverted || run(t, f.remote, "rev-parse", "main") != *rec.RevertOID {
		t.Fatalf("revert %+v %v", rec, err)
	}
}

// A remote target that moved before accept stops it before any local effect.
func TestAcceptStopsWhenTheRemoteTargetMoved(t *testing.T) {
	t.Parallel()
	f := newFixture(t, true)
	other := run(t, f.repo, "commit-tree", f.base+"^{tree}", "-p", f.base, "-m", "elsewhere")
	run(t, f.repo, "push", f.remote, other+":refs/heads/main")
	_, err := f.accept(t, "")
	requireClass(t, err, ClassTargetMoved)
	if f.integrations != 0 || len(f.journals) != 0 || f.read(t, "installs") != "" || run(t, f.repo, "rev-parse", "main") != f.base {
		t.Fatal("accept acted before seeing the moved remote")
	}
}

func TestRetryAfterInstallFailureUsesRecordedApproval(t *testing.T) {
	f := newFixture(t, true)
	write(t, filepath.Join(f.state, "broken"), "")
	_, err := f.accept(t, "hiq_1")
	requireClass(t, err, ClassInstallFailed)
	delete(f.answers, "hiq_1")
	if err := os.Remove(filepath.Join(f.state, "broken")); err != nil {
		t.Fatal(err)
	}
	rec, err := f.accept(t, "hiq_1")
	if err != nil || rec.Status != StatusInstalled || rec.ApprovedOID != f.head {
		t.Fatalf("retry: %+v %v", rec, err)
	}
}

func nothingOlder() ([]string, error) { return nil, nil }

func TestUnusedApprovalExpiresAfterFortyEightHours(t *testing.T) {
	f := newFixture(t, false)
	p := f.ports(t)
	at := p.Now().Add(48 * time.Hour)
	p.Now = func() time.Time { return at }
	rec := Record{ProjectID: "project", RepoID: "repo", ApprovedOID: f.head}
	in := AcceptInput{Approval: "hiq_1"}
	if _, err := authorize(&rec, in, p, rec.ApprovedOID, nothingOlder); err != nil {
		t.Fatal(err)
	}
	at = at.Add(time.Nanosecond)
	_, err := authorize(&rec, in, p, rec.ApprovedOID, nothingOlder)
	requireClass(t, err, string(workspace.ErrorApprovalMissing))
}

func TestRetryReadsTheAnswerOnARepublishedCard(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	hi := humaninput.SystemDependencies()
	hi.Now = func() time.Time { return now }
	hi.Workspace.Dependencies = workspace.SystemDependenciesAt(root)
	if _, err := workspace.Init(hi.Workspace.Dependencies); err != nil {
		t.Fatal(err)
	}
	if _, err := workspace.AddProject(hi.Workspace.Dependencies, workspace.ProjectAddInput{ProjectID: "p", Name: "Project", Wrapper: root}); err != nil {
		t.Fatal(err)
	}
	work, err := workspace.DefinedProjectWork(root, "p")
	if err != nil {
		t.Fatal(err)
	}
	draft := humaninput.QuestionDraft{
		Kind: humaninput.DraftKind, SchemaVersion: humaninput.SchemaVersion, ProjectID: "p", PublicationKey: "review/test",
		ActivityID: "review", ActivityTitle: "Review", Provider: "codex", OriginCWD: root,
		Text: "Deliver?", Reason: "Review.", AnswerKind: humaninput.AnswerChoice,
		Options: []humaninput.Option{
			{ID: "godta", Label: "Godta", Consequence: "Deliver."},
			{ID: "avvis", Label: "Avvis", Consequence: "Stop."},
		},
	}
	askAndAnswer := func(option string) string {
		t.Helper()
		q, err := humaninput.AskDraft(hi, root, draft)
		if err != nil {
			t.Fatal(err)
		}
		preview, err := humaninput.PreviewAnswer(hi, root, q.QuestionID, "request-"+option, humaninput.AnswerValue{AnswerKind: humaninput.AnswerChoice, OptionID: &option})
		if err != nil {
			t.Fatal(err)
		}
		if status, err := humaninput.Apply(hi, root, preview.Request); err != nil || status.State != humaninput.StatusRecorded {
			t.Fatalf("answer: %s %v", status.State, err)
		}
		return q.QuestionID
	}
	ports := Ports{
		Now: hi.Now,
		Question: func(id string) (humaninput.Question, error) {
			return humaninput.Show(hi, root, id)
		},
		ReviewHasChange: func(key, repo, oid string) (bool, error) {
			return key == draft.PublicationKey && repo == "repo" && oid == "head", nil
		},
	}
	in := AcceptInput{Approval: askAndAnswer("godta")}
	rec := Record{ProjectID: "p", RepoID: "repo", ApprovedOID: "head"}
	if _, err := authorize(&rec, in, ports, rec.ApprovedOID, nothingOlder); err != nil {
		t.Fatal(err)
	}
	rec.Status = StatusInstallFailed
	now = now.Add(48*time.Hour + time.Nanosecond)
	if count, err := humaninput.RemoveExpired(work, now.Add(-48*time.Hour), true, nil); err != nil || count != 1 {
		t.Fatalf("clean: %d %v", count, err)
	}
	if _, err := authorize(&rec, in, ports, rec.ApprovedOID, nothingOlder); err != nil {
		t.Fatalf("missing card: %v", err)
	}
	if id := askAndAnswer("avvis"); id != in.Approval {
		t.Fatalf("republished card ID %s, want %s", id, in.Approval)
	}
	_, err = authorize(&rec, in, ports, rec.ApprovedOID, nothingOlder)
	requireClass(t, err, string(workspace.ErrorApprovalNotGodta))
}

func TestRecordWithoutCheckedCommitIsRefused(t *testing.T) {
	t.Parallel()
	f := newFixture(t, false)
	if _, err := f.accept(t, ""); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(f.dir, "epic.repo.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]any
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	delete(stored, "checked_oid")
	if data, err = json.Marshal(stored); err != nil {
		t.Fatal(err)
	}
	write(t, path, string(data))
	_, err = Load(f.dir, "epic.repo")
	requireClass(t, err, ClassIO)
	if !strings.Contains(err.Error(), "checked_oid") {
		t.Fatalf("error %q should name checked_oid", err)
	}
	if _, err := List(f.dir); err == nil {
		t.Fatal("a record without checked_oid was listed")
	}
}

func TestAcceptHoldsItemOpenAfterALateNoteFromOutsideTheWork(t *testing.T) {
	t.Parallel()
	f := newFixture(t, false)
	store := backlog.Open(filepath.Join(f.root, "backlog"))
	before, after := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	started := map[string]time.Time{}
	type noteCase struct {
		name, author string
		workStarted  time.Time
		assessedBy   string
		held         bool
	}
	cases := []noteCase{
		{"item agent after start", "planner", after, "", false},
		{"delegate after start", "delegate", after, "", false},
		{"other agent after start", "other", after, "", true},
		{"no author after start", "", after, "", true},
		{"loop job after start", "loop:sort", after, "", false},
		{"ply after start", "ply:input-answer", after, "", false},
		{"other agent before start", "other", before, "", false},
		{"no author before start", "", before, "", false},
		{"other agent before the item agent's assessment", "other", after, "planner", false},
		{"other agent before another agent's assessment", "other", after, "other", true},
	}
	ids := []string{}
	for _, c := range cases {
		item, err := store.Add(c.name, "Epic work", "planner")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.AddNoteAs(item.ID, "A new requirement", c.author); err != nil {
			t.Fatal(err)
		}
		if c.assessedBy != "" {
			if _, err := store.Assess(item.ID, backlog.Assessment{Outcome: backlog.OutcomeReady, Why: "Read the note", Agent: c.assessedBy}); err != nil {
				t.Fatal(err)
			}
		}
		started[item.ID] = c.workStarted
		ids = append(ids, item.ID)
	}
	ports := f.ports(t)
	ports.Backlog = func() (backlog.Store, error) { return store, nil }
	ports.BacklogWorkStarted = func() (map[string]time.Time, error) { return started, nil }
	ports.StartedAgents = func(agent string) (map[string]bool, error) {
		if agent != "planner" {
			return nil, fmt.Errorf("asked for the agents %s started", agent)
		}
		return map[string]bool{"delegate": true}, nil
	}
	in := f.input("")
	in.BacklogItems = ids
	rec, err := Accept(in, ports)
	if err != nil {
		t.Fatal(err)
	}

	delivered := fmt.Sprintf("Delivered in Epic epic at commit %s.", rec.IntegratedOID)
	var held []HeldOpen
	for i, c := range cases {
		item, err := store.Read(ids[i])
		if err != nil || len(item.Notes) != 2 {
			t.Fatalf("%s: %+v, %v", c.name, item, err)
		}
		last := item.Notes[1]
		if last.Author != "ply:delivery" {
			t.Errorf("%s: delivery note by %q, want ply:delivery", c.name, last.Author)
		}
		if !c.held {
			if item.Status != backlog.StatusDone || last.Text != delivered {
				t.Errorf("%s: %s with %q, want done with %q", c.name, item.Status, last.Text, delivered)
			}
			continue
		}
		author := c.author
		if author == "" {
			author = "an unknown author"
		}
		want := fmt.Sprintf("Held open: note 1 by %s came after the work started in Epic epic. Delivered in Epic epic at commit %s.", author, rec.IntegratedOID)
		if item.Status != backlog.StatusOpen || last.Text != want {
			t.Errorf("%s: %s with %q, want open with %q", c.name, item.Status, last.Text, want)
		}
		held = append(held, HeldOpen{Item: ids[i], Note: 1, Author: c.author})
	}
	if !reflect.DeepEqual(rec.HeldOpen, held) {
		t.Fatalf("record held_open = %+v, want %+v", rec.HeldOpen, held)
	}
	stored, err := Load(f.dir, rec.ID)
	if err != nil || !reflect.DeepEqual(stored.HeldOpen, held) {
		t.Fatalf("stored held_open = %+v, %v, want %+v", stored.HeldOpen, err, held)
	}
}

func TestAcceptRecordsALateNoteOnAnItemAnotherEpicKeepsOpen(t *testing.T) {
	t.Parallel()
	f := newFixture(t, false)
	store := backlog.Open(filepath.Join(f.root, "backlog"))
	item, err := store.Add("Shared work", "Work in two Epics", "planner")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddNoteAs(item.ID, "A new requirement", "other"); err != nil {
		t.Fatal(err)
	}
	ports := f.ports(t)
	ports.Backlog = func() (backlog.Store, error) { return store, nil }
	ports.PendingBacklogItems = func() (map[string]bool, error) { return map[string]bool{item.ID: true}, nil }
	ports.BacklogWorkStarted = func() (map[string]time.Time, error) {
		return map[string]time.Time{item.ID: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}, nil
	}
	in := f.input("")
	in.BacklogItems = []string{item.ID}
	rec, err := Accept(in, ports)
	if err != nil {
		t.Fatal(err)
	}

	want := fmt.Sprintf("Held open: note 1 by other came after the work started in Epic epic. Delivered part of this item in Epic epic at commit %s.", rec.IntegratedOID)
	got, err := store.Read(item.ID)
	if err != nil || got.Status != backlog.StatusOpen || len(got.Notes) != 2 || got.Notes[1].Text != want || got.Notes[1].Author != "ply:delivery" {
		t.Fatalf("item = %+v, %v, want open with the note %q by ply:delivery", got, err, want)
	}
	if held := []HeldOpen{{Item: item.ID, Note: 1, Author: "other"}}; !reflect.DeepEqual(rec.HeldOpen, held) {
		t.Fatalf("held_open = %+v, want %+v", rec.HeldOpen, held)
	}
}
