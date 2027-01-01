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

func TestWithRecordsVisitsAnEmptyRegisterWithoutCreatingState(t *testing.T) {
	state := t.TempDir()
	store := OpenState(state, func() time.Time { return storeNow })
	visitErr := errors.New("visit result")
	err := store.WithRecords(func(records []Record) error {
		if len(records) != 0 {
			t.Fatalf("records in missing register: %+v", records)
		}
		return visitErr
	})
	if !errors.Is(err, visitErr) {
		t.Fatalf("missing register visit: %v", err)
	}
	entries, err := os.ReadDir(state)
	if err != nil || len(entries) != 0 {
		t.Fatalf("read created state: %v, %v", entries, err)
	}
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
		"plan without project":    func(r *Record) { r.Plan = &Plan{ID: "PLAN-1"} },
		"plan with invalid id":    func(r *Record) { r.Plan = &Plan{Project: "ply", ID: "PLAN-0"} },
		"plan with a step":        func(r *Record) { r.Plan = &Plan{Project: "ply", ID: "PLAN-1/impl"} },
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

func TestListLeavesOutAPostRemovedWhileItReads(t *testing.T) {
	s := testStore(t)
	kept, err := s.Put(planner())
	if err != nil {
		t.Fatal(err)
	}
	closed := planner()
	closed.Actor = "claude:s-2"
	if _, err := s.Put(closed); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(s.path(closed.Actor)); err != nil {
		t.Fatal(err)
	}
	records, invalid := s.readPosts(entries)
	if len(invalid) != 0 || len(records) != 1 || records[0] != kept {
		t.Fatalf("records %+v invalid %+v", records, invalid)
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
	if _, err := s.Hello(r, nil, HelloStart{}); err != nil {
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
	if _, err := s.Hello(r, nil, HelloStart{}); err != nil {
		t.Fatal(err)
	}
	r.RegisteredPane = ""
	got, err := s.Hello(r, nil, HelloStart{})
	if err != nil || got.RegisteredPane != "" {
		t.Fatalf("hello %+v %v", got, err)
	}
	records, _, err := s.List()
	if err != nil || len(records) != 1 || records[0].RegisteredPane != "" {
		t.Fatalf("list %+v %v", records, err)
	}
}

func TestCleanAbsentKeepsAmbiguousSessionsInAnOccupiedPane(t *testing.T) {
	s := testStore(t)
	for _, session := range []string{"shown", "one", "two"} {
		r := planner()
		r.Actor = "claude:" + session
		r.RegisteredPane = "w1:p1"
		if _, err := s.Put(r); err != nil {
			t.Fatal(err)
		}
	}
	herdr := func() Herdr { return Herdr{Agents: []LiveAgent{{Provider: "claude", Session: "shown", Pane: "w1:p1"}}} }
	removed, err := s.CleanAbsent(herdr, RetirementRule{Match: func(Record) bool { return true }}, nil, true, func(Retirement) error { return nil })
	if err != nil || len(removed) != 0 {
		t.Fatalf("ambiguous pane lost posts: %+v, %v", removed, err)
	}
}

func TestHelloRestoresARemovedPlyStartedAgent(t *testing.T) {
	s := testStore(t)
	const id = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	r := planner().BindStart("s-1", "w1:p1")
	start := HelloStart{StartedByPly: true, Record: strings.TrimPrefix(r.StartEnv(nil, id), StartRecordEnv+"=")}
	if _, err := s.RegisterStart(r, false, id); err != nil {
		t.Fatal(err)
	}
	removed, err := s.CleanAbsent(func() Herdr { return Herdr{} }, RetirementRule{Match: func(Record) bool { return true }}, nil, true, func(Retirement) error { return nil })
	if err != nil || len(removed) != 1 {
		t.Fatalf("removed: %+v, %v", removed, err)
	}
	if _, err := s.Hello(r, nil, start); err != nil {
		t.Fatal(err)
	}
	if got, found, err := s.Find(r.Actor); err != nil || !found || got.StartedBy != StartedByPly {
		t.Fatalf("post after return: %+v, found=%t, error %v", got, found, err)
	}
}

func TestRegisterStartOnResumeAndHelloKeepThePlan(t *testing.T) {
	s := testStore(t)
	r := planner()
	r.Plan = &Plan{Project: "agents", ID: "PLAN-1"}
	if _, err := s.Put(r); err != nil {
		t.Fatal(err)
	}
	started := planner()
	started.Plan = &Plan{Project: "ply", ID: "PLAN-9"}
	got, err := s.RegisterStart(started, true, "")
	if err != nil || got.Plan == nil || *got.Plan != *r.Plan {
		t.Fatalf("resume %+v %v", got, err)
	}
	hello := planner()
	hello.Plan = &Plan{Project: "ply", ID: "PLAN-9"}
	if got, err = s.Hello(hello, nil, HelloStart{}); err != nil || got.Plan == nil || *got.Plan != *r.Plan {
		t.Fatalf("hello %+v %v", got, err)
	}
	if _, err = s.SetPlan(r.Actor, nil, ""); err != nil {
		t.Fatal(err)
	}
	if got, err = s.Hello(hello, nil, HelloStart{}); err != nil || got.Plan != nil {
		t.Fatalf("hello after clear %+v %v", got, err)
	}
	if got, err = s.RegisterStart(started, true, ""); err != nil || got.Plan == nil || *got.Plan != *started.Plan {
		t.Fatalf("resume of a post without plan %+v %v", got, err)
	}
	// A start of the same session keeps the plan it already set.
	if got, err = s.RegisterStart(planner(), false, ""); err != nil || got.Plan == nil || *got.Plan != *started.Plan {
		t.Fatalf("new start %+v %v", got, err)
	}
}

func TestRegisterStartKeepsRepoModelAndEffortReportedBeforeTheStartCompletes(t *testing.T) {
	s := testStore(t)
	launch := planner().BindStart("s-1", "w1:p1")
	launch.Model, launch.Effort, launch.Repo = "launch-model", "high", ""
	reported := launch
	reported.RegisteredPane = ""
	reported.Model, reported.Effort, reported.Repo = "switched-model", "", "ply-planner"
	const startID = "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	if _, err := s.RegisterStart(reported, false, startID); err != nil {
		t.Fatal(err)
	}
	got, err := s.RegisterStart(launch, false, startID)
	if err != nil || got.Model != reported.Model || got.Effort != reported.Effort || got.Repo != reported.Repo || got.RegisteredPane != launch.RegisteredPane {
		t.Fatalf("post after start completed: %+v, %v", got, err)
	}
}

func TestRegisterStartGivesThePlanOnlyToAPostWithoutOne(t *testing.T) {
	s := testStore(t)
	launch := planner()
	launch.Plan = &Plan{Project: "ply", ID: "PLAN-5"}
	got, err := s.RegisterStart(launch, false, "")
	if err != nil || got.Plan == nil || *got.Plan != *launch.Plan {
		t.Fatalf("first start %+v %v", got, err)
	}
	if _, err = s.SetPlan(launch.Actor, nil, ""); err != nil {
		t.Fatal(err)
	}
	if got, err = s.RegisterStart(launch, false, ""); err != nil || got.Plan == nil || *got.Plan != *launch.Plan {
		t.Fatalf("post without plan %+v %v", got, err)
	}
}

func TestRepairStartWritesOnlyAMissingPost(t *testing.T) {
	s := testStore(t)
	launch := planner()
	launch.Plan = &Plan{Project: "ply", ID: "PLAN-5"}
	got, written, err := s.RepairStart(launch, "")
	if err != nil || !written || got.Plan == nil || *got.Plan != *launch.Plan {
		t.Fatalf("missing post %+v %t %v", got, written, err)
	}
	own := Plan{Project: "agents", ID: "PLAN-8"}
	stored, err := s.SetPlan(launch.Actor, &own, "")
	if err != nil {
		t.Fatal(err)
	}
	changed := launch
	changed.Model, changed.Name = "other-model", "other"
	s.now = func() time.Time { return storeNow.Add(time.Hour) }
	if got, written, err = s.RepairStart(changed, ""); err != nil || written || !reflect.DeepEqual(got, stored) {
		t.Fatalf("existing post %+v %t %v, want %+v", got, written, err, stored)
	}
	records, _, err := s.List()
	if err != nil || len(records) != 1 || !reflect.DeepEqual(records[0], stored) {
		t.Fatalf("list %+v %v", records, err)
	}
}

func TestSetPlanRefusesAPostWhoseProjectChanged(t *testing.T) {
	s := testStore(t)
	if _, err := s.Put(planner()); err != nil {
		t.Fatal(err)
	}
	_, err := s.SetPlan("claude:s-1", &Plan{Project: "agents", ID: "PLAN-1"}, "agents")
	var typed *Error
	if !errors.As(err, &typed) || typed.Class != ClassConflict {
		t.Fatalf("changed project: %v", err)
	}
	if got, err := s.SetPlan("claude:s-1", &Plan{Project: "ply", ID: "PLAN-1"}, "ply"); err != nil || got.Plan == nil {
		t.Fatalf("same project %+v %v", got, err)
	}
}

func TestHelloCreatingThePostStoresItsPlan(t *testing.T) {
	s := testStore(t)
	r := planner()
	r.Plan = &Plan{Project: "ply", ID: "PLAN-3"}
	got, err := s.Hello(r, nil, HelloStart{})
	if err != nil || got.Plan == nil || *got.Plan != *r.Plan {
		t.Fatalf("hello %+v %v", got, err)
	}
}

func TestSetPlanChangesOnlyThePlan(t *testing.T) {
	s := testStore(t)
	r := planner()
	r.RegisteredPane, r.Model = "w1:p1", "native"
	stored, err := s.Put(r)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return storeNow.Add(time.Hour) }
	plan := &Plan{Project: "agents", ID: "PLAN-1"}
	got, err := s.SetPlan(r.Actor, plan, "")
	want := stored
	want.Plan = plan
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("set %+v %v, want %+v", got, err, want)
	}
	records, _, err := s.List()
	if err != nil || len(records) != 1 || !reflect.DeepEqual(records[0], want) {
		t.Fatalf("list %+v %v", records, err)
	}
	if got, err = s.SetPlan(r.Actor, nil, ""); err != nil || got.Plan != nil || got.RegisteredAt != stored.RegisteredAt {
		t.Fatalf("clear %+v %v", got, err)
	}
}

