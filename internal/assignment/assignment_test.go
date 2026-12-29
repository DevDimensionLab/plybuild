package assignment

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/storechange"
)

var fixedNow = time.Date(2026, 11, 12, 9, 14, 3, 0, time.FixedZone("CET", 3600))

func testStore(t *testing.T) (Store, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "assignments")
	store := Open(dir)
	store.now = func() time.Time { return fixedNow }
	return store, dir
}

func mustAdd(t *testing.T, s Store, title string) Assignment {
	t.Helper()
	a, err := s.Add(title, "text\n", []string{"ply"}, nil)
	if err != nil {
		t.Fatalf("add %q: %v", title, err)
	}
	return a
}

func writeRaw(t *testing.T, dir, name, contents string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}

func validFile(id string) string {
	return fmt.Sprintf(`{"id":%q,"title":"T","text":"x","created_at":"2026-11-12T09:14:03Z","repos":["ply"]}`, id)
}

func requireClass(t *testing.T, err error, class string) *Error {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Class != class {
		t.Fatalf("error %v, want class %s", err, class)
	}
	if e.Error() != e.Class+": "+e.Detail {
		t.Fatalf("Error() = %q", e.Error())
	}
	return e
}

func requireNoPath(t *testing.T, s Store, err error, more ...string) {
	t.Helper()
	for _, forbidden := range append([]string{s.dir, filepath.Dir(s.dir)}, more...) {
		if strings.Contains(err.Error(), forbidden) {
			t.Fatalf("error %q contains %q", err, forbidden)
		}
	}
}

func requireAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%s exists: %v", path, err)
	}
}

func TestAddFirstInMissingDirectoryRoundTrips(t *testing.T) {
	s, dir := testStore(t)
	text := "Vis repo-tags.\n<b>&</b>\r\nBakgrunn: Task x.\n"
	added, err := s.Add("  Vis repo-tags  ", text, []string{" ply ", "app"}, []string{"backlog", "Web app"})
	if err != nil {
		t.Fatal(err)
	}
	want := Assignment{ID: "ASSIGNMENT-1", Title: "Vis repo-tags", Text: text, CreatedAt: "2026-11-12T08:14:03Z", Repos: []string{"ply", "app"}, Topics: []string{"backlog", "Web app"}}
	if !reflect.DeepEqual(added, want) {
		t.Fatalf("add %+v", added)
	}
	read, err := s.Read("ASSIGNMENT-1")
	if err != nil || !reflect.DeepEqual(read, want) {
		t.Fatalf("read %+v %v", read, err)
	}
	info, err := os.Stat(filepath.Join(dir, "ASSIGNMENT-1.json"))
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("file mode %v %v", info, err)
	}
	contents, _ := os.ReadFile(filepath.Join(dir, "ASSIGNMENT-1.json"))
	if !strings.Contains(string(contents), "<b>&</b>") || !strings.HasSuffix(string(contents), "}\n") {
		t.Fatalf("contents %s", contents)
	}
	noTopics, err := s.Add("T", "x", []string{"ply"}, nil)
	if err != nil || noTopics.Topics != nil {
		t.Fatalf("no topics %+v %v", noTopics, err)
	}
	if contents, _ := os.ReadFile(filepath.Join(dir, "ASSIGNMENT-2.json")); strings.Contains(string(contents), "topics") {
		t.Fatalf("empty topics written: %s", contents)
	}
}

func counterPath(dir string) string { return filepath.Join(dir, ".counter") }

func requireCounter(t *testing.T, dir, want string) {
	t.Helper()
	contents, err := os.ReadFile(counterPath(dir))
	if err != nil || string(contents) != want {
		t.Fatalf("counter %q %v, want %q", contents, err, want)
	}
}

