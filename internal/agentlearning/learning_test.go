package agentlearning

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/origin"
	"github.com/devdimensionlab/plybuild/internal/testutil"
)

func TestMain(m *testing.M) { os.Exit(testutil.Isolate(m)) }

func TestAddAndListPreserveRecordsNewestFirst(t *testing.T) {
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.FixedZone("local", 3600))
	dir := filepath.Join(t.TempDir(), "learning")
	s := Open(dir, func() time.Time { return now })
	empty, err := s.List(20)
	if err != nil || len(empty.Items) != 0 || empty.Items == nil || empty.Invalid == nil {
		t.Fatalf("empty: %+v %v", empty, err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("list created directory: %v", err)
	}
	first, err := s.Add(io.Discard, "correction\nsecond line", "observed", "use it")
	if err != nil {
		t.Fatal(err)
	}
	if first.Kind != "PlyAgentLearning@1" || first.RecordedAt != "2026-12-07T09:00:00Z" || !strings.HasPrefix(first.ID, "lrn-") {
		t.Fatalf("record: %+v", first)
	}
	path := filepath.Join(dir, first.ID+".json")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Second)
	second, err := s.Add(io.Discard, "next observation", "proof", "act")
	if err != nil {
		t.Fatal(err)
	}
	all, err := s.List(20)
	if err != nil || !reflect.DeepEqual(all.Items, []Record{second, first}) || len(all.Invalid) != 0 {
		t.Fatalf("list: %+v %v", all, err)
	}
	limited, err := s.List(1)
	if err != nil || !reflect.DeepEqual(limited.Items, []Record{second}) {
		t.Fatalf("limit: %+v %v", limited, err)
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(original) {
		t.Fatal("old record changed")
	}
}

func TestAddRejectsEmptyTextAndOversizedEncodedRecord(t *testing.T) {
	for _, values := range [][3]string{{"", "e", "n"}, {"w", " \n\t", "n"}, {"w", "e", ""}, {strings.Repeat("x", 32*1024), "e", "n"}, {strings.Repeat("\x00", 6000), "e", "n"}} {
		dir := filepath.Join(t.TempDir(), "learning")
		s := Open(dir, func() time.Time { return time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC) })
		if _, err := s.Add(io.Discard, values[0], values[1], values[2]); err == nil {
			t.Fatal("invalid record accepted")
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("invalid add created directory: %v", err)
		}
	}
}

func TestListReportsUnreadableFilesAndToleratesUnknownFields(t *testing.T) {
	dir := t.TempDir()
	s := Open(dir, func() time.Time { return time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC) })
	record, err := s.Add(io.Discard, "w", "e", "n")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, record.ID+".json")
	raw, _ := os.ReadFile(path)
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	doc["future"] = map[string]any{"value": true}
	raw, _ = json.Marshal(doc)
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"broken.json": "{", "oversized.json": strings.Repeat("x", 32769)} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "unreadable.json"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, filepath.Join(dir, "linked.json")); err != nil {
		t.Fatal(err)
	}
	result, err := s.List(1)
	if err != nil || !reflect.DeepEqual(result.Items, []Record{record}) || len(result.Invalid) != 4 {
		t.Fatalf("list: %+v %v", result, err)
	}
	for _, invalid := range result.Invalid {
		if invalid.File == "" || invalid.Error == "" {
			t.Fatalf("missing diagnostic: %+v", invalid)
		}
	}
}

func TestListAcceptsUUIDVersionsWithoutChangingRecords(t *testing.T) {
	dir := t.TempDir()
	id := "lrn-018f6d72-3110-7cc1-9a22-123456789abc"
	raw := []byte(`{"kind":"PlyAgentLearning@1","schema_version":1,"id":"` + id + `","recorded_at":"2026-12-07T10:00:00Z","what":"w","evidence":"e","next":"n"}`)
	path := filepath.Join(dir, id+".json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	result, err := Open(dir, nil).List(20)
	if err != nil || len(result.Items) != 1 || len(result.Invalid) != 0 {
		t.Fatalf("UUID record: %+v %v", result, err)
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(raw) {
		t.Fatal("read changed the record")
	}
}

func TestAddStoresWhoRecordedTheLearningAndListKeepsIt(t *testing.T) {
	by := origin.Origin{Agent: "planner", Actor: "claude:s1", Assignments: []string{"ASSIGNMENT-2"}}
	s := Open(filepath.Join(t.TempDir(), "learning"), time.Now).WithRecorder(by.Known())
	record, err := s.Add(io.Discard, "what", "evidence", "next")
	if err != nil || !reflect.DeepEqual(record.RecordedBy, &by) || record.Kind != "PlyAgentLearning@1" || record.SchemaVersion != 1 {
		t.Fatalf("add %+v %v", record, err)
	}
	listed, err := s.List(1)
	if err != nil || len(listed.Items) != 1 || !reflect.DeepEqual(listed.Items[0].RecordedBy, &by) {
		t.Fatalf("list %+v %v", listed, err)
	}
	unknown, err := Open(filepath.Join(t.TempDir(), "learning"), time.Now).WithRecorder(origin.Origin{}.Known()).Add(io.Discard, "what", "evidence", "next")
	raw, _ := json.Marshal(unknown)
	if err != nil || unknown.RecordedBy != nil || strings.Contains(string(raw), "recorded_by") {
		t.Fatalf("unknown recorder: %s %v", raw, err)
	}
}

// The 32 KiB limit is for the learning itself: recorded_by does not count, so
// a learning just under the limit is stored and read back with its recorder.
func TestTheSizeLimitLeavesOutRecordedBy(t *testing.T) {
	by := origin.Origin{Agent: "planner", Actor: "claude:7b0a2d36-6c84-4a38-a8b2-6f0cbbd2d5e1", Assignments: []string{"ASSIGNMENT-7880", "ASSIGNMENT-7883"}}
	dir := filepath.Join(t.TempDir(), "learning")
	what := strings.Repeat("x", 32549)
	plain, err := Open(dir, time.Now).Add(io.Discard, what, "e", "n")
	if err != nil {
		t.Fatalf("without recorder: %v", err)
	}
	s := Open(dir, time.Now).WithRecorder(by.Known())
	recorded, err := s.Add(io.Discard, what, "e", "n")
	if err != nil || !reflect.DeepEqual(recorded.RecordedBy, &by) {
		t.Fatalf("with recorder: %+v %v", recorded.RecordedBy, err)
	}
	listed, err := s.List(2)
	if err != nil || len(listed.Items) != 2 || len(listed.Invalid) != 0 {
		t.Fatalf("list %d items, invalid %+v, %v", len(listed.Items), listed.Invalid, err)
	}
	for _, item := range listed.Items {
		if item.ID == recorded.ID && !reflect.DeepEqual(item.RecordedBy, &by) || item.ID == plain.ID && item.RecordedBy != nil {
			t.Fatalf("listed %s recorded_by %+v", item.ID, item.RecordedBy)
		}
	}
	if _, err := s.Add(io.Discard, strings.Repeat("x", 32*1024), "e", "n"); err == nil || !strings.Contains(err.Error(), "exceeds 32 KiB") {
		t.Fatalf("a learning over the limit: %v", err)
	}
}
