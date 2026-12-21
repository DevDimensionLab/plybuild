package githubprs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devdimensionlab/plybuild/internal/adapter/process"
	"github.com/devdimensionlab/plybuild/internal/ghapi"
	"github.com/devdimensionlab/plybuild/internal/testutil"
)

func TestMain(m *testing.M) { os.Exit(testutil.Isolate(m)) }

type reply struct {
	stdout string
	code   int
	err    error
}

// fakeGH answers a search from its fixture, or a details call from the
// requested IDs. IDs with no node are refused as SAML refuses them.
type fakeGH struct {
	replies   map[string]reply
	nodes     map[string]string
	deadlines []time.Duration
	restCalls [][]string
	graphql   string
	graphqls  []string
	// calls answers the nth GraphQL call (from 1) instead of nodes; onCall runs before each.
	calls  map[int]reply
	onCall func(n int)
}

var askedIDs = regexp.MustCompile(`ids:\[([^\]]*)\]`)

func (f *fakeGH) answer(query string) reply {
	m := askedIDs.FindStringSubmatch(query)
	nodes, errs := []string{}, []string{}
	for i, id := range strings.Split(m[1], ",") {
		if id == "" {
			continue
		}
		if n, ok := f.nodes[strings.Trim(id, `"`)]; ok {
			nodes = append(nodes, n)
		} else {
			nodes = append(nodes, "null")
			errs = append(errs, fmt.Sprintf(`{"type":"FORBIDDEN","path":["nodes",%d],"extensions":{"saml_failure":true}}`, i))
		}
	}
	r := reply{stdout: `{"data":{"viewer":{"login":"me"},"nodes":[` + strings.Join(nodes, ",") + `]}`}
	if len(errs) > 0 {
		r.code, r.stdout = 1, r.stdout+`,"errors":[`+strings.Join(errs, ",")+`]`
	}
	r.stdout += "}"
	return r
}

func (f *fakeGH) Run(c process.Command) error {
	if c.Name != "gh" || c.Context == nil {
		return fmt.Errorf("unexpected command %s %q", c.Name, c.Args)
	}
	deadline, _ := c.Context.Deadline()
	f.deadlines = append(f.deadlines, time.Until(deadline).Round(time.Second))
	var r reply
	var ok bool
	switch {
	case len(c.Args) > 5 && c.Args[0] == "api" && c.Args[3] == "search/issues":
		f.restCalls = append(f.restCalls, c.Args)
		r, ok = f.replies[c.Args[5]]
	case len(c.Args) < 4 || c.Args[0] != "api" || c.Args[1] != "graphql":
		return fmt.Errorf("unexpected gh arguments %q", c.Args)
	case strings.Contains(c.Args[3], "search("):
		r, ok = f.replies["search"]
		if !ok {
			r, ok = searchResponse(f.replies), true
		}
	default:
		f.graphqls = append(f.graphqls, c.Args[3])
		if f.onCall != nil {
			f.onCall(len(f.graphqls))
		}
		r, ok = f.calls[len(f.graphqls)]
		if !ok && f.nodes != nil {
			r, ok = f.answer(c.Args[3]), true
		}
		if !ok {
			r, ok = f.replies["graphql"]
		}
	}
	f.graphql = c.Args[3]
	if !ok {
		return fmt.Errorf("no reply for %q", c.Args)
	}
	var payload struct{ Status string }
	_ = json.Unmarshal([]byte(r.stdout), &payload)
	status := payload.Status
	if status == "" {
		status = "200"
	}
	if r.stdout != "" {
		fmt.Fprintf(c.Stdout, "HTTP/2.0 %s Test\n\r\n%s", status, r.stdout)
	}
	if r.err != nil {
		return r.err
	}
	if r.code != 0 {
		return exec.Command("/bin/sh", "-c", fmt.Sprintf("exit %d", r.code)).Run()
	}
	return nil
}

func item(id, repo string, number int, author string) string {
	return fmt.Sprintf(`{"id":%q,"number":%d,"title":"T%d","url":"https://github.com/%s/pull/%d","author":{"login":%q},"isDraft":false,`+
		`"createdAt":"2026-11-0%dT00:00:00Z","updatedAt":"2026-11-2%dT00:00:00Z","repository":{"nameWithOwner":%q},`+
		`"latestOpinionatedReviews":{"nodes":[{"state":"APPROVED"},{"state":"CHANGES_REQUESTED"},{"state":"APPROVED"}]}}`,
		id, number, number, repo, number, author, number, number, repo)
}