func TestAddNeverReusesTheNumberOfADeletedAssignment(t *testing.T) {
	s, dir := testStore(t)
	mustAdd(t, s, "first")
	mustAdd(t, s, "second")
	for _, name := range []string{"ASSIGNMENT-1.json", "ASSIGNMENT-2.json"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if got := mustAdd(t, s, "third"); got.ID != "ASSIGNMENT-3" {
		t.Fatalf("id %s, want ASSIGNMENT-3", got.ID)
	}
	requireCounter(t, dir, "3\n")
}

func TestAddStartsTheCounterInAStoreWithoutAssignments(t *testing.T) {
	s, dir := testStore(t)
	writeRaw(t, dir, "ASSIGNMENT-01.json", validFile("ASSIGNMENT-1"))
	writeRaw(t, dir, "x.json", "{}")
	writeRaw(t, dir, ".atomicfile-1.tmp", "")
	writeRaw(t, dir, "ASSIGNMENT-7.json.bak", "")
	writeRaw(t, filepath.Join(dir, ".delivery"), "ASSIGNMENT-7.json", "{}")
	if got := mustAdd(t, s, "T"); got.ID != "ASSIGNMENT-1" {
		t.Fatalf("id %s, want ASSIGNMENT-1", got.ID)
	}
	requireCounter(t, dir, "1\n")
}

func TestAddWithoutCounterAmongAssignmentsIsRefused(t *testing.T) {
	for name, setup := range map[string]func(t *testing.T, dir string){
		"readable assignment": func(t *testing.T, dir string) {
			writeRaw(t, dir, "ASSIGNMENT-3.json", validFile("ASSIGNMENT-3"))
		},
		"corrupt assignment": func(t *testing.T, dir string) {
			writeRaw(t, dir, "ASSIGNMENT-5.json", "{broken")
		},
		"directory with an assignment name": func(t *testing.T, dir string) {
			if err := os.MkdirAll(filepath.Join(dir, "ASSIGNMENT-9.json"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, dir := testStore(t)
			setup(t, dir)
			before := snapshotTree(t, dir)
			_, err := s.Add("T", "x", []string{"ply"}, nil)
			if e := requireClass(t, err, ClassInvalid); e.Detail != "the id counter .counter is missing; it must hold the highest ASSIGNMENT number ever given" {
				t.Fatalf("detail %q", e.Detail)
			}
			requireNoPath(t, s, err)
			if changed := diffTrees(before, snapshotTree(t, dir)); len(changed) != 0 {
				t.Fatalf("changed %v", changed)
			}
		})
	}
}

func TestAddRefusesACounterThatIsNotOneNumber(t *testing.T) {
	for _, contents := range []string{"", "\n", "abc\n", "-1\n", "01\n", "1 2\n", "1\n2\n", "1000000000\n", " 4\n"} {
		t.Run(fmt.Sprintf("%q", contents), func(t *testing.T) {
			s, dir := testStore(t)
			writeRaw(t, dir, ".counter", contents)
			_, err := s.Add("T", "x", []string{"ply"}, nil)
			if e := requireClass(t, err, ClassInvalid); e.Detail != "the id counter .counter does not hold one number" {
				t.Fatalf("detail %q", e.Detail)
			}
			requireCounter(t, dir, contents)
			requireAbsent(t, filepath.Join(dir, "ASSIGNMENT-1.json"))
		})
	}
}

func TestAddContinuesFromAHandWrittenCounter(t *testing.T) {
	for contents, want := range map[string]string{"0\n": "ASSIGNMENT-1", "41": "ASSIGNMENT-42", "8220\n": "ASSIGNMENT-8221"} {
		t.Run(fmt.Sprintf("%q", contents), func(t *testing.T) {
			s, dir := testStore(t)
			writeRaw(t, dir, "ASSIGNMENT-7.json", validFile("ASSIGNMENT-7"))
			writeRaw(t, dir, ".counter", contents)
			if got := mustAdd(t, s, "T"); got.ID != want {
				t.Fatalf("id %s, want %s", got.ID, want)
			}
		})
	}
}

func TestAddNeverOverwritesAnAssignmentAheadOfTheCounter(t *testing.T) {
	s, dir := testStore(t)
	writeRaw(t, dir, "ASSIGNMENT-2.json", validFile("ASSIGNMENT-2"))
	writeRaw(t, dir, ".counter", "1\n")
	before := snapshotTree(t, dir)
	_, err := s.Add("T", "x", []string{"ply"}, nil)
	if e := requireClass(t, err, ClassInvalid); e.Detail != "the id counter .counter is behind ASSIGNMENT-2" {
		t.Fatalf("detail %q", e.Detail)
	}
	if changed := diffTrees(before, snapshotTree(t, dir)); len(changed) != 0 {
		t.Fatalf("changed %v", changed)
	}
}

func TestAddExhaustedIDSpace(t *testing.T) {
	s, dir := testStore(t)
	writeRaw(t, dir, ".counter", "999999999\n")
	_, err := s.Add("T", "x", []string{"ply"}, nil)
	if e := requireClass(t, err, ClassIOError); e.Detail != "id space exhausted" {
		t.Fatalf("detail %q", e.Detail)
	}
}

func TestConcurrentAddsGetDistinctIDs(t *testing.T) {
	_, dir := testStore(t)
	const writers = 16
	ids := make(chan string, writers)
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			a, err := Open(dir).Add(fmt.Sprintf("T%d", i), "x", []string{"ply"}, nil)
			if err != nil {
				t.Error(err)
				return
			}
			ids <- a.ID
		}(i)
	}
	wg.Wait()
	close(ids)
	seen := map[string]bool{}
	for id := range ids {
		seen[id] = true
	}
	for n := 1; n <= writers; n++ {
		if !seen[fmt.Sprintf("ASSIGNMENT-%d", n)] {
			t.Fatalf("missing ASSIGNMENT-%d in %v", n, seen)
		}
	}
	list, err := Open(dir).ListAll(Filter{})
	if err != nil || len(list.Items) != writers || len(list.Invalid) != 0 {
		t.Fatalf("list %+v %v", list, err)
	}
}

func TestFailedCounterWriteLeavesNoFileAndKeepsTheNumber(t *testing.T) {
	s, dir := testStore(t)
	mustAdd(t, s, "first")
	failing := s
	failing.replace = func(string, []byte, fs.FileMode) error {
		return &fs.PathError{Op: "rename", Path: filepath.Join(dir, "x"), Err: fs.ErrPermission}
	}
	_, err := failing.Add("second", "secret text", []string{"ply"}, nil)
	requireClass(t, err, ClassIOError)
	requireNoPath(t, s, err, "secret text")
	requireAbsent(t, filepath.Join(dir, "ASSIGNMENT-2.json"))
	if got := mustAdd(t, s, "third"); got.ID != "ASSIGNMENT-2" {
		t.Fatalf("id %s", got.ID)
	}
}

func TestFailedAssignmentWriteLeavesNoFileAndSkipsTheNumber(t *testing.T) {
	s, dir := testStore(t)
	mustAdd(t, s, "first")
	failing := s
	failing.replace = func(path string, contents []byte, mode fs.FileMode) error {
		if path == filepath.Join(dir, "ASSIGNMENT-2.json") {
			return &fs.PathError{Op: "rename", Path: path, Err: fs.ErrPermission}
		}
		return s.replace(path, contents, mode)
	}
	_, err := failing.Add("second", "secret text", []string{"ply"}, nil)
	requireClass(t, err, ClassIOError)
	requireNoPath(t, s, err, "secret text")
	requireAbsent(t, filepath.Join(dir, "ASSIGNMENT-2.json"))
	if got := mustAdd(t, s, "third"); got.ID != "ASSIGNMENT-3" {
		t.Fatalf("id %s", got.ID)
	}
}

