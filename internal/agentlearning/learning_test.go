package agentlearning

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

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
	first, err := s.Add("correction\nsecond line", "observed", "use it")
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
	second, err := s.Add("next observation", "proof", "act")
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
		if _, err := s.Add(values[0], values[1], values[2]); err == nil {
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
	record, err := s.Add("w", "e", "n")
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
