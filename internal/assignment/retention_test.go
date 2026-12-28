package assignment

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/filelock"
)

var retentionStart = time.Date(2026, 12, 20, 4, 0, 0, 0, time.UTC)

type steppedClock struct{ at time.Time }

func (c *steppedClock) now() time.Time { return c.at }

func retentionStore(t *testing.T, assignments int) (Store, string, *steppedClock) {
	t.Helper()
	s, dir := lifecycleStore(t, assignments)
	clock := &steppedClock{retentionStart}
	s.now = clock.now
	return s, dir, clock
}

func writeDeliveryLog(t *testing.T, dir, id string) {
	t.Helper()
	writeRaw(t, filepath.Join(dir, ".delivery"), id+".json", `{"attempts":[]}`)
}

func assignmentFiles(dir, id string) []string {
	return []string{filepath.Join(dir, archiveDir, id+".json"), recordPath(dir, id), deliveryLogPath(dir, id)}
}

func removedPaths(before, after map[string]string) []string {
	var removed []string
	for path := range before {
		if _, kept := after[path]; !kept {
			removed = append(removed, path)
		}
	}
	slices.Sort(removed)
	return removed
}

func TestRemoveDoneBeforeRemovesOnlyAssignmentsDoneBeforeTheCutoff(t *testing.T) {
	s, dir, clock := retentionStore(t, 6)
	mustDone(t, s, "ASSIGNMENT-1", "a")
	mustTake(t, s, "ASSIGNMENT-3", 0, "a")
	taken := mustTake(t, s, "ASSIGNMENT-5", 0, "a")
	if _, err := s.Release("ASSIGNMENT-5", taken.Holder.Claim); err != nil {
		t.Fatal(err)
	}
	cutoff := retentionStart.Add(time.Second)
	clock.at = cutoff
	mustDone(t, s, "ASSIGNMENT-2", "a")
	mustDone(t, s, "ASSIGNMENT-5", "a")
	for _, id := range []string{"ASSIGNMENT-1", "ASSIGNMENT-2", "ASSIGNMENT-3", "ASSIGNMENT-4"} {
		writeDeliveryLog(t, dir, id)
	}
	writeRaw(t, filepath.Join(dir, ".delivery"), "a.lock", "")
	before := snapshotTree(t, dir)

	would, err := s.removeDoneBefore(cutoff, false)
	if err != nil || would != 1 {
		t.Fatalf("preview %d %v, want 1", would, err)
	}
	if changed := diffTrees(before, snapshotTree(t, dir)); len(changed) != 0 {
		t.Fatalf("preview changed %v", changed)
	}

	removed, err := s.removeDoneBefore(cutoff, true)
	if err != nil || removed != 1 {
		t.Fatalf("removed %d %v, want 1", removed, err)
	}
	after := snapshotTree(t, dir)
	want := []string{".delivery/ASSIGNMENT-1.json", ".lifecycle/ASSIGNMENT-1.json", "archive/ASSIGNMENT-1.json"}
	if got := removedPaths(before, after); !reflect.DeepEqual(got, want) {
		t.Fatalf("removed %v, want %v", got, want)
	}
	requireView(t, s, ViewAll, "ASSIGNMENT-2", "ASSIGNMENT-3", "ASSIGNMENT-4", "ASSIGNMENT-5", "ASSIGNMENT-6")

	later, err := s.removeDoneBefore(cutoff.Add(time.Second), true)
	if err != nil || later != 2 {
		t.Fatalf("removed later %d %v, want 2", later, err)
	}
	requireView(t, s, ViewAll, "ASSIGNMENT-3", "ASSIGNMENT-4", "ASSIGNMENT-6")
	if added := mustAdd(t, s, "next"); added.ID != "ASSIGNMENT-7" {
		t.Fatalf("id after removal %s, want ASSIGNMENT-7", added.ID)
	}
}

func TestRemoveDoneBeforeRemovesAssignmentsThenRecordsThenDeliveryLogs(t *testing.T) {
	s, dir, clock := retentionStore(t, 3)
	mustDone(t, s, "ASSIGNMENT-1", "a")
	mustDone(t, s, "ASSIGNMENT-3", "a")
	writeDeliveryLog(t, dir, "ASSIGNMENT-1")
	writeDeliveryLog(t, dir, "ASSIGNMENT-3")
	var steps []string
	s.remove = func(path string) error {
		relative, _ := filepath.Rel(dir, path)
		steps = append(steps, "remove "+filepath.ToSlash(relative))
		return os.Remove(path)
	}
	s.syncDir = func(path string) error {
		relative, _ := filepath.Rel(dir, path)
		steps = append(steps, "sync "+relative)
		return nil
	}
	clock.at = retentionStart.Add(time.Hour)
	if removed, err := s.removeDoneBefore(clock.at, true); err != nil || removed != 2 {
		t.Fatalf("removed %d %v", removed, err)
	}
	want := []string{
		"remove archive/ASSIGNMENT-1.json", "remove archive/ASSIGNMENT-3.json", "sync .", "sync archive",
		"remove .lifecycle/ASSIGNMENT-1.json", "remove .lifecycle/ASSIGNMENT-3.json",
		"remove .delivery/ASSIGNMENT-1.json", "remove .delivery/ASSIGNMENT-3.json",
	}
	if !reflect.DeepEqual(steps, want) {
		t.Fatalf("steps %v, want %v", steps, want)
	}
}