func search(total int, items ...string) reply {
	return reply{stdout: fmt.Sprintf(`{"issueCount":%d,"nodes":[%s]}`, total, strings.Join(items, ","))}
}

func searchResponse(replies map[string]reply) reply {
	var fields []string
	for i, key := range []string{"review-requested:@me", "user-review-requested:@me", "assignee:@me", "author:@me"} {
		r, ok := replies[key]
		if ok && (r.err != nil || r.code != 0) {
			return r
		}
		if !ok {
			r = search(0)
		}
		fields = append(fields, fmt.Sprintf(`"s%d":%s`, i, r.stdout))
	}
	return reply{stdout: `{"data":{"viewer":{"login":"me"},` + strings.Join(fields, ",") + `}}`}
}

func node(id, decision, mergeable, state, checks string, unresolved, resolved int) string {
	threads := []string{}
	for i := 0; i < unresolved; i++ {
		threads = append(threads, `{"isResolved":false}`)
	}
	for i := 0; i < resolved; i++ {
		threads = append(threads, `{"isResolved":true}`)
	}
	rollup := "null"
	if checks != "" {
		rollup = fmt.Sprintf(`{"state":%q}`, checks)
	}
	dec := "null"
	if decision != "" {
		dec = fmt.Sprintf("%q", decision)
	}
	return fmt.Sprintf(`{"id":%q,"reviewDecision":%s,"mergeable":%q,"mergeStateStatus":%q,"commits":{"nodes":[{"commit":{"statusCheckRollup":%s}}]},"reviewThreads":{"nodes":[%s]}}`,
		id, dec, mergeable, state, rollup, strings.Join(threads, ","))
}

func str(s string) *string { return &s }
func num(n int) *int       { return &n }

// The four searches give the reasons; GraphQL gives the details, except for a
// pull request GitHub refuses (SAML), which keeps its search data.
func TestReadMergesTheSearchesAndTheDetails(t *testing.T) {
	bot := strings.Replace(item("PR_team", "org/app", 1, "renovate"), `"login":"renovate"`, `"login":"renovate","__typename":"Bot"`, 1)
	gh := &fakeGH{replies: map[string]reply{
		"review-requested:@me":      search(2, bot, item("PR_direct", "me/lib", 2, "bob")),
		"user-review-requested:@me": search(1, item("PR_direct", "me/lib", 2, "bob")),
		"assignee:@me":              search(1, item("PR_own", "me/tool", 3, "me")),
		"author:@me":                search(1, item("PR_own", "me/tool", 3, "me")),
	}, nodes: map[string]string{
		"PR_direct": node("PR_direct", "REVIEW_REQUIRED", "MERGEABLE", "BLOCKED", "SUCCESS", 0, 0),
		"PR_own":    node("PR_own", "CHANGES_REQUESTED", "CONFLICTING", "DIRTY", "FAILURE", 2, 1),
	}}
	got, err := Read(context.Background(), ghapi.New(gh, t.TempDir(), nil))
	if err != nil {
		t.Fatal(err)
	}
	if got.Viewer != "me" || len(got.IncompleteReasons) != 0 {
		t.Fatalf("viewer %q incomplete %v", got.Viewer, got.IncompleteReasons)
	}
	if len(gh.deadlines) != 2 || len(gh.graphqls) != 1 || !strings.Contains(gh.graphqls[0], `ids:["PR_team","PR_direct","PR_own"]`) {
		t.Fatalf("graphql asked %q", gh.graphqls)
	}
	want := []PullRequest{
		{Repository: "org/app", Number: 1, Title: "T1", URL: "https://github.com/org/app/pull/1", Author: "renovate", AuthorIsBot: true, Approvals: num(2), CreatedAt: "2026-11-01T00:00:00Z", UpdatedAt: "2026-11-21T00:00:00Z",
			Reasons: []Reason{{Kind: "review_requested", Via: "team"}}, Detail: "unavailable", NeedsYou: []string{"review_requested"}},
		{Repository: "me/lib", Number: 2, Title: "T2", URL: "https://github.com/me/lib/pull/2", Author: "bob", Approvals: num(2), CreatedAt: "2026-11-02T00:00:00Z", UpdatedAt: "2026-11-22T00:00:00Z",
			Reasons: []Reason{{Kind: "review_requested", Via: "direct"}}, Detail: "available",
			ReviewDecision: str("REVIEW_REQUIRED"), Checks: str("SUCCESS"), Mergeable: str("MERGEABLE"), MergeState: str("BLOCKED"), NeedsYou: []string{"review_requested"}},
		{Repository: "me/tool", Number: 3, Title: "T3", URL: "https://github.com/me/tool/pull/3", Author: "me", Approvals: num(2), CreatedAt: "2026-11-03T00:00:00Z", UpdatedAt: "2026-11-23T00:00:00Z",
			Reasons: []Reason{{Kind: "assigned"}, {Kind: "author"}}, Detail: "available",
			ReviewDecision: str("CHANGES_REQUESTED"), Checks: str("FAILURE"), Mergeable: str("CONFLICTING"), MergeState: str("DIRTY"), UnresolvedThreads: num(2),
			NeedsYou: []string{"assigned", "changes_requested", "checks_failed", "conflict", "unresolved_threads"}},
	}
	if !reflect.DeepEqual(got.PullRequests, want) {
		t.Fatalf("got  %+v\nwant %+v", got.PullRequests, want)
	}
	for i, d := range gh.deadlines {
		if d > ghapi.CallTimeout {
			t.Fatalf("call %d deadline %v", i, d)
		}
	}
}