func TestLockFailureIsIOErrorWithoutFile(t *testing.T) {
	s, dir := testStore(t)
	s.lock = filelock.Options{Fail: func(op string) error {
		if op == "lock" {
			return errors.New("injected")
		}
		return nil
	}}
	_, err := s.Add("T", "x", []string{"ply"}, nil)
	if e := requireClass(t, err, ClassIOError); e.Detail != "lock assignments" {
		t.Fatalf("detail %q", e.Detail)
	}
	requireAbsent(t, filepath.Join(dir, "ASSIGNMENT-1.json"))
}

func TestAddRejectsInvalidArgumentsWithoutEffect(t *testing.T) {
	long := strings.Repeat("ø", 201)
	repos := func(n int) []string {
		out := []string{}
		for i := 0; i < n; i++ {
			out = append(out, fmt.Sprintf("r%d", i))
		}
		return out
	}
	topics := func(n int) []string {
		out := []string{}
		for i := 0; i < n; i++ {
			out = append(out, fmt.Sprintf("t%d", i))
		}
		return out
	}
	for name, tc := range map[string]struct {
		title, text   string
		repos, topics []string
	}{
		"blank title":          {"  ", "x", []string{"ply"}, nil},
		"two-line title":       {"a\nb", "x", []string{"ply"}, nil},
		"title 201 runes":      {long, "x", []string{"ply"}, nil},
		"blank text":           {"T", " \n\t", []string{"ply"}, nil},
		"text over 64 KiB":     {"T", strings.Repeat("a", 64*1024+1), []string{"ply"}, nil},
		"invalid UTF-8 text":   {"T", "\xff", []string{"ply"}, nil},
		"no repos":             {"T", "x", nil, nil},
		"33 repos":             {"T", "x", repos(33), nil},
		"invalid repo":         {"T", "x", []string{"Ply"}, nil},
		"duplicate repo":       {"T", "x", []string{"ply", " ply"}, nil},
		"duplicate topic":      {"T", "x", []string{"ply"}, []string{"Web", "web"}},
		"33 topics":            {"T", "x", []string{"ply"}, topics(33)},
		"control in topic":     {"T", "x", []string{"ply"}, []string{"a\tb"}},
		"blank topic":          {"T", "x", []string{"ply"}, []string{" "}},
		"topic over 100 runes": {"T", "x", []string{"ply"}, []string{strings.Repeat("t", 101)}},
	} {
		t.Run(name, func(t *testing.T) {
			s, dir := testStore(t)
			_, err := s.Add(tc.title, tc.text, tc.repos, tc.topics)
			requireClass(t, err, ClassInvalidArguments)
			requireAbsent(t, dir)
		})
	}
	s, _ := testStore(t)
	if _, err := s.Add(strings.Repeat("ø", 200), strings.Repeat("a", 64*1024), repos(32), topics(32)); err != nil {
		t.Fatalf("limits: %v", err)
	}
	relative := Open("assignments")
	_, err := relative.Add("T", "x", []string{"ply"}, nil)
	requireClass(t, err, ClassInvalidArguments)
	requireAbsent(t, "assignments")
}

func TestReadNotFoundAndInvalidID(t *testing.T) {
	s, dir := testStore(t)
	_, err := s.Read("ASSIGNMENT-1")
	if e := requireClass(t, err, ClassNotFound); e.Detail != "ASSIGNMENT-1" {
		t.Fatalf("detail %q", e.Detail)
	}
	requireAbsent(t, dir)
	mustAdd(t, s, "T")
	_, err = s.Read("ASSIGNMENT-2")
	requireClass(t, err, ClassNotFound)
	for _, id := range []string{"ASSIGNMENT-01", "ASSIGNMENT-0", "assignment-1", "ASSIGNMENT-1.json", "../ASSIGNMENT-1", "ASSIGNMENT-1234567890"} {
		_, err := s.Read(id)
		if e := requireClass(t, err, ClassInvalidArguments); e.Detail != "invalid assignment id" {
			t.Fatalf("%s: detail %q", id, e.Detail)
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, ".lock")); err != nil {
		t.Fatalf("lock from add: %v", err)
	}
}