func TestRemoveDoneBeforeKeepsRecordAndLogOfAnAssignmentItCouldNotRemove(t *testing.T) {
	s, dir, clock := retentionStore(t, 2)
	mustDone(t, s, "ASSIGNMENT-1", "a")
	mustDone(t, s, "ASSIGNMENT-2", "a")
	writeDeliveryLog(t, dir, "ASSIGNMENT-1")
	writeDeliveryLog(t, dir, "ASSIGNMENT-2")
	s.remove = func(path string) error {
		if path == filepath.Join(dir, archiveDir, "ASSIGNMENT-1.json") {
			return &fs.PathError{Op: "remove", Path: path, Err: fs.ErrPermission}
		}
		return os.Remove(path)
	}
	clock.at = retentionStart.Add(time.Hour)
	removed, err := s.removeDoneBefore(clock.at, true)
	if e := requireClass(t, err, ClassIOError); removed != 1 || e.Detail != "remove ASSIGNMENT-1: permission denied" {
		t.Fatalf("removed %d, detail %q", removed, e.Detail)
	}
	requireNoPath(t, s, err)
	for _, path := range assignmentFiles(dir, "ASSIGNMENT-1") {
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("kept file: %v", err)
		}
	}
	for _, path := range assignmentFiles(dir, "ASSIGNMENT-2") {
		requireAbsent(t, path)
	}
}

func TestRemoveDoneBeforeKeepsRecordsUntilTheRemovedAssignmentsAreSynced(t *testing.T) {
	s, dir, clock := retentionStore(t, 1)
	mustDone(t, s, "ASSIGNMENT-1", "a")
	writeDeliveryLog(t, dir, "ASSIGNMENT-1")
	s.syncDir = func(string) error { return errors.New("injected") }
	clock.at = retentionStart.Add(time.Hour)
	removed, err := s.removeDoneBefore(clock.at, true)
	if e := requireClass(t, err, ClassIOError); removed != 1 || e.Detail != "sync assignments directory: unexpected error" {
		t.Fatalf("removed %d, detail %q", removed, e.Detail)
	}
	requireAbsent(t, filepath.Join(dir, archiveDir, "ASSIGNMENT-1.json"))
	for _, path := range assignmentFiles(dir, "ASSIGNMENT-1")[1:] {
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("kept file: %v", err)
		}
	}
	if result := mustList(t, s.ListAll, Filter{}); len(result.Items) != 0 || len(result.Invalid) != 0 {
		t.Fatalf("list after half a removal %+v", result)
	}
}

func TestRemoveDoneBeforeRemovesRecordsAndLogsLeftWithoutTheirAssignment(t *testing.T) {
	s, dir, _ := retentionStore(t, 2)
	mustTake(t, s, "ASSIGNMENT-2", 0, "a")
	writeDeliveryLog(t, dir, "ASSIGNMENT-2")
	writeRaw(t, filepath.Join(dir, ".lifecycle"), "ASSIGNMENT-7.json", recordJSON("ASSIGNMENT-7", event(1, "taken", "a", withClaim(claim1))))
	writeDeliveryLog(t, dir, "ASSIGNMENT-8")
	writeRaw(t, filepath.Join(dir, ".delivery"), "ASSIGNMENT-8.lock", "")
	writeRaw(t, filepath.Join(dir, ".delivery"), "b.lock", "")
	writeRaw(t, filepath.Join(dir, ".lifecycle"), "notes.txt", "")
	before := snapshotTree(t, dir)
	if removed, err := s.removeDoneBefore(retentionStart, true); err != nil || removed != 0 {
		t.Fatalf("removed %d %v", removed, err)
	}
	want := []string{".delivery/ASSIGNMENT-8.json", ".lifecycle/ASSIGNMENT-7.json"}
	if got := removedPaths(before, snapshotTree(t, dir)); !reflect.DeepEqual(got, want) {
		t.Fatalf("removed %v, want %v", got, want)
	}
}

func TestRemoveDoneBeforeKeepsAnAssignmentWhoseRecordCannotBeRead(t *testing.T) {
	s, dir, clock := retentionStore(t, 1)
	mustDone(t, s, "ASSIGNMENT-1", "a")
	writeRaw(t, filepath.Join(dir, ".lifecycle"), "ASSIGNMENT-1.json", "{broken")
	before := snapshotTree(t, dir)
	clock.at = retentionStart.Add(time.Hour)
	if removed, err := s.removeDoneBefore(clock.at, true); err != nil || removed != 0 {
		t.Fatalf("removed %d %v", removed, err)
	}
	if changed := diffTrees(before, snapshotTree(t, dir)); len(changed) != 0 {
		t.Fatalf("changed %v", changed)
	}
}