// ready_to_merge is GitHub's own CLEAN; checks ERROR also fails; null review
// decision and checks are kept as null.
func TestNeedsYouOfOwnPullRequests(t *testing.T) {
	gh := &fakeGH{replies: map[string]reply{
		"review-requested:@me": search(0), "user-review-requested:@me": search(0), "assignee:@me": search(0),
		"author:@me": search(2, item("PR_a", "me/a", 1, "me"), item("PR_b", "me/b", 2, "me")),
		"graphql": {stdout: `{"data":{"viewer":{"login":"me"},"nodes":[` +
			node("PR_a", "", "MERGEABLE", "CLEAN", "", 0, 3) + `,` + node("PR_b", "APPROVED", "MERGEABLE", "UNSTABLE", "ERROR", 0, 0) + `]}}`},
	}}
	got, err := Read(context.Background(), ghapi.New(gh, t.TempDir(), nil))
	if err != nil {
		t.Fatal(err)
	}
	a, b := got.PullRequests[0], got.PullRequests[1]
	if a.ReviewDecision != nil || a.Checks != nil || *a.UnresolvedThreads != 0 || !reflect.DeepEqual(a.NeedsYou, []string{"ready_to_merge"}) {
		t.Fatalf("a %+v", a)
	}
	if !reflect.DeepEqual(b.NeedsYou, []string{"checks_failed"}) {
		t.Fatalf("b %+v", b)
	}
}

func TestIncompleteSearchesAreReported(t *testing.T) {
	gh := &fakeGH{replies: map[string]reply{
		"review-requested:@me": search(150, item("PR_x", "o/r", 1, "a")), "user-review-requested:@me": search(0), "assignee:@me": search(0), "author:@me": search(0),
		"graphql": {stdout: `{"data":{"viewer":{"login":"me"},"nodes":[` + node("PR_x", "", "UNKNOWN", "UNKNOWN", "", 0, 0) + `]}}`},
	}}
	got, err := Read(context.Background(), ghapi.New(gh, t.TempDir(), nil))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.IncompleteReasons, []string{"search_truncated"}) {
		t.Fatalf("incomplete %v", got.IncompleteReasons)
	}
}

// No pull requests still reads the viewer; an empty list is a complete answer.
func TestNothingOnTheUser(t *testing.T) {
	gh := &fakeGH{replies: map[string]reply{
		"review-requested:@me": search(0), "user-review-requested:@me": search(0), "assignee:@me": search(0), "author:@me": search(0),
		"graphql": {stdout: `{"data":{"viewer":{"login":"me"},"nodes":[]}}`},
	}}
	got, err := Read(context.Background(), ghapi.New(gh, t.TempDir(), nil))
	if err != nil || got.Viewer != "me" || got.PullRequests == nil || len(got.PullRequests) != 0 || got.IncompleteReasons == nil {
		t.Fatalf("%+v %v", got, err)
	}
}