func TestReadRejectsInvalidFiles(t *testing.T) {
	const secret = "hemmelig-innhold"
	valid := func(edit func(string) string) string { return edit(validFile("ASSIGNMENT-1")) }
	replace := func(old, new string) func(string) string {
		return func(s string) string { return strings.Replace(s, old, new, 1) }
	}
	for name, tc := range map[string]struct {
		contents string
		detail   string
	}{
		"unknown field":    {valid(replace(`"repos"`, `"`+secret+`":1,"repos"`)), "unknown field"},
		"id differs":       {validFile("ASSIGNMENT-2"), "id does not match file name"},
		"trailing data":    {validFile("ASSIGNMENT-1") + "{}", "data after JSON value"},
		"syntax":           {`{"id":` + secret, "invalid JSON"},
		"wrong type":       {valid(replace(`"title":"T"`, `"title":7`)), "invalid JSON"},
		"missing title":    {valid(replace(`"title":"T",`, ``)), "missing title"},
		"missing text":     {valid(replace(`"text":"x",`, ``)), "missing text"},
		"missing created":  {valid(replace(`"created_at":"2026-11-12T09:14:03Z",`, ``)), "missing created_at"},
		"missing repos":    {valid(replace(`,"repos":["ply"]`, ``)), "missing repos"},
		"case-folded key":  {valid(replace(`"text":"x"`, `"TEXT":"x"`)), "unknown field"},
		"duplicate key":    {valid(replace(`"text":"x"`, `"text":"x","text":"y"`)), "duplicate field"},
		"local time":       {valid(replace(`09:14:03Z`, `10:14:03+01:00`)), "invalid created_at"},
		"untrimmed title":  {valid(replace(`"title":"T"`, `"title":" T"`)), "invalid title"},
		"blank text":       {valid(replace(`"text":"x"`, `"text":" "`)), "invalid text"},
		"duplicate repos":  {valid(replace(`["ply"]`, `["ply","ply"]`)), "invalid repos"},
		"empty repos":      {valid(replace(`["ply"]`, `[]`)), "invalid repos"},
		"invalid topic":    {valid(replace(`["ply"]`, `["ply"],"topics":[" x"]`)), "invalid topics"},
		"duplicate topics": {valid(replace(`["ply"]`, `["ply"],"topics":["A","a"]`)), "invalid topics"},
	} {
		t.Run(name, func(t *testing.T) {
			s, dir := testStore(t)
			writeRaw(t, dir, "ASSIGNMENT-1.json", tc.contents)
			_, err := s.Read("ASSIGNMENT-1")
			if e := requireClass(t, err, ClassInvalid); e.Detail != tc.detail {
				t.Fatalf("detail %q, want %q", e.Detail, tc.detail)
			}
			requireNoPath(t, s, err, secret)
		})
	}
	t.Run("symlink", func(t *testing.T) {
		s, dir := testStore(t)
		writeRaw(t, dir, "target", validFile("ASSIGNMENT-1"))
		if err := os.Symlink(filepath.Join(dir, "target"), filepath.Join(dir, "ASSIGNMENT-1.json")); err != nil {
			t.Fatal(err)
		}
		_, err := s.Read("ASSIGNMENT-1")
		if e := requireClass(t, err, ClassInvalid); e.Detail != "not a regular file" {
			t.Fatalf("detail %q", e.Detail)
		}
		requireNoPath(t, s, err)
	})
	t.Run("too large", func(t *testing.T) {
		s, dir := testStore(t)
		big := strings.Replace(validFile("ASSIGNMENT-1"), `"x"`, `"`+strings.Repeat("a", 1<<20)+`"`, 1)
		writeRaw(t, dir, "ASSIGNMENT-1.json", big)
		_, err := s.Read("ASSIGNMENT-1")
		if e := requireClass(t, err, ClassInvalid); e.Detail != "file too large" {
			t.Fatalf("detail %q", e.Detail)
		}
	})
}

func TestListOrdersNumericallyAndReportsInvalidFiles(t *testing.T) {
	s, dir := testStore(t)
	for _, n := range []int{11, 2, 10} {
		id := fmt.Sprintf("ASSIGNMENT-%d", n)
		writeRaw(t, dir, id+".json", validFile(id))
	}
	writeRaw(t, dir, "ASSIGNMENT-3.json", "{broken")
	writeRaw(t, dir, "notes.json", validFile("ASSIGNMENT-4"))
	writeRaw(t, filepath.Join(dir, archiveDir), "notes.json", "{}")
	writeRaw(t, dir, ".atomicfile-1.tmp", "")
	writeRaw(t, dir, ".hidden.json", "")
	writeRaw(t, dir, "README.md", "")
	writeRaw(t, dir, ".lock", "")
	result, err := s.ListAll(Filter{})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, item := range result.Items {
		ids = append(ids, item.ID)
	}
	if !reflect.DeepEqual(ids, []string{"ASSIGNMENT-2", "ASSIGNMENT-10", "ASSIGNMENT-11"}) {
		t.Fatalf("ids %v", ids)
	}
	want := []InvalidFile{
		{File: "ASSIGNMENT-3.json", Error: "invalid JSON"},
		{File: "archive/notes.json", Error: "invalid file name"},
		{File: "notes.json", Error: "invalid file name"},
	}
	if !reflect.DeepEqual(result.Invalid, want) {
		t.Fatalf("invalid %+v", result.Invalid)
	}
	if got := result.Items[0]; got.Title != "T" || got.CreatedAt != "2026-11-12T09:14:03Z" || !reflect.DeepEqual(got.Repos, []string{"ply"}) {
		t.Fatalf("summary %+v", got)
	}
}

func TestListMissingDirectoryIsEmpty(t *testing.T) {
	s, dir := testStore(t)
	result, err := s.ListAll(Filter{})
	if err != nil || result.Items == nil || result.Invalid == nil || len(result.Items)+len(result.Invalid) != 0 {
		t.Fatalf("list %+v %v", result, err)
	}
	requireAbsent(t, dir)
}

func TestAddMessageStoresRecipientAndSender(t *testing.T) {
	s, dir := testStore(t)
	added, err := s.AddMessage("Spørsmål om plan", "text\n", []string{"ply"}, nil, "ply-planner", "plyapp-plan")
	if err != nil {
		t.Fatal(err)
	}
	if added.To != "ply-planner" || added.From != "plyapp-plan" {
		t.Fatalf("added %+v", added)
	}
	read, err := s.Read(added.ID)
	if err != nil || !reflect.DeepEqual(read, added) {
		t.Fatalf("read %+v, %v", read, err)
	}
	listed, err := s.ListAll(Filter{})
	if err != nil || len(listed.Items) != 1 || listed.Items[0].To != "ply-planner" || listed.Items[0].From != "plyapp-plan" {
		t.Fatalf("list %+v, %v", listed, err)
	}
	// An Assignment without a recipient keeps the file it always had.
	plain := mustAdd(t, s, "Vanlig")
	raw, err := os.ReadFile(filepath.Join(dir, plain.ID+".json"))
	if err != nil || strings.Contains(string(raw), `"to"`) || strings.Contains(string(raw), `"from"`) {
		t.Fatalf("plain file %s, %v", raw, err)
	}
}