func TestSetPlanWithoutAPostOrWithAnInvalidPlanIsRefused(t *testing.T) {
	s := testStore(t)
	_, err := s.SetPlan("claude:s-1", &Plan{Project: "ply", ID: "PLAN-1"}, "")
	var typed *Error
	if !errors.As(err, &typed) || typed.Class != ClassInvalidArguments || !strings.Contains(typed.Detail, "ply agent hello") {
		t.Fatalf("without post: %v", err)
	}
	if _, err = s.Put(planner()); err != nil {
		t.Fatal(err)
	}
	if _, err = s.SetPlan("claude:s-1", &Plan{Project: "ply", ID: "PLAN-x"}, ""); !errors.As(err, &typed) || typed.Class != ClassInvalidArguments {
		t.Fatalf("invalid plan: %v", err)
	}
}

func TestParsePlanReadsABareOrAProjectPrefixedID(t *testing.T) {
	for value, want := range map[string]*Plan{
		"PLAN-7":        {Project: "ply", ID: "PLAN-7"},
		"agents:PLAN-1": {Project: "agents", ID: "PLAN-1"},
		"PLAN-7/impl":   nil,
		"PLAN-0":        nil,
		"a b:PLAN-1":    nil,
		":PLAN-1":       nil,
		"ASSIGNMENT-1":  nil,
	} {
		got, ok := ParsePlan(value, "ply")
		if (want == nil) == ok || (want != nil && got != *want) {
			t.Fatalf("%q: %+v %t", value, got, ok)
		}
	}
	if _, ok := ParsePlan("PLAN-7", ""); ok {
		t.Fatal("bare ID without a project")
	}
}