// A failed search or GraphQL call fails the whole read with a ply github code.
func TestFailuresFailTheRead(t *testing.T) {
	ok := map[string]reply{
		"review-requested:@me": search(0), "user-review-requested:@me": search(0), "assignee:@me": search(0),
		"author:@me": search(1, item("PR_a", "me/a", 1, "me")),
		"graphql":    {stdout: `{"data":{"viewer":{"login":"me"},"nodes":[null]}}`},
	}
	for name, c := range map[string]struct {
		key   string
		reply reply
		want  error
	}{
		"gh missing":           {"review-requested:@me", reply{err: &exec.Error{Name: "gh", Err: exec.ErrNotFound}}, ghapi.ErrMissing},
		"not logged in":        {"author:@me", reply{code: 4}, ghapi.ErrAuth},
		"search refused":       {"assignee:@me", reply{code: 1, stdout: `{"message":"Forbidden","status":"403"}`}, ghapi.ErrFailed},
		"graphql without data": {"graphql", reply{code: 1, stdout: `{"errors":[{"message":"boom"}]}`}, ghapi.ErrFailed},
		"graphql unreadable":   {"graphql", reply{stdout: `not json`}, ghapi.ErrFailed},
		"graphql refused":      {"graphql", reply{code: 1, stdout: `{"message":"Forbidden","status":"403"}`}, ghapi.ErrFailed},
		"graphql timeout":      {"graphql", reply{err: context.DeadlineExceeded}, ghapi.ErrTimeout},
	} {
		replies := map[string]reply{}
		for k, v := range ok {
			replies[k] = v
		}
		replies[c.key] = c.reply
		if _, err := Read(context.Background(), ghapi.New(&fakeGH{replies: replies}, t.TempDir(), nil)); !errors.Is(err, c.want) {
			t.Fatalf("%s: %v, want %v", name, err, c.want)
		}
	}
}

// All calls share one deadline of at most 40 seconds.
func TestReadHasOneDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	gh := &fakeGH{replies: map[string]reply{
		"review-requested:@me": search(0), "user-review-requested:@me": search(0), "assignee:@me": search(0), "author:@me": search(0),
		"graphql": {stdout: `{"data":{"viewer":{"login":"me"},"nodes":[]}}`},
	}}
	if _, err := Read(ctx, ghapi.New(gh, t.TempDir(), nil)); err != nil {
		t.Fatal(err)
	}
	if Deadline != 40*time.Second || len(gh.deadlines) != 1 {
		t.Fatalf("deadline %v calls %d", Deadline, len(gh.deadlines))
	}
	ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	gh.deadlines = nil
	if _, err := Read(ctx, ghapi.New(gh, t.TempDir(), nil)); err != nil {
		t.Fatal(err)
	}
	for _, d := range gh.deadlines {
		if d > 5*time.Second {
			t.Fatalf("call deadline %v beyond the caller's", d)
		}
	}
}

// The combined command batches all search hits after a single search call.
func TestDetailsComeInBatches(t *testing.T) {
	var team, own []string
	nodes := map[string]string{}
	for n := 1; n <= 45; n++ {
		id := fmt.Sprintf("PR_t%d", n)
		team, nodes[id] = append(team, item(id, "org/app", n, "ann")), node(id, "", "MERGEABLE", "BLOCKED", "", 0, 0)
	}
	for n := 1; n <= 2; n++ {
		id := fmt.Sprintf("PR_o%d", n)
		own, nodes[id] = append(own, item(id, "me/tool", n, "me")), node(id, "", "MERGEABLE", "CLEAN", "", 1, 0)
	}
	gh := &fakeGH{replies: map[string]reply{
		"review-requested:@me": search(45, team...), "user-review-requested:@me": search(0), "assignee:@me": search(0),
		"author:@me": search(2, own...),
	}, nodes: nodes}
	got, err := Read(context.Background(), ghapi.New(gh, t.TempDir(), nil))
	if err != nil {
		t.Fatal(err)
	}
	var sizes []int
	for _, q := range gh.graphqls {
		ids := strings.Count(askedIDs.FindStringSubmatch(q)[1], `"`) / 2
		sizes = append(sizes, ids)
		if !strings.Contains(q, "reviewThreads(first:100)") {
			t.Fatalf("no review threads in %s", q)
		}
	}
	if fmt.Sprint(sizes) != "[20 20 7]" {
		t.Fatalf("batches %v", sizes)
	}
	for _, pr := range got.PullRequests {
		if pr.Detail != "available" || (pr.Author == "me") != (pr.UnresolvedThreads != nil) {
			t.Fatalf("%+v", pr)
		}
	}
}

