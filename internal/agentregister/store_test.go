package agentregister

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

var storeNow = time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)

func testStore(t *testing.T) Store {
	t.Helper()
	return Open(filepath.Join(t.TempDir(), "agents"), func() time.Time { return storeNow })
}

func planner() Record {
	return Record{Actor: "claude:s-1", Name: "ply-planner", Role: "planner", Project: "ply", Repo: "ply-planner",
		Cwd: "/work/ply/plan", Provider: "claude", StartedBy: StartedByAgent}
}

func TestPutStoresOnePostPerSessionAndListReadsThem(t *testing.T) {
	s := testStore(t)
	stored, err := s.Put(planner())
	if err != nil {
		t.Fatal(err)
	}
	want := planner()
	want.RegisteredAt = "2026-12-06T18:00:00Z"
	if stored != want {
		t.Fatalf("stored %+v, want %+v", stored, want)
	}
	other := Record{Actor: "codex:t-2", Name: "agents", Role: "plan agent for ~/.agents", Cwd: "/work/agents", Provider: "codex", StartedBy: StartedByAgent}
	if _, err := s.Put(other); err != nil {
		t.Fatal(err)
	}
	records, invalid, err := s.List()
	if err != nil || len(invalid) != 0 || len(records) != 2 {
		t.Fatalf("list %+v %+v %v", records, invalid, err)
	}
	if records[0].Actor != "claude:s-1" || records[1].Actor != "codex:t-2" || records[1].Project != "" {
		t.Fatalf("records %+v", records)
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil || len(entries) != 2 {
		t.Fatalf("files %v %v", entries, err)
	}
}

func TestPutFromTheSameSessionReplacesThePost(t *testing.T) {
	s := testStore(t)
	if _, err := s.Put(planner()); err != nil {
		t.Fatal(err)
	}
	renamed := planner()
	renamed.Name, renamed.Role = "ply-planner-2", "reviewer"
	s.now = func() time.Time { return storeNow.Add(time.Hour) }
	if _, err := s.Put(renamed); err != nil {
		t.Fatal(err)
	}
	records, _, err := s.List()
	if err != nil || len(records) != 1 || records[0].Name != "ply-planner-2" || records[0].Role != "reviewer" || records[0].RegisteredAt != "2026-12-06T19:00:00Z" {
		t.Fatalf("records %+v %v", records, err)
	}
}

func TestPutRefusesInvalidPosts(t *testing.T) {
	for name, change := range map[string]func(*Record){
		"name with upper case":    func(r *Record) { r.Name = "Ply-Planner" },
		"name starting with dash": func(r *Record) { r.Name = "-planner" },
		"name too long":           func(r *Record) { r.Name = strings.Repeat("a", 65) },
		"empty name":              func(r *Record) { r.Name = "" },
		"empty role":              func(r *Record) { r.Role = " " },
		"role with newline":       func(r *Record) { r.Role = "planner\nx" },
		"actor without session":   func(r *Record) { r.Actor = "claude:" },
		"unknown provider":        func(r *Record) { r.Actor, r.Provider = "gemini:s-1", "gemini" },
		"provider unlike actor":   func(r *Record) { r.Provider = "codex" },
		"relative cwd":            func(r *Record) { r.Cwd = "work/ply" },
		"invalid project":         func(r *Record) { r.Project = "ply/../x" },
		"invalid repo":            func(r *Record) { r.Repo = "a b" },
		"unknown starter":         func(r *Record) { r.StartedBy = "someone" },
		"pane with newline":       func(r *Record) { r.RegisteredPane = "w1:p1\nx" },
		"session with newline":    func(r *Record) { r.HerdrSessionAtRegister = "claude:s-old\nx" },
	} {
		t.Run(name, func(t *testing.T) {
			s := testStore(t)
			r := planner()
			change(&r)
			_, err := s.Put(r)
			var typed *Error
			if err == nil || !errors.As(err, &typed) || typed.Class != ClassInvalidArguments {
				t.Fatalf("error %v", err)
			}
			if _, statErr := os.Stat(s.dir); !os.IsNotExist(statErr) {
				t.Fatalf("directory created for a refused post: %v", statErr)
			}
		})
	}
}

func TestPutAcceptsADeepCwdAndNamesWhatIsWrongWithAnInvalidOne(t *testing.T) {
	deep := "/" + strings.Repeat("d", 1023)
	r := planner()
	r.Cwd = deep
	if _, err := testStore(t).Put(r); err != nil {
		t.Fatalf("cwd of 1024 characters refused: %v", err)
	}
	for cwd, want := range map[string]string{
		"work/ply":     "cwd must be an absolute path",
		deep + "d":     "cwd must be at most 1024 characters",
		"/work/ply\nx": "cwd must be one line without control characters",
		"/work/ply\tx": "cwd must be one line without control characters",
	} {
		r := planner()
		r.Cwd = cwd
		_, err := testStore(t).Put(r)
		var typed *Error
		if !errors.As(err, &typed) || typed.Class != ClassInvalidArguments || typed.Detail != want {
			t.Fatalf("cwd %q: want %q, got %v", cwd, want, err)
		}
	}
}

func TestForgetRemovesOnlyThePostOfTheSession(t *testing.T) {
	s := testStore(t)
	if removed, err := s.Forget("claude:s-1"); err != nil || removed {
		t.Fatalf("forget without a directory: %t %v", removed, err)
	}
	if _, err := s.Put(planner()); err != nil {
		t.Fatal(err)
	}
	other := planner()
	other.Actor = "claude:s-2"
	if _, err := s.Put(other); err != nil {
		t.Fatal(err)
	}
	if removed, err := s.Forget("claude:s-1"); err != nil || !removed {
		t.Fatalf("forget %t %v", removed, err)
	}
	if removed, err := s.Forget("claude:s-1"); err != nil || removed {
		t.Fatalf("second forget %t %v", removed, err)
	}
	records, _, err := s.List()
	if err != nil || len(records) != 1 || records[0].Actor != "claude:s-2" {
		t.Fatalf("records %+v %v", records, err)
	}
	if _, err := s.Forget("not an actor"); err == nil {
		t.Fatal("invalid actor accepted")
	}
}

func TestListReportsAnUnreadableFileWithoutFailingTheOthers(t *testing.T) {
	s := testStore(t)
	if _, err := s.Put(planner()); err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{
		"00000000000000000000000000000001.json": "{not json",
		"00000000000000000000000000000002.json": `{"schema_version":2,"actor":"claude:s-9"}`,
		"00000000000000000000000000000003.json": `{"schema_version":1,"actor":"claude:s-9","name":"x","role":"r","cwd":"/w","provider":"claude","registered_at":"2026-12-06T18:00:00Z","started_by":"agent"}`,
		"stray.json":                            "{}",
	} {
		if err := os.WriteFile(filepath.Join(s.dir, name), []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	records, invalid, err := s.List()
	if err != nil || len(records) != 1 || records[0].Actor != "claude:s-1" {
		t.Fatalf("records %+v %v", records, err)
	}
	got := map[string]string{}
	for _, i := range invalid {
		got[i.File] = i.Error
	}
	want := map[string]string{
		"00000000000000000000000000000001.json": "invalid JSON",
		"00000000000000000000000000000002.json": "unknown schema_version",
		"00000000000000000000000000000003.json": "actor does not match file name",
		"stray.json":                            "invalid file name",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("invalid %v, want %v", got, want)
	}
}

func TestListKeepsAPostWithFieldsThisVersionDoesNotKnow(t *testing.T) {
	s := testStore(t)
	stored, err := s.Put(planner())
	if err != nil {
		t.Fatal(err)
	}
	path := s.path(stored.Actor)
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	extended := strings.Replace(string(contents), "{", `{"added_later": true,`, 1)
	if err := os.WriteFile(path, []byte(extended), 0o644); err != nil {
		t.Fatal(err)
	}
	records, invalid, err := s.List()
	if err != nil || len(invalid) != 0 || len(records) != 1 || records[0] != stored {
		t.Fatalf("records %+v invalid %+v %v", records, invalid, err)
	}
}

func TestListOfAMissingDirectoryIsEmpty(t *testing.T) {
	records, invalid, err := testStore(t).List()
	if err != nil || len(records) != 0 || len(invalid) != 0 {
		t.Fatalf("list %+v %+v %v", records, invalid, err)
	}
}

func TestHelloRepairsOnlyItsOwnUnreadablePost(t *testing.T) {
	s := testStore(t)
	r := planner()
	if _, err := s.Put(r); err != nil {
		t.Fatal(err)
	}
	other := r
	other.Actor = "claude:other"
	if _, err := s.Put(other); err != nil {
		t.Fatal(err)
	}
	for _, actor := range []string{r.Actor, other.Actor} {
		if err := os.WriteFile(s.path(actor), []byte("bad"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Hello(r, nil); err != nil {
		t.Fatal(err)
	}
	records, invalid, err := s.List()
	if err != nil || len(records) != 1 || records[0].Actor != r.Actor || len(invalid) != 1 {
		t.Fatalf("repair %+v %+v %v", records, invalid, err)
	}
}

func TestHelloReplacesTheRegisteredPaneAndAnEmptyOneClearsIt(t *testing.T) {
	s := testStore(t)
	r := planner()
	r.RegisteredPane = "w1:p1"
	if _, err := s.Hello(r, nil); err != nil {
		t.Fatal(err)
	}
	r.RegisteredPane = ""
	got, err := s.Hello(r, nil)
	if err != nil || got.RegisteredPane != "" {
		t.Fatalf("hello %+v %v", got, err)
	}
	records, _, err := s.List()
	if err != nil || len(records) != 1 || records[0].RegisteredPane != "" {
		t.Fatalf("list %+v %v", records, err)
	}
}