func TestAddMessageRefusesBeforeItWrites(t *testing.T) {
	for name, tc := range map[string]struct{ title, to, from string }{
		"control character in title": {"a\tb", "ply-planner", "plyapp-plan"},
		"escape in title":            {"a\x1b[2Jb", "ply-planner", "plyapp-plan"},
		"no recipient":               {"title", "", "plyapp-plan"},
		"no sender":                  {"title", "ply-planner", ""},
		"recipient on two lines":     {"title", "a\nb", "plyapp-plan"},
		"sender with control":        {"title", "ply-planner", "a\x07"},
	} {
		t.Run(name, func(t *testing.T) {
			s, dir := testStore(t)
			_, err := s.AddMessage(tc.title, "text\n", []string{"ply"}, nil, tc.to, tc.from)
			var e *Error
			if !errors.As(err, &e) || e.Class != ClassInvalidArguments {
				t.Fatalf("error %v", err)
			}
			if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("directory was created: %v", err)
			}
		})
	}
	// Without a recipient a title may still hold a tab, as before.
	s, _ := testStore(t)
	if _, err := s.Add("a\tb", "text\n", []string{"ply"}, nil); err != nil {
		t.Fatal(err)
	}
}

func TestReadRefusesHalfAMessage(t *testing.T) {
	for name, fields := range map[string]string{
		"to without from":  `"title": "x", "to": "ply-planner"`,
		"from without to":  `"title": "x", "from": "plyapp-plan"`,
		"empty to":         `"title": "x", "to": "", "from": "plyapp-plan"`,
		"control in to":    `"title": "x", "to": "a\u0007", "from": "plyapp-plan"`,
		"control in title": `"title": "a\tb", "to": "ply-planner", "from": "plyapp-plan"`,
	} {
		t.Run(name, func(t *testing.T) {
			s, dir := testStore(t)
			writeRaw(t, dir, "ASSIGNMENT-1.json", `{"id": "ASSIGNMENT-1", "text": "x", "created_at": "2026-11-12T08:14:03Z", "repos": ["ply"], `+fields+`}`)
			_, err := s.Read("ASSIGNMENT-1")
			var e *Error
			if !errors.As(err, &e) || e.Class != ClassInvalid {
				t.Fatalf("error %v", err)
			}
		})
	}
}

func TestAddWithRefsRoundTripsInOrder(t *testing.T) {
	s, dir := testStore(t)
	refs := []string{"ASSIGNMENT-621", "plyapp:ASSIGNMENT-12", "PLAN-352 c3", "backlog:20261208-ddb72c6e", "publication:review/20261208t202348855z-4549655d"}
	added, err := s.Add("T", "x", []string{"ply"}, nil, append([]string{"  " + refs[0] + " "}, refs[1:]...)...)
	if err != nil || !reflect.DeepEqual(added.Refs, refs) {
		t.Fatalf("add %+v %v", added, err)
	}
	read, err := s.Read(added.ID)
	if err != nil || !reflect.DeepEqual(read, added) {
		t.Fatalf("read %+v %v", read, err)
	}
	message, err := s.AddMessage("M", "x", []string{"ply"}, nil, "ply-planner", "plyapp-plan", "ASSIGNMENT-1")
	if err != nil || !reflect.DeepEqual(message.Refs, []string{"ASSIGNMENT-1"}) {
		t.Fatalf("message %+v %v", message, err)
	}
	listed, err := s.ListAll(Filter{})
	if err != nil || len(listed.Items) != 2 || !reflect.DeepEqual(listed.Items[0].Refs, refs) || !reflect.DeepEqual(listed.Items[1].Refs, []string{"ASSIGNMENT-1"}) {
		t.Fatalf("list %+v %v", listed, err)
	}
	// An Assignment without refs keeps exactly the file it always had.
	plain, err := s.Add("Vanlig", "x", []string{"ply"}, []string{"web"})
	if err != nil || plain.Refs != nil {
		t.Fatalf("plain %+v %v", plain, err)
	}
	want := "{\n  \"id\": \"ASSIGNMENT-3\",\n  \"title\": \"Vanlig\",\n  \"text\": \"x\",\n  \"created_at\": \"2026-11-12T08:14:03Z\",\n  \"repos\": [\n    \"ply\"\n  ],\n  \"topics\": [\n    \"web\"\n  ]\n}\n"
	if raw, err := os.ReadFile(filepath.Join(dir, plain.ID+".json")); err != nil || string(raw) != want {
		t.Fatalf("plain file %s, %v", raw, err)
	}
}

