package assignment

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/storechange"
)

const (
	lifecycleAt = "2026-11-12T08:14:03Z"
	claim1      = "c_00000000000000000000000000000001"
	claim2      = "c_00000000000000000000000000000002"
	otherClaim  = "c_ffffffffffffffffffffffffffffffff"
	secretActor = "hemmelig agent"
	secretWhy   = "hemmelig grunn"
)

// lifecycleStore has ASSIGNMENT-1..n and deterministic claims c_<n as 32 hex>.
func lifecycleStore(t *testing.T, n int) (Store, string) {
	t.Helper()
	s, dir := testStore(t)
	var mu sync.Mutex
	next := 0
	s.claim = func() (string, error) {
		mu.Lock()
		defer mu.Unlock()
		next++
		return fmt.Sprintf("c_%032x", next), nil
	}
	for i := 1; i <= n; i++ {
		mustAdd(t, s, fmt.Sprintf("T%d", i))
	}
	return s, dir
}

func recordPath(dir, id string) string { return filepath.Join(dir, ".lifecycle", id+".json") }

func fileHash(t *testing.T, path string) string {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(contents))
}

func mustTake(t *testing.T, s Store, id string, revision int, actor string) Lifecycle {
	t.Helper()
	l, err := s.Take(id, revision, actor)
	if err != nil {
		t.Fatalf("take %s: %v", id, err)
	}
	return l
}

func mustLifecycle(t *testing.T, s Store, id string) Lifecycle {
	t.Helper()
	l, err := s.Lifecycle(id)
	if err != nil {
		t.Fatalf("lifecycle %s: %v", id, err)
	}
	return l
}

func viewIDs(t *testing.T, s Store, view View) []string {
	t.Helper()
	result, err := s.ListAll(Filter{View: view})
	if err != nil {
		t.Fatalf("list %s: %v", view, err)
	}
	ids := []string{}
	for _, item := range result.Items {
		ids = append(ids, item.ID)
	}
	return ids
}

func requireView(t *testing.T, s Store, view View, want ...string) {
	t.Helper()
	if want == nil {
		want = []string{}
	}
	if got := viewIDs(t, s, view); !reflect.DeepEqual(got, want) {
		t.Fatalf("view %s = %v, want %v", view, got, want)
	}
}

func requireConflict(t *testing.T, err error, detail string) {
	t.Helper()
	if e := requireClass(t, err, ClassConflict); detail != "" && e.Detail != detail {
		t.Fatalf("detail %q, want %q", e.Detail, detail)
	}
}

func readRecordBytes(t *testing.T, dir, id string) string {
	t.Helper()
	contents, err := os.ReadFile(recordPath(dir, id))
	if err != nil {
		t.Fatal(err)
	}
	return string(contents)
}

func TestNewAssignmentIsAvailableAtRevisionZero(t *testing.T) {
	s, dir := lifecycleStore(t, 3)
	l := mustLifecycle(t, s, "ASSIGNMENT-2")
	want := Lifecycle{State: StateAvailable, Revision: 0, Events: []Event{}}
	if !reflect.DeepEqual(l, want) {
		t.Fatalf("lifecycle %+v", l)
	}
	requireView(t, s, ViewAvailable, "ASSIGNMENT-1", "ASSIGNMENT-2", "ASSIGNMENT-3")
	requireView(t, s, ViewTaken)
	requireView(t, s, ViewArchive)
	requireView(t, s, ViewAll, "ASSIGNMENT-1", "ASSIGNMENT-2", "ASSIGNMENT-3")
	requireAbsent(t, filepath.Join(dir, ".lifecycle"))
	_, err := s.Lifecycle("ASSIGNMENT-4")
	requireClass(t, err, ClassNotFound)
	_, err = s.Lifecycle("ASSIGNMENT-01")
	requireClass(t, err, ClassInvalidArguments)
}

func TestTakeDoneJourneyArchivesWithoutOtherEffects(t *testing.T) {
	s, dir := lifecycleStore(t, 3)
	original := fileHash(t, filepath.Join(dir, "ASSIGNMENT-2.json"))
	taken := mustTake(t, s, "ASSIGNMENT-2", 0, "a")
	wantHolder := &Holder{Actor: "a", Claim: claim1, TakenAt: lifecycleAt}
	if taken.State != StateTaken || taken.Revision != 1 || !reflect.DeepEqual(taken.Holder, wantHolder) || taken.Done != nil ||
		!reflect.DeepEqual(taken.Events, []Event{{Seq: 1, At: lifecycleAt, Kind: EventTaken, Actor: "a", Claim: claim1}}) {
		t.Fatalf("take %+v", taken)
	}
	if shown := mustLifecycle(t, s, "ASSIGNMENT-2"); !reflect.DeepEqual(shown, taken) {
		t.Fatalf("show %+v", shown)
	}
	requireView(t, s, ViewAvailable, "ASSIGNMENT-1", "ASSIGNMENT-3")
	requireView(t, s, ViewTaken, "ASSIGNMENT-2")

	before := snapshotTree(t, filepath.Dir(dir))
	finished := fixedNow.Add(time.Hour)
	s.now = func() time.Time { return finished }
	done, err := s.Done("ASSIGNMENT-2", claim1)
	if err != nil {
		t.Fatal(err)
	}
	if done.State != StateDone || done.Revision != 2 || done.Holder != nil || !reflect.DeepEqual(done.Done, &DoneBy{Actor: "a", At: finished.UTC().Format(time.RFC3339)}) {
		t.Fatalf("done %+v", done)
	}
	requireView(t, s, ViewAvailable, "ASSIGNMENT-1", "ASSIGNMENT-3")
	requireView(t, s, ViewTaken)
	requireView(t, s, ViewArchive, "ASSIGNMENT-2")
	requireView(t, s, ViewAll, "ASSIGNMENT-1", "ASSIGNMENT-2", "ASSIGNMENT-3")
	result, err := s.ListAll(Filter{View: ViewArchive})
	if err != nil {
		t.Fatal(err)
	}
	item := result.Items[0]
	if item.State != StateDone || item.Revision != 2 || item.UpdatedAt != finished.UTC().Format(time.RFC3339) || item.DoneAt != item.UpdatedAt || item.Actor != "a" || item.TakenAt != lifecycleAt || item.Title != "T2" || result.View != ViewArchive {
		t.Fatalf("archive item %+v", item)
	}
	changed := diffTrees(before, snapshotTree(t, filepath.Dir(dir)))
	if !reflect.DeepEqual(changed, []string{
		filepath.Join("assignments", ".change"),
		filepath.Join("assignments", ".lifecycle", "ASSIGNMENT-2.json"),
		filepath.Join("assignments", "ASSIGNMENT-2.json"),
		filepath.Join("assignments", archiveDir, "ASSIGNMENT-2.json"),
	}) {
		t.Fatalf("done changed %v", changed)
	}
	if got := fileHash(t, filepath.Join(dir, archiveDir, "ASSIGNMENT-2.json")); got != original {
		t.Fatal("original changed")
	}
}

func TestOriginalNeverChangesAcrossLifecycle(t *testing.T) {
	s, dir := lifecycleStore(t, 2)
	path := filepath.Join(dir, "ASSIGNMENT-2.json")
	original := fileHash(t, path)
	info, _ := os.Stat(path)
	mustTake(t, s, "ASSIGNMENT-2", 0, "a")
	if _, err := s.Release("ASSIGNMENT-2", claim1); err != nil {
		t.Fatal(err)
	}
	mustTake(t, s, "ASSIGNMENT-2", 2, "b")
	if _, err := s.Done("ASSIGNMENT-2", claim2); err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(dir, archiveDir, filepath.Base(path))
	after, _ := os.Stat(path)
	if fileHash(t, path) != original || !after.ModTime().Equal(info.ModTime()) || !os.SameFile(info, after) {
		t.Fatal("original file was rewritten")
	}
}

func TestReleaseReturnsToAvailableAndMovesRevision(t *testing.T) {
	s, _ := lifecycleStore(t, 2)
	mustTake(t, s, "ASSIGNMENT-2", 0, "a")
	released, err := s.Release("ASSIGNMENT-2", claim1)
	if err != nil {
		t.Fatal(err)
	}
	if released.State != StateAvailable || released.Revision != 2 || released.Holder != nil ||
		!reflect.DeepEqual(released.Events[1], Event{Seq: 2, At: lifecycleAt, Kind: EventReleased, Actor: "a", Claim: claim1}) {
		t.Fatalf("release %+v", released)
	}
	requireView(t, s, ViewAvailable, "ASSIGNMENT-1", "ASSIGNMENT-2")
	_, err = s.Take("ASSIGNMENT-2", 1, "b")
	requireConflict(t, err, "stale revision 1, current 2")
	if l := mustTake(t, s, "ASSIGNMENT-2", 2, "b"); l.Revision != 3 || l.Holder.Claim == claim1 {
		t.Fatalf("retake %+v", l)
	}
}

func TestWrongClaimAndTerminalDoneAreConflictsWithoutWrite(t *testing.T) {
	s, dir := lifecycleStore(t, 1)
	mustTake(t, s, "ASSIGNMENT-1", 0, "a")
	before := readRecordBytes(t, dir, "ASSIGNMENT-1")
	_, err := s.Done("ASSIGNMENT-1", otherClaim)
	requireConflict(t, err, "claim does not hold ASSIGNMENT-1")
	_, err = s.Release("ASSIGNMENT-1", otherClaim)
	requireConflict(t, err, "claim does not hold ASSIGNMENT-1")
	_, err = s.Take("ASSIGNMENT-1", 1, "b")
	requireConflict(t, err, "ASSIGNMENT-1 is taken")
	if readRecordBytes(t, dir, "ASSIGNMENT-1") != before {
		t.Fatal("record changed")
	}

	if _, err := s.Done("ASSIGNMENT-1", claim1); err != nil {
		t.Fatal(err)
	}
	before = readRecordBytes(t, dir, "ASSIGNMENT-1")
	_, err = s.Take("ASSIGNMENT-1", 2, "b")
	requireConflict(t, err, "ASSIGNMENT-1 is done")
	_, err = s.Release("ASSIGNMENT-1", claim1)
	requireConflict(t, err, "ASSIGNMENT-1 is done")
	_, err = s.Revoke("ASSIGNMENT-1", 2, "human", "gone")
	requireConflict(t, err, "ASSIGNMENT-1 is done")
	_, err = s.Done("ASSIGNMENT-1", otherClaim)
	requireConflict(t, err, "ASSIGNMENT-1 is done")
	if readRecordBytes(t, dir, "ASSIGNMENT-1") != before {
		t.Fatal("record changed after done")
	}

	s2, _ := lifecycleStore(t, 1)
	_, err = s2.Release("ASSIGNMENT-1", claim1)
	requireConflict(t, err, "claim does not hold ASSIGNMENT-1")
	_, err = s2.Done("ASSIGNMENT-1", claim1)
	requireConflict(t, err, "claim does not hold ASSIGNMENT-1")
	_, err = s2.Revoke("ASSIGNMENT-1", 0, "human", "gone")
	requireConflict(t, err, "ASSIGNMENT-1 is not taken")
}