// A batch GitHub fails, as with 502 Bad Gateway, fails the read as before.
func TestAFailedBatchFailsTheRead(t *testing.T) {
	var team []string
	for n := 1; n <= 25; n++ {
		team = append(team, item(fmt.Sprintf("PR_t%d", n), "org/app", n, "ann"))
	}
	gh := &fakeGH{replies: map[string]reply{
		"review-requested:@me": search(25, team...), "user-review-requested:@me": search(0), "assignee:@me": search(0), "author:@me": search(0),
		"graphql": {code: 1, stdout: `{"message":"Bad Gateway","status":"502"}`},
	}}
	if _, err := Read(context.Background(), ghapi.New(gh, t.TempDir(), nil)); !errors.Is(err, ghapi.ErrFailed) || len(gh.deadlines) != 2 || len(gh.graphqls) != 1 {
		t.Fatalf("%v after %d calls", err, len(gh.deadlines))
	}
}

func manyPRs(team, own int) (map[string]reply, map[string]string) {
	var teamItems, ownItems []string
	nodes := map[string]string{}
	for n := 1; n <= team; n++ {
		id := fmt.Sprintf("PR_t%d", n)
		teamItems, nodes[id] = append(teamItems, item(id, "org/app", n, "ann")), node(id, "", "MERGEABLE", "BLOCKED", "", 0, 0)
	}
	for n := 1; n <= own; n++ {
		id := fmt.Sprintf("PR_o%d", n)
		ownItems, nodes[id] = append(ownItems, item(id, "me/tool", n, "me")), node(id, "CHANGES_REQUESTED", "MERGEABLE", "CLEAN", "", 1, 0)
	}
	return map[string]reply{
		"review-requested:@me": search(team, teamItems...), "user-review-requested:@me": search(0), "assignee:@me": search(0),
		"author:@me": search(own, ownItems...),
	}, nodes
}