func TestAddRejectsInvalidRefsWithoutEffect(t *testing.T) {
	many := func(n int) []string {
		out := []string{}
		for i := 0; i < n; i++ {
			out = append(out, fmt.Sprintf("PLAN-%d", i))
		}
		return out
	}
	for name, refs := range map[string][]string{
		"blank":          {" "},
		"empty":          {""},
		"two lines":      {"a\nb"},
		"control":        {"a\x1b[2Jb"},
		"tab":            {"a\tb"},
		"invalid UTF-8":  {"\xff"},
		"201 characters": {strings.Repeat("ø", 201)},
		"duplicate":      {"PLAN-1", " PLAN-1"},
		"33 refs":        many(33),
	} {
		t.Run(name, func(t *testing.T) {
			s, dir := testStore(t)
			_, err := s.Add("T", "x", []string{"ply"}, nil, refs...)
			if e := requireClass(t, err, ClassInvalidArguments); !strings.HasPrefix(e.Detail, "refs must be ") {
				t.Fatalf("detail %q", e.Detail)
			}
			_, err = s.AddMessage("T", "x", []string{"ply"}, nil, "ply-planner", "plyapp-plan", refs...)
			requireClass(t, err, ClassInvalidArguments)
			requireAbsent(t, dir)
		})
	}
	s, _ := testStore(t)
	limits := append(many(31), strings.Repeat("ø", 200))
	if added, err := s.Add("T", "x", []string{"ply"}, nil, limits...); err != nil || len(added.Refs) != 32 {
		t.Fatalf("limits: %v", err)
	}
	// Refs differing only in case are different references.
	if _, err := s.Add("T", "x", []string{"ply"}, nil, "plan-1", "PLAN-1"); err != nil {
		t.Fatal(err)
	}
}

func TestReadFilesWithAndWithoutRefs(t *testing.T) {
	withRefs := func(refs string) string {
		return strings.Replace(validFile("ASSIGNMENT-1"), `["ply"]`, `["ply"],"refs":`+refs, 1)
	}
	s, dir := testStore(t)
	writeRaw(t, dir, "ASSIGNMENT-1.json", validFile("ASSIGNMENT-1"))
	if a, err := s.Read("ASSIGNMENT-1"); err != nil || a.Refs != nil {
		t.Fatalf("without refs %+v %v", a, err)
	}
	for contents, want := range map[string][]string{
		withRefs(`["ASSIGNMENT-621","PLAN-352 c3"]`): {"ASSIGNMENT-621", "PLAN-352 c3"},
		withRefs(`[]`): nil,
	} {
		writeRaw(t, dir, "ASSIGNMENT-1.json", contents)
		if a, err := s.Read("ASSIGNMENT-1"); err != nil || !reflect.DeepEqual(a.Refs, want) {
			t.Fatalf("%s: %+v %v", contents, a, err)
		}
	}
	// The reader is as strict as before: refs is known, anything else is not.
	for name, tc := range map[string]struct{ contents, detail string }{
		"unknown field beside refs": {strings.Replace(withRefs(`["PLAN-1"]`), `"refs"`, `"reply_to":"x","refs"`, 1), "unknown field"},
		"case-folded refs":          {strings.Replace(withRefs(`["PLAN-1"]`), `"refs"`, `"Refs"`, 1), "unknown field"},
		"duplicate refs key":        {withRefs(`["PLAN-1"],"refs":["PLAN-2"]`), "duplicate field"},
		"refs of wrong type":        {withRefs(`"PLAN-1"`), "invalid JSON"},
		"blank ref":                 {withRefs(`[""]`), "invalid refs"},
		"untrimmed ref":             {withRefs(`[" PLAN-1"]`), "invalid refs"},
		"two-line ref":              {withRefs(`["a\nb"]`), "invalid refs"},
		"duplicate ref":             {withRefs(`["PLAN-1","PLAN-1"]`), "invalid refs"},
		"ref over 200 characters":   {withRefs(`["` + strings.Repeat("a", 201) + `"]`), "invalid refs"},
	} {
		t.Run(name, func(t *testing.T) {
			s, dir := testStore(t)
			writeRaw(t, dir, "ASSIGNMENT-1.json", tc.contents)
			_, err := s.Read("ASSIGNMENT-1")
			if e := requireClass(t, err, ClassInvalid); e.Detail != tc.detail {
				t.Fatalf("detail %q, want %q", e.Detail, tc.detail)
			}
		})
	}
}

// An order carries the owner's card and the option that is the yes; both are
// stored once and read back, and a file without them has none.
func TestAddWithApprovalRoundTrips(t *testing.T) {
	s, dir := testStore(t)
	approval := &Approval{QuestionID: "hiq_00000000000000000000000000000001", OptionID: "godta", AnsweredAt: "2026-12-01T12:00:00Z"}
	added, err := s.WithApproval(approval).AddMessage("Bygg B3", "text\n", []string{"ply"}, nil, "ply-planner", "plyapp-plan")
	if err != nil || !reflect.DeepEqual(added.Approval, approval) {
		t.Fatalf("add %+v %v", added, err)
	}
	read, err := s.Read("ASSIGNMENT-1")
	if err != nil || !reflect.DeepEqual(read, added) {
		t.Fatalf("read %+v %v, want %+v", read, err, added)
	}
	contents, err := os.ReadFile(filepath.Join(dir, "ASSIGNMENT-1.json"))
	if err != nil || !strings.Contains(string(contents), `"approval": {
    "question_id": "hiq_00000000000000000000000000000001",
    "option_id": "godta",
    "answered_at": "2026-12-01T12:00:00Z",
    "comment": null
  }`) {
		t.Fatalf("file %s %v", contents, err)
	}
	plain := mustAdd(t, s, "Uten kort")
	if plain.Approval != nil {
		t.Fatalf("approval %+v on an Assignment added without one", plain.Approval)
	}
	if contents, _ := os.ReadFile(filepath.Join(dir, "ASSIGNMENT-2.json")); strings.Contains(string(contents), "approval") {
		t.Fatalf("file %s", contents)
	}
}