func TestConcurrentTakesHaveExactlyOneWinner(t *testing.T) {
	s, dir := lifecycleStore(t, 1)
	const takers = 16
	var wg sync.WaitGroup
	results := make(chan error, takers)
	for i := 0; i < takers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := s.Take("ASSIGNMENT-1", 0, fmt.Sprintf("agent-%d", i))
			results <- err
		}(i)
	}
	wg.Wait()
	close(results)
	won := 0
	for err := range results {
		if err == nil {
			won++
			continue
		}
		requireConflict(t, err, "")
	}
	if won != 1 {
		t.Fatalf("%d winners", won)
	}
	var rec struct{ Events []json.RawMessage }
	if err := json.Unmarshal([]byte(readRecordBytes(t, dir, "ASSIGNMENT-1")), &rec); err != nil || len(rec.Events) != 1 {
		t.Fatalf("record events %d %v", len(rec.Events), err)
	}
}

func TestAddDuringTakesKeepsNumberingAndRecords(t *testing.T) {
	s, _ := lifecycleStore(t, 1)
	var wg sync.WaitGroup
	takes := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func(i int) {
			defer wg.Done()
			if _, err := s.Add(fmt.Sprintf("N%d", i), "x", []string{"ply"}, nil); err != nil {
				t.Error(err)
			}
		}(i)
		go func(i int) {
			defer wg.Done()
			_, err := s.Take("ASSIGNMENT-1", 0, fmt.Sprintf("agent-%d", i))
			takes <- err
		}(i)
	}
	wg.Wait()
	close(takes)
	won := 0
	for err := range takes {
		if err == nil {
			won++
		}
	}
	if won != 1 {
		t.Fatalf("%d winners", won)
	}
	result, err := s.ListAll(Filter{View: ViewAll})
	if err != nil || len(result.Invalid) != 0 || len(result.Items) != 9 {
		t.Fatalf("list %+v %v", result, err)
	}
	for i, item := range result.Items {
		if item.ID != fmt.Sprintf("ASSIGNMENT-%d", i+1) {
			t.Fatalf("item %d is %s", i, item.ID)
		}
	}
	requireView(t, s, ViewTaken, "ASSIGNMENT-1")
}

func TestRevokeRecoversAndInvalidatesOldClaim(t *testing.T) {
	s, _ := lifecycleStore(t, 1)
	mustTake(t, s, "ASSIGNMENT-1", 0, "crashed")
	_, err := s.Revoke("ASSIGNMENT-1", 0, "human", "session lost")
	requireConflict(t, err, "stale revision 0, current 1")
	revoked, err := s.Revoke("ASSIGNMENT-1", 1, "human", "session lost")
	if err != nil {
		t.Fatal(err)
	}
	if revoked.State != StateAvailable || revoked.Revision != 2 ||
		!reflect.DeepEqual(revoked.Events[1], Event{Seq: 2, At: lifecycleAt, Kind: EventRevoked, Actor: "human", Reason: "session lost"}) {
		t.Fatalf("revoke %+v", revoked)
	}
	_, err = s.Done("ASSIGNMENT-1", claim1)
	requireConflict(t, err, "claim does not hold ASSIGNMENT-1")
	mustTake(t, s, "ASSIGNMENT-1", 2, "fresh")
	_, err = s.Done("ASSIGNMENT-1", claim1)
	requireConflict(t, err, "claim does not hold ASSIGNMENT-1")
	_, err = s.Release("ASSIGNMENT-1", claim1)
	requireConflict(t, err, "claim does not hold ASSIGNMENT-1")
	if l := mustLifecycle(t, s, "ASSIGNMENT-1"); l.Holder == nil || l.Holder.Actor != "fresh" || l.Holder.Claim != claim2 {
		t.Fatalf("holder %+v", l.Holder)
	}
}

func TestRetriedDoneAndReleaseAreIdempotent(t *testing.T) {
	s, dir := lifecycleStore(t, 2)
	mustTake(t, s, "ASSIGNMENT-1", 0, "a")
	first, err := s.Done("ASSIGNMENT-1", claim1)
	if err != nil {
		t.Fatal(err)
	}
	before := readRecordBytes(t, dir, "ASSIGNMENT-1")
	again, err := s.Done("ASSIGNMENT-1", claim1)
	if err != nil || !reflect.DeepEqual(again, first) || readRecordBytes(t, dir, "ASSIGNMENT-1") != before {
		t.Fatalf("repeat done %+v %v", again, err)
	}

	mustTake(t, s, "ASSIGNMENT-2", 0, "b")
	released, err := s.Release("ASSIGNMENT-2", claim2)
	if err != nil {
		t.Fatal(err)
	}
	before = readRecordBytes(t, dir, "ASSIGNMENT-2")
	again, err = s.Release("ASSIGNMENT-2", claim2)
	if err != nil || !reflect.DeepEqual(again, released) || readRecordBytes(t, dir, "ASSIGNMENT-2") != before {
		t.Fatalf("repeat release %+v %v", again, err)
	}
	mustTake(t, s, "ASSIGNMENT-2", 2, "c")
	_, err = s.Release("ASSIGNMENT-2", claim2)
	requireConflict(t, err, "claim does not hold ASSIGNMENT-2")
}

func TestTakeRefusedAtEventLimit(t *testing.T) {
	s, dir := lifecycleStore(t, 1)
	revision := 0
	for revision+2 <= maxEvents {
		l := mustTake(t, s, "ASSIGNMENT-1", revision, "a")
		l, err := s.Release("ASSIGNMENT-1", l.Holder.Claim)
		if err != nil {
			t.Fatal(err)
		}
		revision = l.Revision
	}
	if revision != maxEvents {
		t.Fatalf("revision %d", revision)
	}
	_, err := s.Take("ASSIGNMENT-1", revision, "a")
	requireConflict(t, err, "lifecycle event limit reached")

	writeRaw(t, filepath.Join(dir, ".lifecycle"), "ASSIGNMENT-1.json", recordJSON("ASSIGNMENT-1", cycleEvents(31, true)...))
	if l := mustLifecycle(t, s, "ASSIGNMENT-1"); l.Revision != 63 || l.State != StateTaken {
		t.Fatalf("63 %+v", l)
	}
	writeRaw(t, filepath.Join(dir, ".lifecycle"), "ASSIGNMENT-1.json", recordJSON("ASSIGNMENT-1", cycleEvents(31, false)[:62]...))
	if l := mustLifecycle(t, s, "ASSIGNMENT-1"); l.Revision != 62 {
		t.Fatalf("62 %+v", l)
	}
	l := mustTake(t, s, "ASSIGNMENT-1", 62, "a")
	if l.Revision != 63 {
		t.Fatalf("take at 62 %+v", l)
	}
	if l, err := s.Done("ASSIGNMENT-1", l.Holder.Claim); err != nil || l.Revision != 64 {
		t.Fatalf("done at 63 %+v %v", l, err)
	}
}

func TestTransitionsRejectInvalidArgumentsWithoutEffect(t *testing.T) {
	s, dir := lifecycleStore(t, 1)
	for name, call := range map[string]func() error{
		"take bad id":          func() error { _, err := s.Take("ASSIGNMENT-01", 0, "a"); return err },
		"take negative":        func() error { _, err := s.Take("ASSIGNMENT-1", -1, "a"); return err },
		"take blank actor":     func() error { _, err := s.Take("ASSIGNMENT-1", 0, " "); return err },
		"take two-line actor":  func() error { _, err := s.Take("ASSIGNMENT-1", 0, "a\nb"); return err },
		"take control actor":   func() error { _, err := s.Take("ASSIGNMENT-1", 0, "a\tb"); return err },
		"take long actor":      func() error { _, err := s.Take("ASSIGNMENT-1", 0, strings.Repeat("ø", 101)); return err },
		"release bad claim":    func() error { _, err := s.Release("ASSIGNMENT-1", "c_ABC"); return err },
		"done bad claim":       func() error { _, err := s.Done("ASSIGNMENT-1", claim1+"0"); return err },
		"revoke blank reason":  func() error { _, err := s.Revoke("ASSIGNMENT-1", 0, "h", " "); return err },
		"revoke long reason":   func() error { _, err := s.Revoke("ASSIGNMENT-1", 0, "h", strings.Repeat("r", 201)); return err },
		"revoke bad actor":     func() error { _, err := s.Revoke("ASSIGNMENT-1", 0, "", "r"); return err },
		"revoke negative":      func() error { _, err := s.Revoke("ASSIGNMENT-1", -1, "h", "r"); return err },
		"revoke two-line why":  func() error { _, err := s.Revoke("ASSIGNMENT-1", 0, "h", "a\nb"); return err },
		"relative store take":  func() error { _, err := Open("assignments").Take("ASSIGNMENT-1", 0, "a"); return err },
		"relative store done":  func() error { _, err := Open("assignments").Done("ASSIGNMENT-1", claim1); return err },
		"invalid view":         func() error { _, err := s.ListAll(Filter{View: View("open")}); return err },
		"invalid lifecycle id": func() error { _, err := s.Lifecycle("x"); return err },
	} {
		t.Run(name, func(t *testing.T) {
			requireClass(t, call(), ClassInvalidArguments)
			requireAbsent(t, filepath.Join(dir, ".lifecycle"))
		})
	}
	if l := mustTake(t, s, "ASSIGNMENT-1", 0, strings.Repeat("ø", 100)); l.Revision != 1 {
		t.Fatalf("100-rune actor %+v", l)
	}
	_, err := s.Take("ASSIGNMENT-2", 0, "a")
	requireClass(t, err, ClassNotFound)
	empty, _ := testStore(t)
	_, err = empty.Take("ASSIGNMENT-1", 0, "a")
	requireClass(t, err, ClassNotFound)
	requireAbsent(t, empty.dir)
}