func TestRemoveDoneBeforeNeedsTheCounter(t *testing.T) {
	s, dir, clock := retentionStore(t, 1)
	mustDone(t, s, "ASSIGNMENT-1", "a")
	mustRemove(t, counterPath(dir))
	before := snapshotTree(t, dir)
	clock.at = retentionStart.Add(time.Hour)
	for _, apply := range []bool{false, true} {
		removed, err := s.removeDoneBefore(clock.at, apply)
		if e := requireClass(t, err, ClassInvalid); removed != 0 || !strings.HasPrefix(e.Detail, "the id counter .counter is missing") {
			t.Fatalf("apply %v: removed %d, detail %q", apply, removed, e.Detail)
		}
	}
	if changed := diffTrees(before, snapshotTree(t, dir)); len(changed) != 0 {
		t.Fatalf("changed %v", changed)
	}
}

func TestRemoveDoneBeforeWithoutAStoreCreatesNothing(t *testing.T) {
	s, dir := testStore(t)
	if removed, err := s.removeDoneBefore(retentionStart, true); err != nil || removed != 0 {
		t.Fatalf("removed %d %v", removed, err)
	}
	requireAbsent(t, dir)
}

func TestRemoveDoneBeforeHoldsTheAssignmentsLock(t *testing.T) {
	s, dir, clock := retentionStore(t, 1)
	mustDone(t, s, "ASSIGNMENT-1", "a")
	var held []string
	s.lock = filelock.Options{Fail: func(op string) error {
		held = append(held, fmt.Sprintf("%s, assignment stored: %t", op, fileExists(filepath.Join(dir, archiveDir, "ASSIGNMENT-1.json"))))
		return nil
	}}
	clock.at = retentionStart.Add(time.Hour)
	if removed, err := s.removeDoneBefore(clock.at, true); err != nil || removed != 1 {
		t.Fatalf("removed %d %v", removed, err)
	}
	if !slices.Contains(held, "lock, assignment stored: true") || !slices.Contains(held, "unlock, assignment stored: false") {
		t.Fatalf("lock steps %v", held)
	}

	s.lock = filelock.Options{Fail: func(op string) error {
		if op == "lock" {
			return errors.New("injected")
		}
		return nil
	}}
	_, err := s.removeDoneBefore(clock.at, true)
	if e := requireClass(t, err, ClassIOError); e.Detail != "lock assignments" {
		t.Fatalf("detail %q", e.Detail)
	}
}

func fileExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func TestRemoveDoneBeforeRefusesACounterBehindAnAssignment(t *testing.T) {
	s, dir, clock := retentionStore(t, 2)
	mustDone(t, s, "ASSIGNMENT-2", "holder")
	writeRaw(t, dir, ".counter", "1\n")
	before := snapshotTree(t, dir)
	clock.at = retentionStart.Add(time.Hour)
	for _, apply := range []bool{false, true} {
		removed, err := s.removeDoneBefore(clock.at, apply)
		if e := requireClass(t, err, ClassInvalid); removed != 0 || e.Detail != "the id counter .counter is behind ASSIGNMENT-2" {
			t.Fatalf("apply %v: removed %d, detail %q", apply, removed, e.Detail)
		}
	}
	_, err := s.Add("new", "x", []string{"ply"}, nil)
	if e := requireClass(t, err, ClassInvalid); e.Detail != "the id counter .counter is behind ASSIGNMENT-2" {
		t.Fatalf("add detail %q", e.Detail)
	}
	if changed := diffTrees(before, snapshotTree(t, dir)); len(changed) != 0 {
		t.Fatalf("changed %v", changed)
	}
}

func (s Store) removeDoneBefore(cutoff time.Time, apply bool) (int, error) {
	removed, err := s.RemoveExpired(cutoff, nil, apply)
	return removed.Done, err
}

func TestRemoveExpiredKeepsAvailableMessagesCreatedAtOrAfterCutoff(t *testing.T) {
	s, _, clock := retentionStore(t, 0)
	add := func(recipient string) string {
		t.Helper()
		a, err := s.AddMessage("T", "x", []string{"repo"}, nil, recipient, "sender")
		if err != nil {
			t.Fatal(err)
		}
		return a.ID
	}
	old := add("gone")
	live := add("live")
	clock.at = clock.at.Add(time.Hour)
	cutoff := clock.at
	atCutoff := add("gone")
	clock.at = clock.at.Add(time.Second)
	fresh := add("gone")
	expired := func(a Assignment) bool { return a.To == "gone" }
	for _, apply := range []bool{false, true} {
		removed, err := s.RemoveExpired(cutoff, expired, apply)
		if err != nil || removed != (RemovedAssignments{Unanswered: 1}) {
			t.Fatalf("apply %t: removed %+v, want one unanswered: %v", apply, removed, err)
		}
		if s.Stored(old) == apply {
			t.Fatalf("apply %t: old message stored %t", apply, s.Stored(old))
		}
		for _, id := range []string{live, atCutoff, fresh} {
			if !s.Stored(id) {
				t.Fatalf("apply %t: lost %s", apply, id)
			}
		}
	}
}