func TestApprovalIsValidatedBeforeAnyWriteAndOnRead(t *testing.T) {
	s, dir := testStore(t)
	for name, approval := range map[string]Approval{
		"no question":       {OptionID: "godta"},
		"no option":         {QuestionID: "hiq_1"},
		"two-line question": {QuestionID: "hiq_1\nx", OptionID: "godta"},
		"long option":       {QuestionID: "hiq_1", OptionID: strings.Repeat("a", 201)},
	} {
		_, err := s.WithApproval(&approval).Add("T", "text\n", []string{"ply"}, nil)
		if requireClass(t, err, ClassInvalidArguments); t.Failed() {
			t.Fatal(name)
		}
		requireAbsent(t, filepath.Join(dir, "ASSIGNMENT-1.json"))
	}
	for name, field := range map[string]string{
		"not an object":       `"approval":"hiq_1"`,
		"missing answer time": `"approval":{"question_id":"hiq_1","option_id":"godta"}`,
		"empty option":        `"approval":{"question_id":"hiq_1","option_id":""}`,
		"unknown member":      `"approval":{"question_id":"hiq_1","option_id":"godta","extra":1}`,
	} {
		writeRaw(t, dir, "ASSIGNMENT-1.json", strings.Replace(validFile("ASSIGNMENT-1"), "}", ","+field+"}", 1))
		if _, err := s.Read("ASSIGNMENT-1"); err == nil {
			t.Fatalf("%s was read", name)
		} else {
			requireClass(t, err, ClassInvalid)
		}
	}
}

func TestRenamePartyRewritesToAndFromOfMessagesThatAreNotDone(t *testing.T) {
	s, dir := lifecycleStore(t, 0)
	message := func(to, from string) string {
		t.Helper()
		a, err := s.AddMessage("plyapp viser feil", "plyapp må rettes\n", []string{"plyapp"}, []string{"plyapp"}, to, from, "plyapp")
		if err != nil {
			t.Fatal(err)
		}
		return a.ID
	}
	toOld, fromOld, doneID, others := message("plyapp", "ply-plan"), message("ply-plan", "plyapp"), message("plyapp", "ply-plan"), message("ply-plan", "owner")
	work := mustAdd(t, s, "plyapp")
	if _, err := s.Take(fromOld, 0, "claude:s-1"); err != nil {
		t.Fatal(err)
	}
	taken, err := s.Take(doneID, 0, "plyapp")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Done(doneID, taken.Holder.Claim); err != nil {
		t.Fatal(err)
	}
	// A stored reply keeps its reply revision.
	reply := "ASSIGNMENT-6"
	writeRaw(t, dir, reply+".json", `{
  "id": "ASSIGNMENT-6",
  "title": "Svar",
  "text": "svar\n",
  "created_at": "2026-11-12T08:14:03Z",
  "repos": [
    "plyapp"
  ],
  "to": "ply-plan",
  "from": "plyapp",
  "refs": [
    "ASSIGNMENT-1"
  ],
  "reply_revision": 1
}
`)
	read := func(id string) string {
		t.Helper()
		path := filepath.Join(dir, id+".json")
		if id == doneID {
			path = filepath.Join(dir, archiveDir, id+".json")
		}
		contents, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(contents)
	}
	before := map[string]string{}
	for _, id := range []string{toOld, fromOld, doneID, others, work.ID, reply} {
		before[id] = read(id)
	}
	lifecycles := map[string]string{fromOld: fileHash(t, recordPath(dir, fromOld)), doneID: fileHash(t, recordPath(dir, doneID))}

	changed, err := s.RenameParty("plyapp", "plyapp-utvikling")
	if err != nil || changed != 3 {
		t.Fatalf("changed %d %v", changed, err)
	}
	// Only to and from change; title, text, repos, topics and refs keep the same string.
	want := map[string]string{
		toOld:   strings.Replace(before[toOld], `"to": "plyapp"`, `"to": "plyapp-utvikling"`, 1),
		fromOld: strings.Replace(before[fromOld], `"from": "plyapp"`, `"from": "plyapp-utvikling"`, 1),
		reply:   strings.Replace(before[reply], `"from": "plyapp"`, `"from": "plyapp-utvikling"`, 1),
	}
	for id, contents := range before {
		expected, renamed := want[id]
		if !renamed {
			expected = contents
		} else if expected == contents {
			t.Fatalf("%s does not name the agent: %s", id, contents)
		}
		if got := read(id); got != expected {
			t.Errorf("%s = %s, want %s", id, got, expected)
		}
	}
	for id, hash := range lifecycles {
		if fileHash(t, recordPath(dir, id)) != hash {
			t.Errorf("lifecycle of %s was written", id)
		}
	}
	if l, err := s.Lifecycle(fromOld); err != nil || l.State != StateTaken || l.Holder.Actor != "claude:s-1" {
		t.Fatalf("taken message %+v %v", l, err)
	}
	if a, err := s.Read(reply); err != nil || a.From != "plyapp-utvikling" || a.replyRevision != 1 {
		t.Fatalf("reply %+v %v", a, err)
	}
	if changed, err := s.RenameParty("plyapp", "plyapp-utvikling"); err != nil || changed != 0 {
		t.Fatalf("repeated: %d %v", changed, err)
	}
}