func TestReplaceFailureOutcomes(t *testing.T) {
	t.Run("before rename has no effect", func(t *testing.T) {
		s, dir := lifecycleStore(t, 1)
		failing := s
		failing.replace = func(string, []byte, fs.FileMode) error {
			return &atomicfile.Error{Op: "sync", Path: dir, Err: &fs.PathError{Op: "sync", Path: dir, Err: fs.ErrPermission}}
		}
		_, err := failing.Take("ASSIGNMENT-1", 0, secretActor)
		if e := requireClass(t, err, ClassIOError); strings.Contains(e.Detail, "result unknown") {
			t.Fatalf("detail %q", e.Detail)
		}
		requireNoPath(t, s, err, secretActor, claim1)
		if l := mustLifecycle(t, s, "ASSIGNMENT-1"); l.State != StateAvailable || l.Revision != 0 {
			t.Fatalf("after failed take %+v", l)
		}
	})
	t.Run("rename error is unknown", func(t *testing.T) {
		s, dir := lifecycleStore(t, 1)
		failing := s
		failing.replace = func(string, []byte, fs.FileMode) error {
			return &atomicfile.Error{Op: "replace", Path: dir, Err: &os.LinkError{Op: "rename", Old: dir, New: dir, Err: fs.ErrPermission}}
		}
		_, err := failing.Take("ASSIGNMENT-1", 0, "a")
		if e := requireClass(t, err, ClassIOError); !strings.HasSuffix(e.Detail, "; result unknown, run show") {
			t.Fatalf("detail %q", e.Detail)
		}
		requireNoPath(t, s, err)
	})
	t.Run("directory sync after rename is unknown and visible", func(t *testing.T) {
		s, dir := lifecycleStore(t, 1)
		mustTake(t, s, "ASSIGNMENT-1", 0, "a")
		before, err := storechange.Read(dir)
		if err != nil {
			t.Fatal(err)
		}
		failing := s
		failing.replace = func(path string, contents []byte, mode fs.FileMode) error {
			if err := atomicfile.Replace(path, contents, mode); err != nil {
				t.Fatal(err)
			}
			return &atomicfile.Error{Op: "sync directory", Path: dir, Replaced: true, Err: &fs.PathError{Op: "sync", Path: dir, Err: fs.ErrInvalid}}
		}
		_, err = failing.Done("ASSIGNMENT-1", claim1)
		if e := requireClass(t, err, ClassIOError); !strings.HasSuffix(e.Detail, "; result unknown, run show") {
			t.Fatalf("detail %q", e.Detail)
		}
		requireNoPath(t, s, err, claim1)
		if l := mustLifecycle(t, s, "ASSIGNMENT-1"); l.State != StateDone || l.Revision != 2 {
			t.Fatalf("show after uncertain done %+v", l)
		}
		if after, err := storechange.Read(dir); err != nil || after == before {
			t.Fatalf("marker after the written transition: %q, %v", after, err)
		}
	})
	t.Run("lock failure", func(t *testing.T) {
		s, dir := lifecycleStore(t, 1)
		s.lock = filelock.Options{Fail: func(op string) error {
			if op == "lock" {
				return errors.New("injected")
			}
			return nil
		}}
		_, err := s.Take("ASSIGNMENT-1", 0, "a")
		if e := requireClass(t, err, ClassIOError); e.Detail != "lock assignments" {
			t.Fatalf("detail %q", e.Detail)
		}
		requireAbsent(t, filepath.Join(dir, ".lifecycle"))
	})
	t.Run("claim generator failure", func(t *testing.T) {
		s, dir := lifecycleStore(t, 1)
		s.claim = func() (string, error) { return "", errors.New("no entropy") }
		_, err := s.Take("ASSIGNMENT-1", 0, "a")
		requireClass(t, err, ClassIOError)
		requireAbsent(t, filepath.Join(dir, ".lifecycle"))
	})
}

func TestDefaultClaimsAreRandomHex(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "assignments")
	s := Open(dir)
	mustAdd(t, s, "A")
	mustAdd(t, s, "B")
	a := mustTake(t, s, "ASSIGNMENT-1", 0, "a")
	b := mustTake(t, s, "ASSIGNMENT-2", 0, "b")
	if !claimPattern.MatchString(a.Holder.Claim) || !claimPattern.MatchString(b.Holder.Claim) || a.Holder.Claim == b.Holder.Claim {
		t.Fatalf("claims %q %q", a.Holder.Claim, b.Holder.Claim)
	}
	info, err := os.Lstat(filepath.Join(dir, ".lifecycle"))
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o755 {
		t.Fatalf(".lifecycle %v %v", info, err)
	}
}

// TestHelperHoldLock is not a test: it is the child process of
// TestKilledLockHolderDoesNotBlockTake.
func TestHelperHoldLock(t *testing.T) {
	path := os.Getenv("PLY_ASSIGNMENT_HOLD_LOCK")
	if path == "" {
		t.Skip("helper process only")
	}
	if _, err := filelock.Acquire(path, filelock.Options{}); err != nil {
		fmt.Println("error", err)
		os.Exit(2)
	}
	fmt.Println("locked")
	time.Sleep(time.Minute)
	os.Exit(3)
}