func TestClaudeContextKeepsTheLatestObservationUntilItExpires(t *testing.T) {
	s := testStore(t)
	zero, old := 0, 61
	if err := s.RecordClaudeContext("s-1", &zero, storeNow); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordClaudeContext("s-1", &old, storeNow.Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	if got, at := s.ClaudeContext("s-1", storeNow.Add(ClaudeContextMaxAge)); got == nil || *got != 0 || !at.Equal(storeNow) {
		t.Fatalf("context %v at %s, want 0%% at %s", got, at, storeNow)
	}
	if got, _ := s.ClaudeContext("s-1", storeNow.Add(ClaudeContextMaxAge+time.Nanosecond)); got != nil {
		t.Fatalf("expired observation = %d%%", *got)
	}
	if posts, invalid, err := s.List(); err != nil || len(posts) != 0 || len(invalid) != 0 {
		t.Fatalf("posts %v, invalid %v, err %v", posts, invalid, err)
	}
}

func TestFindTellsAMissingPostFromAnUnreadableOne(t *testing.T) {
	s := testStore(t)
	if _, found, err := s.Find("claude:s-1"); found || err != nil {
		t.Fatalf("empty register: found %v, %v", found, err)
	}
	if _, err := s.Put(planner()); err != nil {
		t.Fatal(err)
	}
	if r, found, err := s.Find("claude:s-1"); !found || err != nil || r.Name != "ply-planner" {
		t.Fatalf("stored post: %+v, found %v, %v", r, found, err)
	}
	if _, found, err := s.Find("codex:t-2"); found || err != nil {
		t.Fatalf("another session: found %v, %v", found, err)
	}
	if err := os.WriteFile(s.path("claude:s-1"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	var typed *Error
	if _, found, err := s.Find("claude:s-1"); found || !errors.As(err, &typed) || typed.Class != ClassIOError {
		t.Fatalf("unreadable post: found %v, %v", found, err)
	}
}

// The mark of a closed session is written on its post without registering it
// again, and is used once.
func TestSetResumeMarksThePostAndTakeResumeUsesTheMarkOnce(t *testing.T) {
	s := testStore(t)
	stored, err := s.Put(planner())
	if err != nil {
		t.Fatal(err)
	}
	later := Open(s.dir, func() time.Time { return storeNow.Add(time.Hour) })
	marked, err := later.SetResume(stored.Actor, "w1")
	if err != nil || marked.ResumeWorkspace != "w1" || marked.RegisteredAt != stored.RegisteredAt {
		t.Fatalf("marked %+v, %v", marked, err)
	}
	if records, _, err := s.List(); err != nil || len(records) != 1 || records[0] != marked {
		t.Fatalf("list %+v, %v", records, err)
	}
	for _, want := range []string{"w1", ""} {
		got, err := later.TakeResume(stored.Actor, "ply")
		if err != nil || got != want {
			t.Fatalf("took %q, %v, want %q", got, err, want)
		}
	}
	if records, _, err := s.List(); err != nil || len(records) != 1 || records[0] != stored {
		t.Fatalf("list after the mark was taken %+v, %v", records, err)
	}
	if got, err := s.TakeResume("claude:absent", "ply"); err != nil || got != "" {
		t.Fatalf("took %q, %v from a session without a post", got, err)
	}
	if _, err := s.SetResume("claude:absent", "w1"); err == nil {
		t.Fatal("marked a session without a post")
	}
	if _, err := s.SetResume(stored.Actor, "w1\nw2"); err == nil || !strings.Contains(err.Error(), "resume_workspace") {
		t.Fatalf("a workspace of two lines: %v", err)
	}
}

// The mark is taken only while its post is the one newest post with the name
// and has the Project of the delivery: a post registered after the delivery
// read the register, one of the same second, or another Project leaves the
// mark where it is and starts nothing.
func TestTakeResumeTakesTheMarkOnlyOfTheOneNewestPostWithTheName(t *testing.T) {
	other := planner()
	other.Actor = "codex:t-2"
	other.Provider = "codex"
	for name, tc := range map[string]struct {
		later   time.Duration
		marked  bool
		project string
		want    string
	}{
		"the only post":                    {project: "ply", want: "w1"},
		"an older post":                    {later: -time.Hour, project: "ply", want: "w1"},
		"a newer post without the mark":    {later: time.Hour, project: "ply"},
		"a marked post of the same second": {marked: true, project: "ply"},
		"a post of the same second":        {project: "ply"},
		"another Project":                  {later: -time.Hour, project: "other"},
	} {
		t.Run(name, func(t *testing.T) {
			s := testStore(t)
			if _, err := s.Put(planner()); err != nil {
				t.Fatal(err)
			}
			if _, err := s.SetResume(planner().Actor, "w1"); err != nil {
				t.Fatal(err)
			}
			if name != "the only post" {
				at := Open(s.dir, func() time.Time { return storeNow.Add(tc.later) })
				if _, err := at.Put(other); err != nil {
					t.Fatal(err)
				}
				if tc.marked {
					if _, err := s.SetResume(other.Actor, "w2"); err != nil {
						t.Fatal(err)
					}
				}
			}
			got, err := s.TakeResume(planner().Actor, tc.project)
			if err != nil || got != tc.want {
				t.Fatalf("took %q, %v, want %q", got, err, tc.want)
			}
			left := "w1"
			if tc.want != "" {
				left = ""
			}
			if post, _, err := s.Find(planner().Actor); err != nil || post.ResumeWorkspace != left {
				t.Fatalf("post %+v, %v, want the mark %q", post, err, left)
			}
		})
	}
}

// A session someone closed by hand is gone: ClearResume removes a mark an
// earlier close of Ply left, and does nothing to a post without one or to a
// session without a post.
func TestClearResumeRemovesTheMark(t *testing.T) {
	s := testStore(t)
	stored, err := s.Put(planner())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetResume(stored.Actor, "w1"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.ClearResume(stored.Actor); err != nil {
			t.Fatal(err)
		}
		if records, _, err := s.List(); err != nil || len(records) != 1 || records[0] != stored {
			t.Fatalf("list %+v, %v", records, err)
		}
	}
	if err := s.ClearResume("claude:absent"); err != nil {
		t.Fatalf("cleared a session without a post: %v", err)
	}
}

// A session that registers is running, so its post is no longer one to start
// again: hello and a start by Ply clear the mark.
func TestHelloAndAStartClearTheResumeMark(t *testing.T) {
	for name, register := range map[string]func(Store, Record) error{
		"hello":           func(s Store, r Record) error { _, err := s.Hello(r, nil, HelloStart{}); return err },
		"start":           func(s Store, r Record) error { _, err := s.RegisterStart(r, false, ""); return err },
		"start on resume": func(s Store, r Record) error { _, err := s.RegisterStart(r, true, ""); return err },
	} {
		t.Run(name, func(t *testing.T) {
			s := testStore(t)
			if _, err := s.Put(planner()); err != nil {
				t.Fatal(err)
			}
			if _, err := s.SetResume(planner().Actor, "w1"); err != nil {
				t.Fatal(err)
			}
			if err := register(s, planner()); err != nil {
				t.Fatal(err)
			}
			if records, _, err := s.List(); err != nil || len(records) != 1 || records[0].ResumeWorkspace != "" {
				t.Fatalf("list %+v, %v", records, err)
			}
		})
	}
}

func TestRenameAgentRenamesThePostsOfTheProjectAndTheStarterInEveryProject(t *testing.T) {
	s := testStore(t)
	old := "plyapp"
	post := func(session, name, project string, starter *string) Record {
		return Record{Actor: "claude:" + session, Name: name, Role: "planner", Project: project, Repo: "plyapp", Cwd: "/work", Provider: "claude", StartedBy: StartedByPly, StartedByAgent: starter}
	}
	for _, r := range []Record{
		post("s-1", old, "ply", nil),
		post("s-2", "delegate", "ply", &old),
		post("s-3", "helper", "loop", &old),
		post("s-4", old, "loop", nil),
		post("s-5", "ply-plan", "ply", nil),
	} {
		if _, err := s.Put(r); err != nil {
			t.Fatal(err)
		}
	}
	untouched, err := os.ReadFile(s.path("claude:s-5"))
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return storeNow.Add(time.Hour) }
	changed, err := s.RenameAgent("ply", old, "plyapp-utvikling")
	if err != nil || !reflect.DeepEqual(changed, map[string]int{"ply": 2, "loop": 1}) {
		t.Fatalf("changed %v %v", changed, err)
	}
	records, invalid, err := s.List()
	if err != nil || len(invalid) != 0 || len(records) != 5 {
		t.Fatalf("list %+v %+v %v", records, invalid, err)
	}
	starter := func(r Record) string {
		if r.StartedByAgent == nil {
			return ""
		}
		return *r.StartedByAgent
	}
	for i, want := range []struct{ name, starter string }{
		{"plyapp-utvikling", ""}, {"delegate", "plyapp-utvikling"}, {"helper", "plyapp-utvikling"},
		{old, ""}, // the name is renamed only in the posts of the Project
		{"ply-plan", ""},
	} {
		r := records[i]
		if r.Name != want.name || starter(r) != want.starter || r.Repo != "plyapp" || r.RegisteredAt != "2026-12-06T18:00:00Z" {
			t.Errorf("%s: %+v, starter %q", r.Actor, r, starter(r))
		}
	}
	if after, err := os.ReadFile(s.path("claude:s-5")); err != nil || string(after) != string(untouched) {
		t.Fatalf("a post without the name was written: %s %v", after, err)
	}
	if changed, err := s.RenameAgent("ply", old, "plyapp-utvikling"); err != nil || len(changed) != 0 {
		t.Fatalf("repeated: %v %v", changed, err)
	}
}

func TestHelloKeepsTheDirectoryGivenByThePlyStart(t *testing.T) {
	s := testStore(t)
	started := planner()
	started.StartedBy = StartedByPly
	if _, err := s.RegisterStart(started, false, "ABCDEFGHIJKLMNOPQRSTUVWXYZ"); err != nil {
		t.Fatal(err)
	}
	hello := planner()
	hello.Cwd = "/another/directory"
	if got, err := s.Hello(hello, nil, HelloStart{}); err != nil || got.Cwd != started.Cwd {
		t.Fatalf("hello %+v %v", got, err)
	}
}

func TestRetirementOfConfirmedHeadlessSessionsChecksHerdrAndExpectationBeforeDeletion(t *testing.T) {
	store := testStore(t)
	directory := t.TempDir()
	for _, name := range []string{"old", "live", "other"} {
		_, err := store.Put(Record{Actor: "claude:" + name, Provider: "claude", Name: name, Role: "reviewer", Cwd: directory, StartedBy: StartedByAgent})
		if err != nil {
			t.Fatal(err)
		}
	}
	match := func(r Record) bool { return r.Name != "other" }
	rule := RetirementRule{Match: match, Ended: match}
	read := func() Herdr { return Herdr{Agents: []LiveAgent{{Provider: "claude", Session: "live", Pane: "p1"}}} }
	expect := func(group Retirement) error {
		if len(group.Dead) != 1 || group.Dead[0].Name != "old" {
			t.Fatalf("candidate IDs: %+v", group.Dead)
		}
		return nil
	}
	rejected := errors.New("expected another set of IDs")
	for _, trial := range []struct {
		read  func() Herdr
		apply bool
		check func(Retirement) error
		want  error
		old   bool
	}{
		{read, false, expect, nil, true},
		{func() Herdr { return Herdr{Error: "unavailable"} }, true, expect, nil, true},
		{read, true, func(Retirement) error { return rejected }, rejected, true},
		{read, true, expect, nil, false},
	} {
		if _, err := store.CleanAbsent(trial.read, rule, nil, trial.apply, trial.check); !errors.Is(err, trial.want) {
			t.Fatal(err)
		}
		for name, want := range map[string]bool{"old": trial.old, "live": true, "other": true} {
			if _, found, err := store.Find("claude:" + name); err != nil || found != want {
				t.Fatalf("%s found=%t, want %t, %v", name, found, want, err)
			}
		}
	}
}

func TestAbsentPaneDoesNotEndAnotherHeadlessRunWithAMissingDirectory(t *testing.T) {
	store := testStore(t)
	post := planner()
	post.LoopRunID = "other-run"
	post.Cwd = filepath.Join(t.TempDir(), "missing")
	if _, err := store.Put(post); err != nil {
		t.Fatal(err)
	}
	rule := RetirementRule{Match: func(Record) bool { return true }}
	removed, err := store.CleanAbsent(func() Herdr { return Herdr{} }, rule, nil, true, func(Retirement) error { return nil })
	if err != nil || len(removed) != 0 {
		t.Fatalf("clean of another headless run: %+v, %v", removed, err)
	}
}

func TestStartBindingsSinceGivesTheBindingsWrittenFromATimeAndTheOnesAskedFor(t *testing.T) {
	s := testStore(t)
	if got, err := s.StartBindingsSince(time.Time{}, nil); err != nil || len(got) != 0 {
		t.Fatalf("a register without bindings: %+v, %v", got, err)
	}
	const early, asked, late, hidden = "AAAAAAAAAAAAAAAAAAAAAAAAAA", "BBBBBBBBBBBBBBBBBBBBBBBBBB", "CCCCCCCCCCCCCCCCCCCCCCCCCC", "DDDDDDDDDDDDDDDDDDDDDDDDDD"
	file := func(id string) string { return filepath.Join(s.dir, "start-bindings", id) }
	for i, id := range []string{early, asked, late, hidden} {
		session := strings.ToLower(id[:1])
		if _, err := s.RegisterStart(planner().BindStart(session, ""), false, id); err != nil {
			t.Fatal(err)
		}
		at := storeNow.Add(time.Duration(i) * time.Hour)
		if err := os.Chtimes(file(id), at, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(file("not-a-start-id"), []byte("claude:x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file(hidden), 0); err != nil {
		t.Fatal(err)
	}
	read := func() []StartBinding {
		t.Helper()
		got, err := s.StartBindingsSince(storeNow.Add(2*time.Hour), []string{asked})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	want := []StartBinding{
		{Start: asked, Actor: "claude:b", At: storeNow.Add(time.Hour)},
		{Start: late, Actor: "claude:c", At: storeNow.Add(2 * time.Hour)},
		{Start: hidden, At: storeNow.Add(3 * time.Hour), Unread: true},
	}
	equal := func(got []StartBinding) bool {
		for i := range got {
			got[i].At = got[i].At.UTC()
		}
		return reflect.DeepEqual(got, want)
	}
	if got := read(); !equal(got) {
		t.Fatalf("with a binding that cannot be read: %+v", got)
	}
	if err := os.Chmod(file(hidden), 0o600); err != nil {
		t.Fatal(err)
	}
	want[2] = StartBinding{Start: hidden, Actor: "claude:d", At: storeNow.Add(3 * time.Hour)}
	if got := read(); !equal(got) {
		t.Fatalf("readable again with the same time: %+v", got)
	}
	if err := os.WriteFile(file(late), []byte("no actor"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := read(); len(got) != 3 || !got[1].Unread || got[1].Start != late {
		t.Fatalf("a binding that holds no actor: %+v", got)
	}
}

func TestStartBindingsSinceFailsWhenTheBindingsCannotBeListed(t *testing.T) {
	s := testStore(t)
	if _, err := s.RegisterStart(planner(), false, "AAAAAAAAAAAAAAAAAAAAAAAAAA"); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(s.dir, "start-bindings")
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	_, err := s.StartBindingsSince(time.Time{}, nil)
	if chmodErr := os.Chmod(dir, 0o700); err == nil || chmodErr != nil {
		t.Fatalf("bindings that cannot be listed: %v, %v", err, chmodErr)
	}
}

func TestANewStartBindingRemovesExpiredBindingsOfSessionsWithoutAPost(t *testing.T) {
	s := testStore(t)
	const kept, removed, recent, next = "AAAAAAAAAAAAAAAAAAAAAAAAAA", "BBBBBBBBBBBBBBBBBBBBBBBBBB", "CCCCCCCCCCCCCCCCCCCCCCCCCC", "DDDDDDDDDDDDDDDDDDDDDDDDDD"
	file := func(id string) string { return filepath.Join(s.dir, "start-bindings", id) }
	for _, start := range []struct {
		id      string
		session string
		age     time.Duration
	}{{kept, "a", StartBindingsKept + time.Hour}, {removed, "b", StartBindingsKept + time.Hour}, {recent, "c", StartBindingsKept - time.Hour}} {
		if _, err := s.RegisterStart(planner().BindStart(start.session, ""), false, start.id); err != nil {
			t.Fatal(err)
		}
		at := storeNow.Add(-start.age)
		if err := os.Chtimes(file(start.id), at, at); err != nil {
			t.Fatal(err)
		}
	}
	for _, actor := range []string{"claude:b", "claude:c"} {
		if _, err := s.Forget(actor); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.RegisterStart(planner().BindStart("d", ""), false, next); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{kept: true, removed: false, recent: true, next: true} {
		if _, err := os.Stat(file(id)); (err == nil) != want {
			t.Errorf("binding %s present=%t, want %t (%v)", id, err == nil, want, err)
		}
	}
}