func TestRenamePartyWithoutAssignmentsChangesAndCreatesNothing(t *testing.T) {
	s, dir := testStore(t)
	if changed, err := s.RenameParty("plyapp", "plyapp-utvikling"); err != nil || changed != 0 {
		t.Fatalf("changed %d %v", changed, err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("assignments directory: %v", err)
	}
}

// AddMessageUnlessOpen gives the open message with the same recipient,
// sender and ref instead of a new one; after done, or for another recipient,
// sender or ref, it adds one.
func TestAddMessageUnlessOpenAddsOnlyWhenNoneIsOpen(t *testing.T) {
	s, _ := lifecycleStore(t, 2) // ASSIGNMENT-1 and -2 are no messages
	add := func(to, from, ref string) (Assignment, bool) {
		t.Helper()
		a, created, err := s.AddMessageUnlessOpen("T", "text", []string{"repo"}, to, from, ref)
		if err != nil {
			t.Fatal(err)
		}
		return a, created
	}
	first, created := add("b-plan", "ply:x", "x:b")
	if !created || first.ID != "ASSIGNMENT-3" || first.To != "b-plan" || first.From != "ply:x" || !reflect.DeepEqual(first.Refs, []string{"x:b"}) {
		t.Fatalf("first %+v %v", first, created)
	}
	if again, created := add("b-plan", "ply:x", "x:b"); created || again.ID != first.ID {
		t.Fatalf("again %+v %v", again, created)
	}
	for _, other := range [][3]string{{"b-dev", "ply:x", "x:b"}, {"b-plan", "ply:y", "x:b"}, {"b-plan", "ply:x", "x:c"}} {
		if a, created := add(other[0], other[1], other[2]); !created || a.ID == first.ID {
			t.Fatalf("%v: %+v %v", other, a, created)
		}
	}
	taken, err := s.Take(first.ID, 0, "claude:s")
	if err != nil {
		t.Fatal(err)
	}
	if again, created := add("b-plan", "ply:x", "x:b"); created || again.ID != first.ID {
		t.Fatalf("taken %+v %v", again, created)
	}
	if _, err := s.Done(first.ID, taken.Holder.Claim); err != nil {
		t.Fatal(err)
	}
	if next, created := add("b-plan", "ply:x", "x:b"); !created || next.ID != "ASSIGNMENT-7" {
		t.Fatalf("after done %+v %v", next, created)
	}
}

// With several refs a message is open only with all of them: the same first
// ref with another second ref adds one, and the refs are stored.
func TestAddMessageUnlessOpenNeedsAllRefs(t *testing.T) {
	s, _ := lifecycleStore(t, 0)
	first, created, err := s.AddMessageUnlessOpen("T", "text", []string{"repo"}, "b-plan", "ply:x", "x:b", "session:1")
	if err != nil || !created || !reflect.DeepEqual(first.Refs, []string{"x:b", "session:1"}) {
		t.Fatalf("first %+v %v %v", first, created, err)
	}
	if again, created, err := s.AddMessageUnlessOpen("T", "text", []string{"repo"}, "b-plan", "ply:x", "x:b", "session:1"); err != nil || created || again.ID != first.ID {
		t.Fatalf("again %+v %v %v", again, created, err)
	}
	if other, created, err := s.AddMessageUnlessOpen("T", "text", []string{"repo"}, "b-plan", "ply:x", "x:b", "session:2"); err != nil || !created || other.ID == first.ID {
		t.Fatalf("another session %+v %v %v", other, created, err)
	}
}

// Two overlapping calls add one message: the second, which reaches the lock
// while the first is storing, finds the first one under the lock.
func TestAddMessageUnlessOpenLooksAndAddsUnderOneLock(t *testing.T) {
	s, _ := testStore(t)
	second := s
	reached := make(chan struct{})
	var once sync.Once
	second.lock.Fail = func(op string) error {
		if op == "lock" {
			once.Do(func() { close(reached) })
		}
		return nil
	}
	type outcome struct {
		a       Assignment
		created bool
		err     error
	}
	done := make(chan outcome, 1)
	first := s
	started := false
	first.replace = func(path string, raw []byte, mode fs.FileMode) error {
		if !started {
			started = true
			go func() {
				a, created, err := second.AddMessageUnlessOpen("T", "text", []string{"repo"}, "b-plan", "ply:x", "x:b")
				done <- outcome{a, created, err}
			}()
			<-reached
		}
		return s.replace(path, raw, mode)
	}
	a, created, err := first.AddMessageUnlessOpen("T", "text", []string{"repo"}, "b-plan", "ply:x", "x:b")
	if err != nil || !created || a.ID != "ASSIGNMENT-1" {
		t.Fatalf("first %+v %v %v", a, created, err)
	}
	other := <-done
	if other.err != nil || other.created || other.a.ID != "ASSIGNMENT-1" {
		t.Fatalf("second %+v", other)
	}
	if list, err := s.ListAll(Filter{}); err != nil || len(list.Items) != 1 {
		t.Fatalf("stored %+v %v", list, err)
	}
}

func TestNewAssignmentBecomesVisibleBeforeItsChangeMarker(t *testing.T) {
	store, dir := testStore(t)
	mustAdd(t, store, "First")
	marker := func() string {
		t.Helper()
		value, err := storechange.Read(dir)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	list := func() []ViewItem {
		t.Helper()
		result, err := store.ListAll(Filter{})
		if err != nil || len(result.Invalid) != 0 {
			t.Fatalf("list: %+v, %v", result, err)
		}
		return result.Items
	}
	previous := marker()
	replace := store.replace
	store.replace = func(path string, contents []byte, mode fs.FileMode) error {
		if filepath.Base(path) != counterName {
			if seen := marker(); seen != previous {
				t.Errorf("marker changed before the new row was written: %q to %q", previous, seen)
			}
			if rows := list(); len(rows) != 1 || rows[0].ID != "ASSIGNMENT-1" {
				t.Fatalf("list before row write: %+v", rows)
			}
		}
		return replace(path, contents, mode)
	}
	added := mustAdd(t, store, "Second")
	if marker() == previous {
		t.Error("the visible new row did not change the marker")
	}
	if rows := list(); len(rows) != 2 || (rows[0].ID != added.ID && rows[1].ID != added.ID) {
		t.Fatalf("list after the new marker: %+v", rows)
	}
}