func TestKilledLockHolderDoesNotBlockTake(t *testing.T) {
	s, dir := lifecycleStore(t, 1)
	child := exec.Command(os.Args[0], "-test.run=^TestHelperHoldLock$")
	child.Env = append(os.Environ(), "PLY_ASSIGNMENT_HOLD_LOCK="+filepath.Join(dir, lockName))
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || line != "locked\n" {
		_ = child.Process.Kill()
		t.Fatalf("child said %q %v", line, err)
	}
	result := make(chan error, 1)
	go func() {
		_, err := s.Take("ASSIGNMENT-1", 0, "a")
		result <- err
	}()
	select {
	case err := <-result:
		_ = child.Process.Kill()
		t.Fatalf("take finished while the lock was held: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()
	select {
	case err := <-result:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("take still blocked after the lock holder was killed")
	}
	if l := mustLifecycle(t, s, "ASSIGNMENT-1"); l.State != StateTaken {
		t.Fatalf("after take %+v", l)
	}
}

func event(seq int, kind, actor, extra string) string {
	return fmt.Sprintf(`{"seq":%d,"at":%q,"kind":%q,"actor":%q%s}`, seq, lifecycleAt, kind, actor, extra)
}

func withClaim(claim string) string { return fmt.Sprintf(`,"claim":%q`, claim) }

func recordJSON(id string, events ...string) string {
	return fmt.Sprintf(`{"format":"ply-assignment-lifecycle/v1","id":%q,"events":[%s]}`, id, strings.Join(events, ","))
}

// cycleEvents is n take/release cycles, optionally followed by an open take.
func cycleEvents(n int, open bool) []string {
	var events []string
	for i := 0; i < n; i++ {
		claim := fmt.Sprintf("c_%032x", 1000+i)
		events = append(events, event(len(events)+1, "taken", "a", withClaim(claim)), event(len(events)+2, "released", "a", withClaim(claim)))
	}
	if open {
		events = append(events, event(len(events)+1, "taken", "a", withClaim(claim1)))
	}
	return events
}

func TestLifecycleReaderAcceptsValidHistory(t *testing.T) {
	s, dir := lifecycleStore(t, 1)
	writeRaw(t, filepath.Join(dir, ".lifecycle"), "ASSIGNMENT-1.json", recordJSON("ASSIGNMENT-1",
		event(1, "taken", "a", withClaim(claim1)),
		event(2, "revoked", "human", `,"reason":"gone"`),
		event(3, "taken", "b b", withClaim(claim2)),
		event(4, "done", "b b", withClaim(claim2)),
	))
	l := mustLifecycle(t, s, "ASSIGNMENT-1")
	if l.State != StateDone || l.Revision != 4 || !reflect.DeepEqual(l.Done, &DoneBy{Actor: "b b", At: lifecycleAt}) {
		t.Fatalf("lifecycle %+v", l)
	}
}

func TestInvalidLifecycleFailsClosed(t *testing.T) {
	valid := func(events ...string) string { return recordJSON("ASSIGNMENT-2", events...) }
	take := event(1, "taken", "a", withClaim(claim1))
	type setup func(t *testing.T, dir string)
	put := func(contents string) setup {
		return func(t *testing.T, dir string) {
			writeRaw(t, filepath.Join(dir, ".lifecycle"), "ASSIGNMENT-2.json", contents)
		}
	}
	cases := map[string]struct {
		setup  setup
		file   string
		detail string
		hidden bool
	}{
		"bad JSON":            {put(`{"format":` + secretActor), ".lifecycle/ASSIGNMENT-2.json", "invalid JSON", true},
		"unknown key":         {put(strings.Replace(valid(take), `"id"`, `"task":"x","id"`, 1)), ".lifecycle/ASSIGNMENT-2.json", "unknown field", true},
		"unknown event key":   {put(valid(strings.Replace(take, `"seq"`, `"branch":"x","seq"`, 1))), ".lifecycle/ASSIGNMENT-2.json", "unknown field", true},
		"case-folded key":     {put(strings.Replace(valid(take), `"id"`, `"ID"`, 1)), ".lifecycle/ASSIGNMENT-2.json", "unknown field", true},
		"duplicate key":       {put(strings.Replace(valid(take), `"id":"ASSIGNMENT-2"`, `"id":"ASSIGNMENT-2","id":"ASSIGNMENT-2"`, 1)), ".lifecycle/ASSIGNMENT-2.json", "duplicate field", true},
		"duplicate event key": {put(valid(strings.Replace(take, `"actor":"a"`, `"actor":"a","actor":"b"`, 1))), ".lifecycle/ASSIGNMENT-2.json", "duplicate field", true},
		"trailing data":       {put(valid(take) + "{}"), ".lifecycle/ASSIGNMENT-2.json", "data after JSON value", true},
		"wrong format":        {put(strings.Replace(valid(take), "/v1", "/v2", 1)), ".lifecycle/ASSIGNMENT-2.json", "invalid format", true},
		"wrong id":            {put(recordJSON("ASSIGNMENT-1", take)), ".lifecycle/ASSIGNMENT-2.json", "id does not match file name", true},
		"no events":           {put(valid()), ".lifecycle/ASSIGNMENT-2.json", "invalid events", true},
		"null events":         {put(strings.Replace(valid(take), "["+take+"]", "null", 1)), ".lifecycle/ASSIGNMENT-2.json", "invalid events", true},
		"released first":      {put(valid(event(1, "released", "a", withClaim(claim1)))), ".lifecycle/ASSIGNMENT-2.json", "invalid replay", true},
		"bad seq":             {put(valid(event(2, "taken", "a", withClaim(claim1)))), ".lifecycle/ASSIGNMENT-2.json", "invalid replay", true},
		"other actor done":    {put(valid(take, event(2, "done", "b", withClaim(claim1)))), ".lifecycle/ASSIGNMENT-2.json", "invalid replay", true},
		"other claim release": {put(valid(take, event(2, "released", "a", withClaim(claim2)))), ".lifecycle/ASSIGNMENT-2.json", "invalid replay", true},
		"taken twice":         {put(valid(take, event(2, "taken", "b", withClaim(claim2)))), ".lifecycle/ASSIGNMENT-2.json", "invalid replay", true},
		"reused claim":        {put(valid(take, event(2, "released", "a", withClaim(claim1)), event(3, "taken", "a", withClaim(claim1)))), ".lifecycle/ASSIGNMENT-2.json", "invalid replay", true},
		"event after done":    {put(valid(take, event(2, "done", "a", withClaim(claim1)), event(3, "taken", "b", withClaim(claim2)))), ".lifecycle/ASSIGNMENT-2.json", "invalid replay", true},
		"revoke with claim":   {put(valid(take, event(2, "revoked", "h", withClaim(claim1)+`,"reason":"r"`))), ".lifecycle/ASSIGNMENT-2.json", "invalid event", true},
		"revoke without why":  {put(valid(take, event(2, "revoked", "h", ""))), ".lifecycle/ASSIGNMENT-2.json", "invalid event", true},
		"take without claim":  {put(valid(event(1, "taken", "a", ""))), ".lifecycle/ASSIGNMENT-2.json", "invalid event", true},
		"reason on take":      {put(valid(event(1, "taken", "a", withClaim(claim1)+`,"reason":"r"`))), ".lifecycle/ASSIGNMENT-2.json", "invalid event", true},
		"unknown kind":        {put(valid(event(1, "archived", "a", withClaim(claim1)))), ".lifecycle/ASSIGNMENT-2.json", "invalid event", true},
		"bad claim":           {put(valid(event(1, "taken", "a", withClaim("c_X")))), ".lifecycle/ASSIGNMENT-2.json", "invalid event", true},
		"bad actor":           {put(valid(event(1, "taken", "a\nb", withClaim(claim1)))), ".lifecycle/ASSIGNMENT-2.json", "invalid event", true},
		"local time":          {put(valid(strings.Replace(take, "08:14:03Z", "09:14:03+01:00", 1))), ".lifecycle/ASSIGNMENT-2.json", "invalid event", true},
		"float seq":           {put(valid(strings.Replace(take, `"seq":1`, `"seq":1.0`, 1))), ".lifecycle/ASSIGNMENT-2.json", "invalid JSON", true},
		"time goes backwards": {put(valid(take, strings.Replace(event(2, "done", "a", withClaim(claim1)), "08:14:03Z", "08:14:02Z", 1))), ".lifecycle/ASSIGNMENT-2.json", "invalid replay", true},
		"too many events":     {put(valid(append(cycleEvents(32, false), event(65, "taken", "a", withClaim(claim1)))...)), ".lifecycle/ASSIGNMENT-2.json", "invalid events", true},
		"record is directory": {func(t *testing.T, dir string) {
			if err := os.MkdirAll(recordPath(dir, "ASSIGNMENT-2"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, ".lifecycle/ASSIGNMENT-2.json", "not a regular file", true},
		"symlink": {func(t *testing.T, dir string) {
			writeRaw(t, dir, "target", valid(take))
			if err := os.MkdirAll(filepath.Join(dir, ".lifecycle"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(dir, "target"), recordPath(dir, "ASSIGNMENT-2")); err != nil {
				t.Fatal(err)
			}
		}, ".lifecycle/ASSIGNMENT-2.json", "not a regular file", true},
		"oversized": {put(strings.Replace(valid(take), `"id"`, strings.Repeat(" ", 1<<20)+`"id"`, 1)), ".lifecycle/ASSIGNMENT-2.json", "file too large", true},
		"foreign file": {func(t *testing.T, dir string) {
			writeRaw(t, filepath.Join(dir, ".lifecycle"), "notes.txt", "x")
		}, ".lifecycle/notes.txt", "unexpected entry", false},
		"lifecycle is file": {func(t *testing.T, dir string) {
			writeRaw(t, dir, ".lifecycle", "x")
		}, ".lifecycle", "not a directory", true},
		"lifecycle is symlink": {func(t *testing.T, dir string) {
			real := filepath.Join(filepath.Dir(dir), "real")
			if err := os.MkdirAll(real, 0o755); err != nil {
				t.Fatal(err)
			}
			writeRaw(t, real, "ASSIGNMENT-2.json", valid(take))
			if err := os.Symlink(real, filepath.Join(dir, ".lifecycle")); err != nil {
				t.Fatal(err)
			}
		}, ".lifecycle", "not a directory", true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			s, dir := lifecycleStore(t, 3)
			tc.setup(t, dir)
			before := snapshotTree(t, filepath.Dir(dir))
			result, err := s.ListAll(Filter{View: ViewAll})
			if err != nil {
				t.Fatal(err)
			}
			want := []InvalidFile{{File: tc.file, Error: ClassLifecycleInvalid + ": " + tc.detail}}
			if !reflect.DeepEqual(result.Invalid, want) {
				t.Fatalf("invalid %+v, want %+v", result.Invalid, want)
			}
			if !tc.hidden {
				requireView(t, s, ViewAll, "ASSIGNMENT-1", "ASSIGNMENT-2", "ASSIGNMENT-3")
				return
			}
			for _, view := range []View{ViewAvailable, ViewTaken, ViewArchive, ViewAll} {
				if ids := viewIDs(t, s, view); slices.Contains(ids, "ASSIGNMENT-2") {
					t.Fatalf("view %s = %v shows ASSIGNMENT-2", view, ids)
				}
			}
			calls := map[string]func() error{
				"show":    func() error { _, err := s.Lifecycle("ASSIGNMENT-2"); return err },
				"take":    func() error { _, err := s.Take("ASSIGNMENT-2", 0, "a"); return err },
				"take 1":  func() error { _, err := s.Take("ASSIGNMENT-2", 1, "a"); return err },
				"release": func() error { _, err := s.Release("ASSIGNMENT-2", claim1); return err },
				"revoke":  func() error { _, err := s.Revoke("ASSIGNMENT-2", 1, "h", "r"); return err },
				"done":    func() error { _, err := s.Done("ASSIGNMENT-2", claim1); return err },
			}
			for call, run := range calls {
				err := run()
				if e := requireClass(t, err, ClassLifecycleInvalid); e.Detail != tc.detail {
					t.Fatalf("%s detail %q", call, e.Detail)
				}
				requireNoPath(t, s, err, secretActor)
			}
			if changed := diffTrees(before, snapshotTree(t, filepath.Dir(dir))); len(changed) != 0 {
				t.Fatalf("changed %v", changed)
			}
		})
	}
}

func (s Store) beforeFirstLstat(path string, act func()) Store {
	lstat, acted := s.lstat, false
	s.lstat = func(name string) (fs.FileInfo, error) {
		if name == path && !acted {
			acted = true
			act()
		}
		return lstat(name)
	}
	return s
}

func (s Store) afterFirstLstat(path string, act func()) Store {
	lstat, acted := s.lstat, false
	s.lstat = func(name string) (fs.FileInfo, error) {
		info, err := lstat(name)
		if name == path && !acted {
			acted = true
			act()
		}
		return info, err
	}
	return s
}

func mustRemove(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
}

func TestListLeavesOutAnAssignmentWhoseFileVanishesAfterTheDirectoryWasRead(t *testing.T) {
	s, dir := lifecycleStore(t, 3)
	mustTake(t, s, "ASSIGNMENT-2", 0, "a")
	vanishing := s.beforeFirstLstat(filepath.Join(dir, "ASSIGNMENT-2.json"), func() {
		mustRemove(t, filepath.Join(dir, "ASSIGNMENT-2.json"))
	})
	result, err := vanishing.ListAll(Filter{View: ViewAll})
	if err != nil || len(result.Invalid) != 0 {
		t.Fatalf("list %+v %v", result, err)
	}
	if ids := itemIDs(result); !reflect.DeepEqual(ids, []string{"ASSIGNMENT-1", "ASSIGNMENT-3"}) {
		t.Fatalf("items %v", ids)
	}
}

func TestListNeverShowsADoneAssignmentAsAvailableWhileItIsRemoved(t *testing.T) {
	s, dir := lifecycleStore(t, 2)
	mustTake(t, s, "ASSIGNMENT-1", 0, "a")
	if _, err := s.Done("ASSIGNMENT-1", claim1); err != nil {
		t.Fatal(err)
	}
	removing := s.beforeFirstLstat(recordPath(dir, "ASSIGNMENT-1"), func() {
		mustRemove(t, filepath.Join(dir, archiveDir, "ASSIGNMENT-1.json"), recordPath(dir, "ASSIGNMENT-1"))
	})
	result, err := removing.ListAll(Filter{View: ViewAll})
	if err != nil || len(result.Invalid) != 0 {
		t.Fatalf("list %+v %v", result, err)
	}
	if ids := itemIDs(result); !reflect.DeepEqual(ids, []string{"ASSIGNMENT-2"}) {
		t.Fatalf("items %v", ids)
	}
}

func everyHistory(s Store) map[string]func(Filter) (ViewResult, error) {
	return map[string]func(Filter) (ViewResult, error){"open": s.ListOpen, "all": s.ListAll}
}

func TestListLeavesOutAnAssignmentWhoseRecordIsRemovedWhileItIsOpened(t *testing.T) {
	for _, history := range []string{"open", "all"} {
		t.Run(history, func(t *testing.T) {
			s, dir, clock := retentionStore(t, 2)
			mustDone(t, s, "ASSIGNMENT-1", "a")
			removing := s.afterFirstLstat(recordPath(dir, "ASSIGNMENT-1"), func() {
				if removed, err := s.RemoveDoneBefore(clock.at.Add(time.Second), true, nil); err != nil || removed != 1 {
					t.Fatalf("removed %d %v", removed, err)
				}
			})
			result := mustList(t, everyHistory(removing)[history], Filter{})
			if got := itemIDs(result); !reflect.DeepEqual(got, []string{"ASSIGNMENT-2"}) || len(result.Invalid) != 0 {
				t.Fatalf("items %v, invalid %+v", got, result.Invalid)
			}
		})
	}
}

func TestListReadsARecordReplacedWhileItIsOpened(t *testing.T) {
	for _, history := range []string{"open", "all"} {
		t.Run(history, func(t *testing.T) {
			s, dir := lifecycleStore(t, 0)
			message, err := s.AddMessage("M", "x", []string{"ply"}, nil, "owner", "a")
			if err != nil {
				t.Fatal(err)
			}
			mustTake(t, s, message.ID, 0, "owner")
			marking := s.afterFirstLstat(recordPath(dir, message.ID), func() {
				if _, err := s.MarkRead(message.ID, "owner", true); err != nil {
					t.Fatal(err)
				}
			})
			result := mustList(t, everyHistory(marking)[history], Filter{})
			if len(result.Invalid) != 0 || len(result.Items) != 1 || result.Items[0].ReadAt == nil {
				t.Fatalf("list %+v", result)
			}
		})
	}
}

func TestListReadsAnAssignmentRewrittenWhileItIsOpened(t *testing.T) {
	s, dir := lifecycleStore(t, 0)
	message, err := s.AddMessage("M", "x", []string{"ply"}, nil, "old-name", "a")
	if err != nil {
		t.Fatal(err)
	}
	renaming := s.afterFirstLstat(filepath.Join(dir, message.ID+".json"), func() {
		if changed, err := s.RenameParty("old-name", "new-name"); err != nil || changed != 1 {
			t.Fatalf("renamed %d %v", changed, err)
		}
	})
	result := mustList(t, renaming.ListAll, Filter{})
	if len(result.Invalid) != 0 || len(result.Items) != 1 || result.Items[0].To != "new-name" {
		t.Fatalf("list %+v", result)
	}
}

func TestListStillReportsARecordThatIsNeverTheFileItInspected(t *testing.T) {
	s, dir := lifecycleStore(t, 2)
	mustTake(t, s, "ASSIGNMENT-1", 0, "a")
	mustTake(t, s, "ASSIGNMENT-2", 0, "a")
	lstat := s.lstat
	s.lstat = func(name string) (fs.FileInfo, error) {
		if name == recordPath(dir, "ASSIGNMENT-1") {
			return lstat(recordPath(dir, "ASSIGNMENT-2"))
		}
		return lstat(name)
	}
	result := mustList(t, s.ListAll, Filter{})
	want := []InvalidFile{{File: ".lifecycle/ASSIGNMENT-1.json", Error: ClassLifecycleInvalid + ": not a regular file"}}
	if !reflect.DeepEqual(result.Invalid, want) || !reflect.DeepEqual(itemIDs(result), []string{"ASSIGNMENT-2"}) {
		t.Fatalf("list %+v", result)
	}
}

func TestLifecycleOfAnAssignmentRemovedAfterItsFileWasReadIsNotFound(t *testing.T) {
	s, dir, clock := retentionStore(t, 1)
	mustDone(t, s, "ASSIGNMENT-1", "a")
	removing := s.beforeFirstLstat(recordPath(dir, "ASSIGNMENT-1"), func() {
		if removed, err := s.RemoveDoneBefore(clock.at.Add(time.Second), true, nil); err != nil || removed != 1 {
			t.Fatalf("removed %d %v", removed, err)
		}
	})
	l, err := removing.Lifecycle("ASSIGNMENT-1")
	if e := requireClass(t, err, ClassNotFound); e.Detail != "ASSIGNMENT-1" {
		t.Fatalf("lifecycle %+v, detail %q", l, e.Detail)
	}
	if l, err := s.Lifecycle("ASSIGNMENT-1"); !isNotFound(err) {
		t.Fatalf("lifecycle after removal %+v %v", l, err)
	}
}

func TestListIgnoresARecordWhoseAssignmentIsRemoved(t *testing.T) {
	s, dir := lifecycleStore(t, 2)
	mustTake(t, s, "ASSIGNMENT-2", 0, "a")
	mustRemove(t, filepath.Join(dir, "ASSIGNMENT-2.json"))
	for _, view := range Views {
		result, err := s.ListAll(Filter{View: view})
		if err != nil || len(result.Invalid) != 0 {
			t.Fatalf("list %s %+v %v", view, result, err)
		}
	}
	requireView(t, s, ViewAll, "ASSIGNMENT-1")
}

func itemIDs(result ViewResult) []string {
	ids := []string{}
	for _, item := range result.Items {
		ids = append(ids, item.ID)
	}
	return ids
}

func TestInvalidOriginalHidesItsRecordAndIsReportedOnce(t *testing.T) {
	s, dir := lifecycleStore(t, 2)
	mustTake(t, s, "ASSIGNMENT-2", 0, "a")
	writeRaw(t, dir, "ASSIGNMENT-2.json", "{broken")
	result, err := s.ListAll(Filter{View: ViewAll})
	if err != nil {
		t.Fatal(err)
	}
	want := []InvalidFile{{File: "ASSIGNMENT-2.json", Error: "invalid JSON"}}
	if !reflect.DeepEqual(result.Invalid, want) || len(result.Items) != 1 {
		t.Fatalf("list %+v", result)
	}
	_, err = s.Release("ASSIGNMENT-2", claim1)
	requireClass(t, err, ClassInvalid)
}

func TestOldReaderSeesAllAssignments(t *testing.T) {
	s, _ := lifecycleStore(t, 3)
	mustTake(t, s, "ASSIGNMENT-1", 0, "a")
	mustTake(t, s, "ASSIGNMENT-2", 0, "b")
	if _, err := s.Done("ASSIGNMENT-2", claim2); err != nil {
		t.Fatal(err)
	}
	result, err := s.ListAll(Filter{})
	if err != nil || len(result.Items) != 3 || len(result.Invalid) != 0 {
		t.Fatalf("v1 list %+v %v", result, err)
	}
	if got := mustAdd(t, s, "N"); got.ID != "ASSIGNMENT-4" {
		t.Fatalf("v1 add numbered %s", got.ID)
	}
}

func TestViewItemsCarryStateWithoutClaims(t *testing.T) {
	s, _ := lifecycleStore(t, 3)
	mustTake(t, s, "ASSIGNMENT-1", 0, "a")
	mustTake(t, s, "ASSIGNMENT-2", 0, "b")
	if _, err := s.Done("ASSIGNMENT-2", claim2); err != nil {
		t.Fatal(err)
	}
	result, err := s.ListAll(Filter{View: ViewAll})
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(result)
	if strings.Contains(string(encoded), "c_0") || strings.Contains(string(encoded), `"claim"`) {
		t.Fatalf("claim in list: %s", encoded)
	}
	var shape struct {
		View  string
		Items []map[string]any
	}
	_ = json.Unmarshal(encoded, &shape)
	keys := func(m map[string]any) []string {
		var out []string
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	want := [][]string{
		{"actor", "created_at", "done_at", "from", "id", "read_at", "refs", "repos", "revision", "state", "taken_at", "title", "to", "updated_at"},
		{"actor", "created_at", "done_at", "from", "id", "read_at", "refs", "repos", "revision", "state", "taken_at", "title", "to", "updated_at"},
		{"created_at", "done_at", "from", "id", "read_at", "refs", "repos", "revision", "state", "taken_at", "title", "to", "updated_at"},
	}
	for i, item := range shape.Items {
		if !reflect.DeepEqual(keys(item), want[i]) {
			t.Fatalf("item %d keys %v", i, keys(item))
		}
	}
	if shape.View != "all" {
		t.Fatalf("view %q", shape.View)
	}
}

func TestErrorDetailsNeverCarryActorReasonClaimOrPath(t *testing.T) {
	s, _ := lifecycleStore(t, 2)
	mustTake(t, s, "ASSIGNMENT-1", 0, secretActor)
	var errs []error
	collect := func(_ Lifecycle, err error) { errs = append(errs, err) }
	collect(s.Take("ASSIGNMENT-1", 1, secretActor))
	collect(s.Take("ASSIGNMENT-1", 0, secretActor+"\n"))
	collect(s.Done("ASSIGNMENT-1", otherClaim))
	collect(s.Release("ASSIGNMENT-1", otherClaim))
	collect(s.Release("ASSIGNMENT-1", "c_"+secretActor))
	collect(s.Revoke("ASSIGNMENT-1", 0, secretActor, secretWhy))
	collect(s.Revoke("ASSIGNMENT-1", 1, secretActor, secretWhy+"\n"))
	collect(s.Revoke("ASSIGNMENT-2", 0, secretActor, secretWhy))
	collect(s.Take("ASSIGNMENT-7", 0, secretActor))
	for _, err := range errs {
		if err == nil {
			t.Fatal("expected error")
		}
		requireNoPath(t, s, err, secretActor, secretWhy, otherClaim, claim1, "hemmelig")
	}
}

func TestLifecycleIsolation(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "-f", "{{.ImportPath}}", ".").Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	const module = "github.com/devdimensionlab/plybuild/"
	allowed := map[string]bool{
		module + "internal/assignment":  true,
		module + "internal/atomicfile":  true,
		module + "internal/filelock":    true,
		module + "internal/storechange": true,
	}
	for _, dep := range strings.Fields(string(out)) {
		if strings.HasPrefix(dep, module) && !allowed[dep] {
			t.Errorf("internal/assignment depends on %s", dep)
		}
	}
	if !reflect.DeepEqual(recordFields, map[string]bool{"format": true, "id": true, "events": true, "read_mark": true, "started_agent": true}) {
		t.Fatalf("record keys %v", recordFields)
	}
	wantEvent := map[EventKind][]string{
		EventTaken:    {"actor", "at", "claim", "kind", "seq"},
		EventReleased: {"actor", "at", "claim", "kind", "seq"},
		EventDone:     {"actor", "at", "claim", "kind", "seq"},
		EventRevoked:  {"actor", "at", "kind", "reason", "seq"},
	}
	for kind, fields := range eventFields {
		var got []string
		for field := range fields {
			got = append(got, field)
		}
		sort.Strings(got)
		if !reflect.DeepEqual(got, wantEvent[kind]) {
			t.Fatalf("event %s keys %v", kind, got)
		}
	}
	if len(eventFields) != len(wantEvent) {
		t.Fatalf("event kinds %v", eventFields)
	}

	root := t.TempDir()
	writeRaw(t, root, "sibling.txt", "x")
	dir := filepath.Join(root, "project", "assignments")
	s := Open(dir)
	s.now = func() time.Time { return fixedNow }
	mustAdd(t, s, "T")
	before := snapshotTree(t, root)
	l := mustTake(t, s, "ASSIGNMENT-1", 0, "a")
	if _, err := s.Done("ASSIGNMENT-1", l.Holder.Claim); err != nil {
		t.Fatal(err)
	}
	for _, path := range diffTrees(before, snapshotTree(t, root)) {
		if !strings.HasPrefix(path, filepath.Join("project", "assignments")+string(filepath.Separator)) {
			t.Fatalf("changed outside assignments: %s", path)
		}
	}
}

// snapshotTree maps every path under root to its type, size, mode and modification time.
func snapshotTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		value := fmt.Sprintf("%v %d %d", info.Mode(), info.Size(), info.ModTime().UnixNano())
		if info.Mode().IsRegular() {
			contents, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			value += fmt.Sprintf(" %x", sha256.Sum256(contents))
		}
		if !entry.IsDir() {
			out[rel] = value
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// diffTrees lists non-directory paths created, removed or changed, ignoring the lock file.
func diffTrees(before, after map[string]string) []string {
	changed := []string{}
	for path, value := range after {
		if before[path] != value && filepath.Base(path) != lockName {
			changed = append(changed, path)
		}
	}
	for path := range before {
		if _, ok := after[path]; !ok {
			changed = append(changed, path)
		}
	}
	sort.Strings(changed)
	return changed
}

func TestUnreadableRecordIsReportedAndHidesOnlyItsAssignment(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads files without permission")
	}
	s, dir := lifecycleStore(t, 3)
	mustTake(t, s, "ASSIGNMENT-1", 0, "a")
	mustTake(t, s, "ASSIGNMENT-2", 0, "b")
	if err := os.Chmod(recordPath(dir, "ASSIGNMENT-2"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(recordPath(dir, "ASSIGNMENT-2"), 0o644) })
	result, err := s.ListAll(Filter{View: ViewAll})
	if err != nil {
		t.Fatalf("list failed for one unreadable record: %v", err)
	}
	want := []InvalidFile{{File: ".lifecycle/ASSIGNMENT-2.json", Error: ClassIOError + ": read lifecycle ASSIGNMENT-2: permission denied"}}
	if !reflect.DeepEqual(result.Invalid, want) {
		t.Fatalf("invalid %+v", result.Invalid)
	}
	requireNoPath(t, s, errors.New(result.Invalid[0].Error))
	requireView(t, s, ViewAll, "ASSIGNMENT-1", "ASSIGNMENT-3")
	requireView(t, s, ViewAvailable, "ASSIGNMENT-3")
	requireView(t, s, ViewTaken, "ASSIGNMENT-1")
	_, err = s.Lifecycle("ASSIGNMENT-2")
	requireClass(t, err, ClassIOError)
}

func TestUnreadableLifecycleDirectoryFailsTheList(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads directories without permission")
	}
	s, dir := lifecycleStore(t, 2)
	mustTake(t, s, "ASSIGNMENT-1", 0, "a")
	path := filepath.Join(dir, ".lifecycle")
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
	_, err := s.ListAll(Filter{View: ViewAll})
	if e := requireClass(t, err, ClassIOError); e.Detail != "read lifecycle directory: permission denied" {
		t.Fatalf("detail %q", e.Detail)
	}
	requireNoPath(t, s, err)
}

func TestUnsearchableLifecycleDirectoryFailsTheList(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root searches directories without permission")
	}
	s, dir := lifecycleStore(t, 2)
	mustTake(t, s, "ASSIGNMENT-1", 0, "a")
	path := filepath.Join(dir, ".lifecycle")
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
	result, err := s.ListAll(Filter{View: ViewAll})
	if e := requireClass(t, err, ClassIOError); e.Detail != "search lifecycle directory: permission denied" {
		t.Fatalf("detail %q, result %+v", e.Detail, result)
	}
	requireNoPath(t, s, err)
}

func TestTransitionSyncsAssignmentDirectoryBeforeWritingRecord(t *testing.T) {
	s, dir := lifecycleStore(t, 1)
	var calls []string
	s.syncDir = func(path string) error {
		info, err := os.Lstat(filepath.Join(path, ".lifecycle"))
		calls = append(calls, fmt.Sprintf("sync %s lifecycle-dir=%v", path, err == nil && info.IsDir()))
		return nil
	}
	s.replace = func(path string, contents []byte, mode fs.FileMode) error {
		calls = append(calls, "replace "+filepath.Base(path))
		return atomicfile.Replace(path, contents, mode)
	}
	l := mustTake(t, s, "ASSIGNMENT-1", 0, "a")
	if _, err := s.Done("ASSIGNMENT-1", l.Holder.Claim); err != nil {
		t.Fatal(err)
	}
	sync := "sync " + dir + " lifecycle-dir=true"
	want := []string{sync, "replace ASSIGNMENT-1.json", sync, "replace ASSIGNMENT-1.json",
		"sync " + filepath.Join(dir, archiveDir) + " lifecycle-dir=false", sync}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls %q", calls)
	}

	failing, failingDir := lifecycleStore(t, 1)
	failing.syncDir = func(path string) error { return &fs.PathError{Op: "sync", Path: path, Err: fs.ErrPermission} }
	_, err := failing.Take("ASSIGNMENT-1", 0, "a")
	if e := requireClass(t, err, ClassIOError); e.Detail != "sync assignments directory: permission denied" {
		t.Fatalf("detail %q", e.Detail)
	}
	requireNoPath(t, failing, err)
	requireAbsent(t, recordPath(failingDir, "ASSIGNMENT-1"))
	failing.syncDir = syncDirectory
	if l := mustTake(t, failing, "ASSIGNMENT-1", 0, "a"); l.Revision != 1 {
		t.Fatalf("retry after failed sync %+v", l)
	}
}

func TestListFiltersByRefs(t *testing.T) {
	s, _ := lifecycleStore(t, 1) // ASSIGNMENT-1 without refs
	add := func(title string, refs ...string) {
		t.Helper()
		if _, err := s.Add(title, "x", []string{"ply"}, nil, refs...); err != nil {
			t.Fatal(err)
		}
	}
	add("T2", "ASSIGNMENT-1", "PLAN-352 c3")
	add("T3", "PLAN-352 c3")
	add("T4", "plyapp:ASSIGNMENT-1", "assignment-1")
	if _, err := s.AddMessage("T5", "x", []string{"ply"}, nil, "ply-planner", "plyapp-plan", "ASSIGNMENT-1"); err != nil {
		t.Fatal(err)
	}
	ids := func(view View, refs ...string) []string {
		t.Helper()
		result, err := s.ListAll(Filter{View: view, Refs: refs})
		if err != nil || result.View != view {
			t.Fatalf("list %s %v: %+v %v", view, refs, result, err)
		}
		out := []string{}
		for _, item := range result.Items {
			out = append(out, item.ID)
		}
		return out
	}
	for _, tc := range []struct {
		view View
		refs []string
		want []string
	}{
		{ViewAvailable, nil, []string{"ASSIGNMENT-1", "ASSIGNMENT-2", "ASSIGNMENT-3", "ASSIGNMENT-4", "ASSIGNMENT-5"}},
		// The Assignment that is R itself and everything that refers to it.
		{ViewAvailable, []string{"ASSIGNMENT-1"}, []string{"ASSIGNMENT-1", "ASSIGNMENT-2", "ASSIGNMENT-5"}},
		{ViewAvailable, []string{" ASSIGNMENT-1 "}, []string{"ASSIGNMENT-1", "ASSIGNMENT-2", "ASSIGNMENT-5"}},
		{ViewAvailable, []string{"PLAN-352 c3"}, []string{"ASSIGNMENT-2", "ASSIGNMENT-3"}},
		// Repeated: all must be present.
		{ViewAvailable, []string{"ASSIGNMENT-1", "PLAN-352 c3"}, []string{"ASSIGNMENT-2"}},
		{ViewAvailable, []string{"PLAN-352 c3", "ASSIGNMENT-3"}, []string{"ASSIGNMENT-3"}},
		// A ref is compared exactly: no prefix, case or other Project match.
		{ViewAvailable, []string{"PLAN-352"}, []string{}},
		{ViewAvailable, []string{"plan-352 c3"}, []string{}},
		{ViewAvailable, []string{"plyapp:ASSIGNMENT-1"}, []string{"ASSIGNMENT-4"}},
		{ViewAvailable, []string{"ASSIGNMENT-9"}, []string{}},
		{ViewArchive, []string{"ASSIGNMENT-1"}, []string{}},
	} {
		if got := ids(tc.view, tc.refs...); !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("view %s refs %q = %v, want %v", tc.view, tc.refs, got, tc.want)
		}
	}
	taken := mustTake(t, s, "ASSIGNMENT-2", 0, "a")
	if _, err := s.Done("ASSIGNMENT-2", taken.Holder.Claim); err != nil {
		t.Fatal(err)
	}
	mustTake(t, s, "ASSIGNMENT-5", 0, "b")
	for _, tc := range []struct {
		view View
		want []string
	}{
		{ViewAvailable, []string{"ASSIGNMENT-1"}},
		{ViewTaken, []string{"ASSIGNMENT-5"}},
		{ViewArchive, []string{"ASSIGNMENT-2"}},
		{ViewAll, []string{"ASSIGNMENT-1", "ASSIGNMENT-2", "ASSIGNMENT-5"}},
	} {
		if got := ids(tc.view, "ASSIGNMENT-1"); !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("view %s = %v, want %v", tc.view, got, tc.want)
		}
	}
	result, err := s.ListAll(Filter{View: ViewArchive, Refs: []string{"ASSIGNMENT-1"}})
	if err != nil || !reflect.DeepEqual(result.Items[0].Refs, []string{"ASSIGNMENT-1", "PLAN-352 c3"}) || result.Items[0].State != StateDone {
		t.Fatalf("archive item %+v %v", result, err)
	}
	for _, ref := range []string{"", " ", "a\nb", strings.Repeat("a", 201)} {
		_, err := s.ListAll(Filter{View: ViewAll, Refs: []string{ref}})
		requireClass(t, err, ClassInvalidArguments)
	}
}