// The overview queries all four searches with one GraphQL call.
func TestListIsTheSearchesOnly(t *testing.T) {
	replies, nodes := manyPRs(2, 1)
	bot := strings.Replace(item("PR_t1", "org/app", 1, "renovate"), `"login":"renovate"`, `"login":"renovate","__typename":"Bot"`, 1)
	user := strings.Replace(item("PR_o1", "me/tool", 1, "me"), `"login":"me"`, `"login":"me","__typename":"User"`, 1)
	deleted := strings.Replace(item("PR_t2", "org/app", 2, "ann"), `"author":{"login":"ann"}`, `"author":null`, 1)
	replies["review-requested:@me"] = search(2, bot, deleted)
	replies["user-review-requested:@me"] = search(1, deleted)
	replies["assignee:@me"] = search(1, user)
	replies["author:@me"] = search(1, user)
	gh := &fakeGH{replies: replies, nodes: nodes}
	got, err := List(context.Background(), ghapi.New(gh, t.TempDir(), nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(gh.deadlines) != 1 || len(gh.graphqls) != 0 || ListDeadline != 20*time.Second {
		t.Fatalf("%d calls, %d graphql", len(gh.deadlines), len(gh.graphqls))
	}
	for _, qualifier := range []string{"review-requested:@me", "user-review-requested:@me", "assignee:@me", "author:@me"} {
		if !strings.Contains(gh.graphql, `search(type:ISSUE,first:100,query:"is:pr is:open archived:false `+qualifier+`")`) {
			t.Fatalf("missing search for %s in %s", qualifier, gh.graphql)
		}
	}
	if !strings.Contains(gh.graphql, "latestOpinionatedReviews(first:100,writersOnly:true)") {
		t.Fatalf("missing writers' reviews in %s", gh.graphql)
	}
	if count := strings.Count(gh.graphql, "author{login __typename}"); count != len(searches) {
		t.Errorf("got %d author selections with __typename, want %d", count, len(searches))
	}
	want := []Listed{
		{ID: "PR_t1", Repository: "org/app", Number: 1, Title: "T1", URL: "https://github.com/org/app/pull/1", Author: "renovate", AuthorIsBot: true, Approvals: num(2), CreatedAt: "2026-11-01T00:00:00Z", UpdatedAt: "2026-11-21T00:00:00Z",
			Reasons: []Reason{{Kind: "review_requested", Via: "team"}}, NeedsYou: []string{"review_requested"}},
		{ID: "PR_t2", Repository: "org/app", Number: 2, Title: "T2", URL: "https://github.com/org/app/pull/2", Approvals: num(2), CreatedAt: "2026-11-02T00:00:00Z", UpdatedAt: "2026-11-22T00:00:00Z",
			Reasons: []Reason{{Kind: "review_requested", Via: "direct"}}, NeedsYou: []string{"review_requested"}},
		{ID: "PR_o1", Repository: "me/tool", Number: 1, Title: "T1", URL: "https://github.com/me/tool/pull/1", Author: "me", Approvals: num(2), CreatedAt: "2026-11-01T00:00:00Z", UpdatedAt: "2026-11-21T00:00:00Z",
			Reasons: []Reason{{Kind: "assigned"}, {Kind: "author"}}, NeedsYou: []string{"assigned"}},
	}
	if !reflect.DeepEqual(got.PullRequests, want) || got.IncompleteReasons == nil {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
	if _, err := List(context.Background(), ghapi.New(&fakeGH{replies: map[string]reply{"review-requested:@me": {code: 4}}}, t.TempDir(), nil)); !errors.Is(err, ghapi.ErrAuth) {
		t.Fatalf("auth: %v", err)
	}
}

func detailFixtures(team, own int) ([]string, map[string]string) {
	var ids []string
	nodes := map[string]string{}
	for i := 1; i <= own; i++ {
		id := fmt.Sprintf("PR_o%d", i)
		ids = append(ids, id)
		nodes[id] = namedNode(node(id, "CHANGES_REQUESTED", "MERGEABLE", "CLEAN", "", 1, 0), "Me", "me/tool", i)
	}
	for i := 1; i <= team; i++ {
		id := fmt.Sprintf("PR_t%d", i)
		ids = append(ids, id)
		nodes[id] = namedNode(node(id, "CHANGES_REQUESTED", "CONFLICTING", "CLEAN", "FAILURE", 1, 0), "ann", "org/app", i)
	}
	return ids, nodes
}

func namedNode(fields, author, repo string, number int) string {
	return strings.TrimSuffix(fields, "}") + fmt.Sprintf(`,"author":{"login":%q},"number":%d,"repository":{"nameWithOwner":%q}}`, author, number, repo)
}

func reasonsOf(rows []Detailed) map[string]int {
	count := map[string]int{}
	for _, r := range rows {
		key := r.Detail
		if r.DetailReason != nil {
			key += "/" + *r.DetailReason
		}
		count[key]++
	}
	return count
}

// A batch that fails leaves only its own pull requests without details; a
// pull request GitHub leaves out is refused; needs_you has the detail reasons only.
func TestDetailsReportsEachPullRequest(t *testing.T) {
	ids, nodes := detailFixtures(45, 2)
	delete(nodes, "PR_t45")
	gh := &fakeGH{nodes: nodes, calls: map[int]reply{2: {code: 1, stdout: `{"message":"Bad Gateway","status":"502"}`}}}
	got, err := Details(context.Background(), ghapi.New(gh, t.TempDir(), nil), ids)
	if err != nil {
		t.Fatal(err)
	}
	if c := reasonsOf(got); len(got) != 47 || c["available"] != 26 || c["unavailable/gh_failed"] != 20 || c["unavailable/refused"] != 1 || len(gh.deadlines) != 3 {
		t.Fatalf("%v after %d calls", c, len(gh.graphqls))
	}
	for i, q := range gh.graphqls {
		end := min((i+1)*20, len(ids))
		want := `"` + strings.Join(ids[i*20:end], `","`) + `"`
		if asked := askedIDs.FindStringSubmatch(q); len(asked) != 2 || asked[1] != want || !strings.Contains(q, "author{login}") || !strings.Contains(q, "reviewThreads(first:100)") {
			t.Fatalf("batch %d: %s, want IDs %s, authors and review threads", i, q, want)
		}
	}
	for i, row := range got {
		if row.ID != ids[i] {
			t.Fatalf("row %d: id %s, want %s", i, row.ID, ids[i])
		}
	}
	for _, r := range got {
		switch {
		case strings.HasPrefix(r.ID, "PR_o"):
			if r.Repository != "me/tool" || r.Number == 0 || r.UnresolvedThreads == nil || *r.UnresolvedThreads != 1 || !reflect.DeepEqual(r.NeedsYou, []string{"changes_requested", "unresolved_threads", "ready_to_merge"}) {
				t.Fatalf("own %+v", r)
			}
		case r.Detail == "unavailable":
			if r.ReviewDecision != nil || r.MergeState != nil || r.NeedsYou == nil || len(r.NeedsYou) != 0 {
				t.Fatalf("unavailable %+v", r)
			}
		case r.UnresolvedThreads != nil || len(r.NeedsYou) != 0:
			t.Fatalf("team %+v", r)
		}
	}
	if Deadline != 40*time.Second {
		t.Fatal(Deadline)
	}
}

func TestDetailsWhenEveryBatchFails(t *testing.T) {
	ids, nodes := detailFixtures(25, 0)
	bad := reply{code: 1, stdout: `{"message":"Bad Gateway","status":"502"}`}
	got, err := Details(context.Background(), ghapi.New(&fakeGH{nodes: nodes, calls: map[int]reply{1: bad, 2: bad}}, t.TempDir(), nil), ids)
	if c := reasonsOf(got); err != nil || c["unavailable/gh_failed"] != 25 {
		t.Fatalf("%v %v", c, err)
	}
}

// gh not logged in stops the whole read, whichever batch it comes in.
func TestDetailsStopsWhenGhIsNotLoggedIn(t *testing.T) {
	ids, nodes := detailFixtures(25, 0)
	if _, err := Details(context.Background(), ghapi.New(&fakeGH{nodes: nodes, calls: map[int]reply{2: {code: 4}}}, t.TempDir(), nil), ids); !errors.Is(err, ghapi.ErrAuth) {
		t.Fatalf("got %v", err)
	}

}

// When the deadline passes, the pull requests left get timeout without more calls.
func TestDetailsTimeoutLeavesTheRest(t *testing.T) {
	ids, nodes := detailFixtures(45, 0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gh := &fakeGH{nodes: nodes, onCall: func(n int) {
		if n == 1 {
			cancel()
		}
	}}
	got, err := Details(ctx, ghapi.New(gh, t.TempDir(), nil), ids)
	if c := reasonsOf(got); err != nil || len(gh.graphqls) != 1 || c["available"] != 20 || c["unavailable/timeout"] != 25 {
		t.Fatalf("%v %v after %d calls", c, err, len(gh.graphqls))
	}
}

const samlSearchError = `{"type":"FORBIDDEN","path":["s0","nodes",1],"extensions":{"saml_failure":true}}`

func TestListUsesRESTOnlyForSearchesWithHiddenPullRequests(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		fallback := "q=is:pr is:open archived:false review-requested:@me"
		body := searchResponse(map[string]reply{
			"review-requested:@me":      search(3, item("PR_visible", "test/first", 1, "someone"), "null", "null"),
			"user-review-requested:@me": search(1, item("PR_direct", "test/second", 2, "someone")),
		}).stdout
		gh := &fakeGH{replies: map[string]reply{
			"search": {code: 1, stdout: strings.TrimSuffix(body, "}") + `,"errors":[` + samlSearchError + `]}`},
			fallback: {stdout: `{"total_count":5,"incomplete_results":true,"items":[
				{"node_id":"PR_visible","number":1},
				{"node_id":"PR_hidden","number":3,"title":"Hidden review","html_url":"https://github.com/test/third/pull/3","draft":true,
				 "created_at":"c","updated_at":"u","repository_url":"https://api.github.com/repos/test/third","user":{"login":"renovate[bot]","type":"Bot"}},
				{"node_id":"PR_user","number":4,"user":{"login":"octocat[bot]","type":"User"}},
				{"node_id":"PR_direct","number":2}]}`},
		}}
		got, err := List(context.Background(), ghapi.New(gh, t.TempDir(), nil))
		if err != nil {
			t.Fatal(err)
		}
		wantCalls := [][]string{{"api", "--method", "GET", "search/issues", "-f", fallback, "-f", "per_page=100", "--include"}}
		if len(gh.deadlines) != 2 || !reflect.DeepEqual(gh.restCalls, wantCalls) {
			t.Fatalf("got %d total calls, REST %q, want one GraphQL and %q", len(gh.deadlines), gh.restCalls, wantCalls)
		}
		if len(got.PullRequests) != 4 || !reflect.DeepEqual(got.IncompleteReasons, []string{"search_truncated", "search_incomplete"}) {
			t.Fatalf("got %+v", got)
		}
		prs := map[string]Listed{}
		for _, pr := range got.PullRequests {
			prs[pr.ID] = pr
		}
		hidden := Listed{ID: "PR_hidden", Repository: "test/third", Number: 3, Title: "Hidden review", URL: "https://github.com/test/third/pull/3",
			Author: "renovate", AuthorIsBot: true, Draft: true, CreatedAt: "c", UpdatedAt: "u",
			Reasons: []Reason{{Kind: "review_requested", Via: "team"}}, NeedsYou: []string{"review_requested"}}
		if !reflect.DeepEqual(prs["PR_hidden"], hidden) {
			t.Fatalf("REST-only result %+v, want %+v", prs["PR_hidden"], hidden)
		}
		encoded, err := json.Marshal(prs["PR_hidden"])
		if err != nil || !strings.Contains(string(encoded), `"approvals":null`) {
			t.Fatalf("want null approvals for the REST-only result, got %s, %v", encoded, err)
		}
		if user := prs["PR_user"]; user.Author != "octocat[bot]" || user.AuthorIsBot {
			t.Fatalf("REST user author changed: %+v", user)
		}
		for _, id := range []string{"PR_visible", "PR_direct"} {
			encoded, err := json.Marshal(prs[id])
			if err != nil || !strings.Contains(string(encoded), `"approvals":2`) {
				t.Fatalf("%s lost its GraphQL approvals: %s, %v", id, encoded, err)
			}
		}
		if !reflect.DeepEqual(prs["PR_direct"].Reasons, []Reason{{Kind: "review_requested", Via: "direct"}}) {
			t.Fatalf("direct review lost: %+v", prs["PR_direct"])
		}
	})
}

func TestListRejectsGraphQLErrorsOtherThanForbiddenWithoutUsingREST(t *testing.T) {
	t.Parallel()
	data := searchResponse(map[string]reply{"review-requested:@me": search(1, "null")}).stdout
	for _, r := range []reply{
		{code: 1, stdout: strings.TrimSuffix(data, "}") + `,"errors":[` + samlSearchError + `,{"type":"INTERNAL"}]}`},
		{code: 1, stdout: `{"data":null,"errors":[` + samlSearchError + `]}`},
		{code: 2, stdout: strings.TrimSuffix(data, "}") + `,"errors":[` + samlSearchError + `]}`},
	} {
		gh := &fakeGH{replies: map[string]reply{"search": r}}
		if _, err := List(context.Background(), ghapi.New(gh, t.TempDir(), nil)); !errors.Is(err, ghapi.ErrFailed) || len(gh.deadlines) != 1 {
			t.Fatalf("got %v after %d calls", err, len(gh.deadlines))
		}
	}
}

func TestDetailsKeepsVisibleNodesWhenSAMLRefusesOne(t *testing.T) {
	t.Parallel()
	ids, nodes := detailFixtures(1, 1)
	delete(nodes, ids[1])
	gh := &fakeGH{nodes: nodes}
	got, err := Details(context.Background(), ghapi.New(gh, t.TempDir(), nil), ids)
	if err != nil || len(got) != 2 || got[0].Detail != "available" || !reflect.DeepEqual(got[1].DetailReason, str(DetailRefused)) || len(gh.deadlines) != 1 {
		t.Fatalf("got %+v, %v after %d calls", got, err, len(gh.deadlines))
	}
}

func TestDetailsDoesNotUsePartialDataFromAnInternalGraphQLError(t *testing.T) {
	t.Parallel()
	ids, nodes := detailFixtures(0, 1)
	body := `{"data":{"viewer":{"login":"me"},"nodes":[` + nodes[ids[0]] + `]},"errors":[{"type":"INTERNAL"}]}`
	gh := &fakeGH{calls: map[int]reply{1: {code: 1, stdout: body}}}
	got, err := Details(context.Background(), ghapi.New(gh, t.TempDir(), nil), ids)
	if err != nil || len(got) != 1 || !reflect.DeepEqual(got[0].DetailReason, str(DetailFailed)) || len(gh.deadlines) != 1 {
		t.Fatalf("got %+v, %v after %d calls", got, err, len(gh.deadlines))
	}
}