func TestListWithRefsStillReportsInvalidFiles(t *testing.T) {
	s, dir := lifecycleStore(t, 1)
	writeRaw(t, dir, "ASSIGNMENT-2.json", "{broken")
	result, err := s.ListAll(Filter{View: ViewAll, Refs: []string{"PLAN-1"}})
	if err != nil || len(result.Items) != 0 || result.Items == nil || !reflect.DeepEqual(result.Invalid, []InvalidFile{{File: "ASSIGNMENT-2.json", Error: "invalid JSON"}}) {
		t.Fatalf("list %+v %v", result, err)
	}
}

// The session whose label holds an Assignment marks it done without the
// claim; no other session can, and a repeat writes nothing.
func TestTheHolderMarksDoneWithoutTheClaim(t *testing.T) {
	s, dir := lifecycleStore(t, 2)
	_, err := s.DoneByHolder("ASSIGNMENT-1", "claude:s1")
	requireConflict(t, err, "this session does not hold ASSIGNMENT-1")
	mustTake(t, s, "ASSIGNMENT-1", 0, "claude:s1")
	before := readRecordBytes(t, dir, "ASSIGNMENT-1")
	_, err = s.DoneByHolder("ASSIGNMENT-1", "claude:s2")
	requireConflict(t, err, "this session does not hold ASSIGNMENT-1")
	if readRecordBytes(t, dir, "ASSIGNMENT-1") != before {
		t.Fatal("a refused done wrote the record")
	}

	done, err := s.DoneByHolder("ASSIGNMENT-1", "claude:s1")
	if err != nil || done.State != StateDone || done.Done.Actor != "claude:s1" || done.Revision != 2 {
		t.Fatalf("done %+v %v", done, err)
	}
	if last := done.Events[1]; last.Kind != EventDone || last.Claim != claim1 || last.Actor != "claude:s1" {
		t.Fatalf("event %+v", last)
	}
	requireView(t, s, ViewArchive, "ASSIGNMENT-1")

	before = readRecordBytes(t, dir, "ASSIGNMENT-1")
	again, err := s.DoneByHolder("ASSIGNMENT-1", "claude:s1")
	if err != nil || !reflect.DeepEqual(again, done) || readRecordBytes(t, dir, "ASSIGNMENT-1") != before {
		t.Fatalf("repeat done %+v %v", again, err)
	}
	_, err = s.DoneByHolder("ASSIGNMENT-1", "claude:s2")
	requireConflict(t, err, "ASSIGNMENT-1 is done")

	_, err = s.DoneByHolder("ASSIGNMENT-2", "two\nlines")
	requireClass(t, err, ClassInvalidArguments)
	_, err = s.DoneByHolder("nope", "claude:s1")
	requireClass(t, err, ClassInvalidArguments)
}

// HeldBy gives the Assignments one actor holds now, by number, as the taken
// view does: not one it gave back or finished, not one held by another
// actor, and not one whose lifecycle or file cannot be read.
func TestHeldByGivesTheAssignmentsAnActorHolds(t *testing.T) {
	s, dir := lifecycleStore(t, 12)
	for _, id := range []string{"ASSIGNMENT-2", "ASSIGNMENT-10", "ASSIGNMENT-3", "ASSIGNMENT-4", "ASSIGNMENT-5", "ASSIGNMENT-6"} {
		mustTake(t, s, id, 0, "claude:a")
	}
	mustTake(t, s, "ASSIGNMENT-7", 0, "claude:b")
	if _, err := s.Done("ASSIGNMENT-3", claim(t, s, "ASSIGNMENT-3")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Release("ASSIGNMENT-4", claim(t, s, "ASSIGNMENT-4")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(recordPath(dir, "ASSIGNMENT-5"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "ASSIGNMENT-6.json")); err != nil {
		t.Fatal(err)
	}
	held, err := s.HeldBy("claude:a")
	if err != nil || !reflect.DeepEqual(held, []string{"ASSIGNMENT-2", "ASSIGNMENT-10"}) {
		t.Fatalf("held = %v, %v", held, err)
	}
	if held, err := s.HeldBy("claude:c"); err != nil || len(held) != 0 {
		t.Fatalf("no holder = %v, %v", held, err)
	}
	if held, err := Open(filepath.Join(t.TempDir(), "none")).HeldBy("claude:a"); err != nil || len(held) != 0 {
		t.Fatalf("no store = %v, %v", held, err)
	}
}

func claim(t *testing.T, s Store, id string) string {
	t.Helper()
	return mustLifecycle(t, s, id).Holder.Claim
}

func mustDone(t *testing.T, s Store, id, actor string) {
	t.Helper()
	l := mustLifecycle(t, s, id)
	taken := mustTake(t, s, id, l.Revision, actor)
	if _, err := s.Done(id, taken.Holder.Claim); err != nil {
		t.Fatalf("done %s: %v", id, err)
	}
}

func mustList(t *testing.T, list func(Filter) (ViewResult, error), filter Filter) ViewResult {
	t.Helper()
	result, err := list(filter)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func deliveryLogPath(dir, id string) string { return filepath.Join(dir, ".delivery", id+".json") }

func TestRetiringAMessageFinishesAnInterruptedArchiveMove(t *testing.T) {
	s, dir := lifecycleStore(t, 0)
	msg, err := s.AddMessage("T", "body", []string{"repo"}, nil, "delegate", "owner")
	if err != nil {
		t.Fatal(err)
	}
	retire := func() (int, error) {
		return s.RetireMessages(func(ViewItem) State { return StateDone }, true)
	}
	writeRaw(t, dir, archiveDir, "occupied")
	if _, err := retire(); err == nil {
		t.Fatal("retirement succeeded with a blocked archive")
	}
	before := mustLifecycle(t, s, msg.ID)
	if before.Done == nil || before.Done.Actor != AgentCloseActor {
		t.Fatalf("interrupted retirement: %+v", before)
	}
	if err := os.Rename(filepath.Join(dir, archiveDir), filepath.Join(dir, "aside")); err != nil {
		t.Fatal(err)
	}
	if count, err := retire(); count != 1 || err != nil {
		t.Fatalf("finish archive move: %d, %v", count, err)
	}
	requireAbsent(t, s.path(msg.ID))
	if _, err := s.Read(msg.ID); err != nil {
		t.Fatal(err)
	}
	if after := mustLifecycle(t, s, msg.ID); !reflect.DeepEqual(before, after) {
		t.Fatalf("archive retry changed lifecycle: %+v", after)
	}
	if count, err := retire(); count != 0 || err != nil {
		t.Fatalf("repeat retirement: %d, %v", count, err)
	}
}

func TestDoneRetryFinishesAnInterruptedArchiveMove(t *testing.T) {
	s, dir := lifecycleStore(t, 1)
	const id = "ASSIGNMENT-1"
	taken := mustTake(t, s, id, 0, "worker")
	writeRaw(t, dir, archiveDir, "occupied")
	_, err := s.Done(id, taken.Holder.Claim)
	if e := requireClass(t, err, ClassIOError); !strings.HasSuffix(e.Detail, uncertainSuffix) {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, archiveDir), filepath.Join(dir, "aside")); err != nil {
		t.Fatal(err)
	}
	retried, err := s.DoneByHolder(id, "worker")
	if err != nil || retried.State != StateDone || retried.Revision != 2 {
		t.Fatalf("repeated done: %+v, %v", retried, err)
	}
	requireAbsent(t, s.path(id))
	if _, err := os.Stat(filepath.Join(dir, archiveDir, id+fileSuffix)); err != nil {
		t.Fatal(err)
	}
}

func TestOpenViewsSkipEveryFileOfCompletedAssignments(t *testing.T) {
	s, _ := lifecycleStore(t, 2)
	done, err := s.AddMessage("Message", "Body", []string{"ply"}, nil, "owner", "planner", "mobile")
	if err != nil {
		t.Fatal(err)
	}
	mustTake(t, s, "ASSIGNMENT-1", 0, "worker")
	mustDone(t, s, done.ID, "worker")
	for _, view := range []View{ViewAvailable, ViewTaken} {
		reader := s
		reader.lstat = func(path string) (fs.FileInfo, error) {
			if filepath.Base(path) == done.ID+fileSuffix {
				t.Fatalf("%s inspected %s", view, path)
			}
			return os.Lstat(path)
		}
		result := mustList(t, reader.ListOpen, Filter{View: view})
		if len(result.Items) != 1 || result.Items[0].State == StateDone {
			t.Fatalf("%s: %+v", view, result)
		}
	}
	for _, view := range []View{ViewAll, ViewArchive} {
		result := mustList(t, s.ListAll, Filter{View: view, Refs: []string{"mobile"}})
		if got := itemIDs(result); !slices.Equal(got, []string{done.ID}) {
			t.Fatalf("%s by ref: %v", view, got)
		}
	}
}

func TestHistoryListsShowAssignmentInBothDirectoriesOnce(t *testing.T) {
	const id = "ASSIGNMENT-1"
	s, dir := lifecycleStore(t, 1)
	mustDone(t, s, id, "worker")
	if err := os.CopyFS(dir, os.DirFS(filepath.Join(dir, archiveDir))); err != nil {
		t.Fatal(err)
	}
	for _, view := range []View{ViewAll, ViewArchive} {
		t.Run(string(view), func(t *testing.T) {
			result := mustList(t, s.ListAll, Filter{View: view})
			if !slices.Equal(itemIDs(result), []string{id}) || len(result.Invalid) != 0 {
				t.Fatalf("items %v, invalid %v", itemIDs(result), result.Invalid)
			}
		})
	}
}

func TestListOpenReadsNoDoneAssignment(t *testing.T) {
	s, dir := lifecycleStore(t, 3)
	mustTake(t, s, "ASSIGNMENT-1", 0, "a")
	mustDone(t, s, "ASSIGNMENT-2", "b")
	writeRaw(t, filepath.Join(dir, archiveDir), "ASSIGNMENT-2.json", "{broken")
	for view, want := range map[View][]string{
		"":            {"ASSIGNMENT-1", "ASSIGNMENT-3"},
		ViewAll:       {"ASSIGNMENT-1", "ASSIGNMENT-3"},
		ViewAvailable: {"ASSIGNMENT-3"},
		ViewTaken:     {"ASSIGNMENT-1"},
		ViewArchive:   {},
	} {
		result := mustList(t, s.ListOpen, Filter{View: view})
		if got := itemIDs(result); !reflect.DeepEqual(got, want) || len(result.Invalid) != 0 {
			t.Fatalf("open %q = %v, invalid %+v, want %v", view, got, result.Invalid, want)
		}
	}
	all := mustList(t, s.ListAll, Filter{})
	if !reflect.DeepEqual(all.Invalid, []InvalidFile{{File: "archive/ASSIGNMENT-2.json", Error: "invalid JSON"}}) {
		t.Fatalf("all invalid %+v", all.Invalid)
	}
}

func TestListReadsNoRecordOfAnAssignmentTheFilterLeavesOut(t *testing.T) {
	s, dir := lifecycleStore(t, 0)
	message := func(to, from string, refs ...string) string {
		a, err := s.AddMessage("T", "x", []string{"ply"}, nil, to, from, refs...)
		if err != nil {
			t.Fatal(err)
		}
		return a.ID
	}
	toB := message("b", "a", "PLAN-1")
	toC := message("c", "a", "PLAN-2")
	fromD := message("b", "d", "PLAN-2")
	plain := mustAdd(t, s, "plain").ID
	for _, id := range []string{toB, toC, fromD, plain} {
		mustTake(t, s, id, 0, "holder")
	}
	for name, tc := range map[string]struct {
		filter  Filter
		want    string
		leftOut []string
	}{
		"to":  {Filter{To: "c"}, toC, []string{toB, fromD, plain}},
		"ref": {Filter{Refs: []string{"PLAN-1"}}, toB, []string{toC, fromD, plain}},
		"all": {Filter{To: "b", From: "a", Refs: []string{"PLAN-1", toB}}, toB, []string{toC, fromD, plain}},
	} {
		t.Run(name, func(t *testing.T) {
			for _, id := range tc.leftOut {
				intact := readRecordBytes(t, dir, id)
				writeRaw(t, filepath.Join(dir, ".lifecycle"), id+".json", "{broken")
				t.Cleanup(func() { writeRaw(t, filepath.Join(dir, ".lifecycle"), id+".json", intact) })
			}
			result := mustList(t, s.ListAll, tc.filter)
			if got := itemIDs(result); !reflect.DeepEqual(got, []string{tc.want}) || len(result.Invalid) != 0 {
				t.Fatalf("all = %v, invalid %+v, want %s", got, result.Invalid, tc.want)
			}
		})
	}
}

func TestOpenAndAllGiveTheSameOpenItemsOfAReadableStore(t *testing.T) {
	s, _ := lifecycleStore(t, 4)
	if _, err := s.AddMessage("M", "x", []string{"ply"}, nil, "owner", "a", "PLAN-1"); err != nil {
		t.Fatal(err)
	}
	mustTake(t, s, "ASSIGNMENT-1", 0, "a")
	mustDone(t, s, "ASSIGNMENT-2", "b")
	mustDone(t, s, "ASSIGNMENT-5", "owner")
	if _, err := s.MarkRead("ASSIGNMENT-5", "owner", true); err != nil {
		t.Fatal(err)
	}
	for _, view := range []View{ViewAvailable, ViewTaken} {
		filter := Filter{View: view}
		all := mustList(t, s.ListAll, filter)
		if open := mustList(t, s.ListOpen, filter); !reflect.DeepEqual(all, open) {
			t.Fatalf("%s: all %+v, open %+v", view, all, open)
		}
	}
	if got := itemIDs(mustList(t, s.ListOpen, Filter{})); !reflect.DeepEqual(got, []string{"ASSIGNMENT-1", "ASSIGNMENT-3", "ASSIGNMENT-4"}) {
		t.Fatalf("open = %v", got)
	}
}

func TestStartedAgentIsKeptThroughTakeDoneAndArchive(t *testing.T) {
	s, _ := lifecycleStore(t, 2)
	started := StartedAgent{Name: "my-delegate", Project: "a", Actor: "codex:child", By: "a-plan"}
	set, err := s.SetStartedAgent("ASSIGNMENT-2", started)
	if err != nil {
		t.Fatal(err)
	}
	if set.State != StateAvailable || set.Revision != 0 || !reflect.DeepEqual(set.StartedAgent, &started) {
		t.Fatalf("set %+v", set)
	}
	if taken := mustTake(t, s, "ASSIGNMENT-2", 0, "codex:child"); !reflect.DeepEqual(taken.StartedAgent, &started) {
		t.Fatalf("take %+v", taken)
	}
	if _, err := s.Done("ASSIGNMENT-2", claim1); err != nil {
		t.Fatal(err)
	}
	if done := mustLifecycle(t, s, "ASSIGNMENT-2"); done.State != StateDone || !reflect.DeepEqual(done.StartedAgent, &started) {
		t.Fatalf("done %+v", done)
	}
	result, err := s.ListAll(Filter{View: ViewArchive})
	if err != nil || len(result.Items) != 1 || !reflect.DeepEqual(result.Items[0].StartedAgent, &started) {
		t.Fatalf("archive %+v %v", result, err)
	}
	if other := mustLifecycle(t, s, "ASSIGNMENT-1"); other.StartedAgent != nil {
		t.Fatalf("other %+v", other)
	}
}

func TestStartedAgentOfALaterStartReplacesTheEarlierOne(t *testing.T) {
	s, dir := lifecycleStore(t, 1)
	first := StartedAgent{Name: "first", Project: "a", Actor: "codex:one"}
	if _, err := s.SetStartedAgent("ASSIGNMENT-1", first); err != nil {
		t.Fatal(err)
	}
	written := readRecordBytes(t, dir, "ASSIGNMENT-1")
	if _, err := s.SetStartedAgent("ASSIGNMENT-1", first); err != nil || readRecordBytes(t, dir, "ASSIGNMENT-1") != written {
		t.Fatalf("repeat rewrote the record: %v", err)
	}
	later := StartedAgent{Name: "second", Project: "a", Actor: "claude:two", By: "a-plan"}
	if _, err := s.SetStartedAgent("ASSIGNMENT-1", later); err != nil {
		t.Fatal(err)
	}
	if shown := mustLifecycle(t, s, "ASSIGNMENT-1"); !reflect.DeepEqual(shown.StartedAgent, &later) {
		t.Fatalf("shown %+v", shown)
	}
}

func TestStartedAgentRejectsAnIncompleteAgentWithoutWriting(t *testing.T) {
	for name, started := range map[string]StartedAgent{
		"no name":      {Project: "a", Actor: "codex:child"},
		"no project":   {Name: "d", Actor: "codex:child"},
		"no actor":     {Name: "d", Project: "a"},
		"actor lines":  {Name: "d", Project: "a", Actor: "codex:a\nb"},
		"by with tabs": {Name: "d", Project: "a", Actor: "codex:child", By: "a\tb"},
	} {
		t.Run(name, func(t *testing.T) {
			s, dir := lifecycleStore(t, 1)
			_, err := s.SetStartedAgent("ASSIGNMENT-1", started)
			requireClass(t, err, ClassInvalidArguments)
			requireAbsent(t, filepath.Join(dir, ".lifecycle"))
		})
	}
}

func TestARecordWithOnlyAStartedAgentIsAvailable(t *testing.T) {
	s, dir := lifecycleStore(t, 1)
	writeRaw(t, filepath.Join(dir, ".lifecycle"), "ASSIGNMENT-1.json",
		`{"format":"ply-assignment-lifecycle/v1","id":"ASSIGNMENT-1","events":[],"started_agent":{"name":"d","project":"a","actor":"codex:child"}}`)
	shown := mustLifecycle(t, s, "ASSIGNMENT-1")
	if shown.State != StateAvailable || !reflect.DeepEqual(shown.StartedAgent, &StartedAgent{Name: "d", Project: "a", Actor: "codex:child"}) {
		t.Fatalf("shown %+v", shown)
	}
	writeRaw(t, filepath.Join(dir, ".lifecycle"), "ASSIGNMENT-1.json",
		`{"format":"ply-assignment-lifecycle/v1","id":"ASSIGNMENT-1","events":[],"started_agent":{"name":"d","project":"a","actor":""}}`)
	_, err := s.Lifecycle("ASSIGNMENT-1")
	if e := requireClass(t, err, ClassLifecycleInvalid); e.Detail != "invalid started agent" {
		t.Fatalf("detail %q", e.Detail)
	}
}

func TestListFromIncludesTheAssignmentsTheAgentStartedAnAgentFor(t *testing.T) {
	s, _ := lifecycleStore(t, 0)
	sent, err := s.AddMessage("T", "x", []string{"ply"}, nil, "b", "p")
	if err != nil {
		t.Fatal(err)
	}
	started := mustAdd(t, s, "started").ID
	byOther := mustAdd(t, s, "by other").ID
	byNobody := mustAdd(t, s, "by nobody").ID
	for id, by := range map[string]string{started: "p", byOther: "q", byNobody: ""} {
		if _, err := s.SetStartedAgent(id, StartedAgent{Name: "d", Project: "a", Actor: "codex:child", By: by}); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{sent.ID, started}
	for name, list := range map[string]func(Filter) (ViewResult, error){"open": s.ListOpen, "all": s.ListAll} {
		if got := itemIDs(mustList(t, list, Filter{View: ViewAvailable, From: "p"})); !reflect.DeepEqual(got, want) {
			t.Fatalf("%s from p = %v, want %v", name, got, want)
		}
	}
	mustTake(t, s, started, 0, "codex:child")
	if _, err := s.Done(started, claim1); err != nil {
		t.Fatal(err)
	}
	if got := itemIDs(mustList(t, s.ListAll, Filter{View: ViewArchive, From: "p"})); !reflect.DeepEqual(got, []string{started}) {
		t.Fatalf("archive from p = %v", got)
	}
}
