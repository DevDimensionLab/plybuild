package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
	"github.com/devdimensionlab/plybuild/internal/workspaceview"
	"github.com/spf13/cobra"
)

// projectRefreshOutput is the JSON of project refresh, with the fields that
// are null as nil.
type projectRefreshOutput struct {
	Kind          string                          `json:"kind"`
	SchemaVersion int                             `json:"schema_version"`
	Project       string                          `json:"project"`
	Owner         *string                         `json:"owner"`
	Check         *workspaceview.RepoCheckResult  `json:"check"`
	Request       *projectRefreshRequestOutput    `json:"request"`
	WishStored    *bool                           `json:"wish_stored"`
	LastDoneAt    *string                         `json:"last_done_at"`
	LastReply     *string                         `json:"last_reply"`
	Error         *struct{ Code, Message string } `json:"error"`
}

type projectRefreshRequestOutput struct {
	Assignment  string  `json:"assignment"`
	Created     bool    `json:"created"`
	State       string  `json:"state"`
	RequestedAt string  `json:"requested_at"`
	TakenAt     *string `json:"taken_at"`
	DoneAt      *string `json:"done_at"`
	Delivery    struct {
		Outcome string  `json:"outcome"`
		Reason  *string `json:"reason"`
		Retry   bool    `json:"retry"`
	} `json:"delivery"`
}

// refreshWorld is messageWorld where Project b defines b-plan, the idle
// recipient, and b-dev; owner, when not empty, owns Project b.
func refreshWorld(t *testing.T, owner string) (string, *fakeMessageHerdr) {
	t.Helper()
	root, herdr := messageWorld(t)
	defineAgents(t, root, "b", "b-app", "b-plan", "b-dev")
	if owner != "" {
		if _, err := workspacedef.Apply(root, func(defs *workspacedef.Definitions) (bool, error) {
			defs.Projects[1].Owner = owner
			return true, nil
		}, func(workspacedef.Definitions) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	return root, herdr
}

// runRefresh runs ply workspace project refresh with args in root, with the
// recipient's Herdr and check as the repo check, and decodes the JSON.
func runRefresh(t *testing.T, root string, herdr *fakeMessageHerdr, check func(string) (workspaceview.RepoCheckResult, error), args ...string) (projectRefreshOutput, string) {
	t.Helper()
	stdout, err := executeRefresh(root, herdr, check, args...)
	if err != nil {
		t.Fatalf("refresh %v: %v", args, err)
	}
	var out projectRefreshOutput
	if slices.Contains(args, "json") {
		if err := json.Unmarshal([]byte(stdout), &out); err != nil {
			t.Fatalf("refresh %v = %s: %v", args, stdout, err)
		}
	}
	return out, stdout
}

func executeRefresh(root string, herdr *fakeMessageHerdr, check func(string) (workspaceview.RepoCheckResult, error), args ...string) (string, error) {
	d := taskwork.SystemDependencies()
	d.Dependencies = workspace.SystemDependenciesAt(root)
	project := &cobra.Command{Use: "project"}
	project.AddCommand(newWorkspaceProjectRefreshCommand(messageDependencies(herdr, d.Dependencies), check))
	project.SilenceUsage, project.SilenceErrors = true, true
	var stdout bytes.Buffer
	project.SetOut(&stdout)
	project.SetErr(&bytes.Buffer{})
	project.SetArgs(append([]string{"refresh"}, args...))
	err := project.Execute()
	return stdout.String(), err
}

func okCheck(project string) (workspaceview.RepoCheckResult, error) {
	return workspaceview.RepoCheckResult{Kind: workspaceview.RepoCheckKind, SchemaVersion: 1, Project: project, Status: workspaceview.RepoCheckOK, Repos: []workspaceview.RepoCheckRepo{}}, nil
}

// refreshStore is the Assignment store of Project b.
func refreshStore(t *testing.T, root string) assignment.Store {
	t.Helper()
	project, err := resolveAssignmentProject(workspace.SystemDependenciesAt(root), "b")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Data().Assignments()
	if err != nil {
		t.Fatal(err)
	}
	return assignment.Open(dir)
}

// refreshMessages are the messages stored in Project b.
func refreshMessages(t *testing.T, root string) []assignment.ViewItem {
	t.Helper()
	list, err := refreshStore(t, root).ListAll(assignment.Filter{View: assignment.ViewAll})
	if err != nil {
		t.Fatal(err)
	}
	return list.Items
}

func TestProjectRefreshStoresWishVerbatimOnlyOnNewRequest(t *testing.T) {
	root, herdr := refreshWorld(t, "b-plan")
	wish := "- Flytt Å\n   etter B\n  "
	out, raw := runRefresh(t, root, herdr, okCheck, "b", "--request", "--wish="+wish, "--format", "json")
	if out.WishStored == nil || !*out.WishStored || out.Request == nil || !out.Request.Created {
		t.Fatalf("new request = %s", raw)
	}
	again, raw := runRefresh(t, root, herdr, okCheck, "b", "--request", "--wish", "Et annet ønske", "--format", "json")
	if again.WishStored == nil || *again.WishStored || again.Request == nil || again.Request.Created || again.Request.Assignment != out.Request.Assignment {
		t.Fatalf("open request = %s", raw)
	}
	if _, output := runRefresh(t, root, herdr, okCheck, "b", "--request", "--wish", "Et annet ønske"); !strings.HasSuffix(output, "Wish stored: false\n") {
		t.Fatalf("open request text = %q", output)
	}
	message, err := refreshStore(t, root).Read(out.Request.Assignment)
	want := "Oppdater registreringen av Project b etter skillen ply-project-setup, delen «Refresh the registration».\n\nEierens ønske:\n" + wish
	if err != nil || message.Text != want {
		t.Fatalf("stored message = %q, %v", message.Text, err)
	}
	if len(refreshMessages(t, root)) != 1 || len(herdr.sent) != 1 {
		t.Fatal("a second refresh request was stored or sent")
	}
	if _, raw := runRefresh(t, root, herdr, okCheck, "b", "--format", "json"); strings.Contains(raw, "wish_stored") || strings.Contains(raw, "Flytt") {
		t.Fatalf("read = %s", raw)
	}
}

func TestProjectRefreshTreatsBlankWishAsAbsent(t *testing.T) {
	root, herdr := refreshWorld(t, "b-plan")
	out, raw := runRefresh(t, root, herdr, okCheck, "b", "--request", "--wish", strings.Repeat(" ", 2001)+"\n\u00a0", "--format", "json")
	if strings.Contains(raw, "wish_stored") || out.Request == nil || !out.Request.Created {
		t.Fatalf("request = %s", raw)
	}
	message, err := refreshStore(t, root).Read(out.Request.Assignment)
	if err != nil || message.Text != "Oppdater registreringen av Project b etter skillen ply-project-setup, delen «Refresh the registration»." {
		t.Fatalf("stored message = %q, %v", message.Text, err)
	}
}

func TestProjectRefreshWishLengthCountsUnicodeCharacters(t *testing.T) {
	root, herdr := refreshWorld(t, "b-plan")
	wish := " " + strings.Repeat("ø", 1998) + "\n"
	if output, err := executeRefresh(root, herdr, okCheck, "b", "--request", "--wish", wish+"\n"); err == nil || err.Error() != "workspace_project_invalid_arguments: --wish must be at most 2000 characters" || output != "" {
		t.Fatalf("overlong wish = %q, %v", output, err)
	}
	if len(refreshMessages(t, root)) != 0 || len(herdr.sent) != 0 {
		t.Fatal("overlong wish stored or sent a message")
	}
	if _, output := runRefresh(t, root, herdr, okCheck, "b", "--request", "--wish", wish); !strings.HasSuffix(output, "Wish stored: true\n") {
		t.Fatalf("wish at the limit = %q", output)
	}
}

func TestProjectRefreshRejectsControlCharactersOtherThanLineFeedInWish(t *testing.T) {
	root, herdr := refreshWorld(t, "b-plan")
	for _, wish := range []string{"\t", "Flytt\rB", "Flytt\x1bB", "Flytt\x7fB", "Flytt\u0085B"} {
		output, err := executeRefresh(root, herdr, okCheck, "b", "--request", "--wish="+wish)
		if err == nil || err.Error() != "workspace_project_invalid_arguments: --wish must not contain control characters other than line feed (LF)" || output != "" {
			t.Errorf("wish %q = %q, %v", wish, output, err)
		}
	}
	if len(refreshMessages(t, root)) != 0 || len(herdr.sent) != 0 {
		t.Fatal("a wish with control characters stored or sent a message")
	}
}

func TestProjectRefreshWishRequiresRequest(t *testing.T) {
	root, herdr := refreshWorld(t, "b-plan")
	if output, err := executeRefresh(root, herdr, okCheck, "b", "--wish", "Flytt A"); err == nil || !strings.Contains(err.Error(), "--wish requires --request") || output != "" {
		t.Fatalf("wish without request = %q, %v", output, err)
	}
	if len(refreshMessages(t, root)) != 0 || len(herdr.sent) != 0 {
		t.Fatal("wish without --request stored or sent a message")
	}
}

func TestProjectRefreshWithoutOwnerSendsNothing(t *testing.T) {
	for _, tc := range []struct{ owner, code, message string }{
		{"", "owner_missing", "Project b has no owner; set one with ply workspace project owner set b --agent <b-plan|b-dev>"},
		{"gone-plan", "owner_unknown", "owner gone-plan of Project b is no agent defined in it; set another with ply workspace project owner set b --agent <b-plan|b-dev>"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			root, herdr := refreshWorld(t, tc.owner)
			out, _ := runRefresh(t, root, herdr, okCheck, "b", "--request", "--format", "json")
			if out.Kind != "PlyProjectRefresh@1" || out.SchemaVersion != 1 || out.Project != "b" || out.Request != nil || out.LastDoneAt != nil || out.Check == nil || out.Check.Status != "ok" ||
				out.Error == nil || out.Error.Code != tc.code || out.Error.Message != tc.message {
				t.Fatalf("refresh = %+v", out)
			}
			if (out.Owner == nil) != (tc.owner == "") || out.Owner != nil && *out.Owner != tc.owner {
				t.Fatalf("owner %v", out.Owner)
			}
			if items := refreshMessages(t, root); len(items) != 0 || len(herdr.sent) != 0 {
				t.Fatalf("sent %+v, %v", items, herdr.sent)
			}
		})
	}
}

// One message to the owner, from Ply, is open until it is done: reading and
// pressing again give the same, and after done a press gives a new one.
func TestProjectRefreshRequestsOneMessageUntilItIsDone(t *testing.T) {
	root, herdr := refreshWorld(t, "b-plan")
	out, _ := runRefresh(t, root, herdr, okCheck, "b", "--format", "json")
	if out.Owner == nil || *out.Owner != "b-plan" || out.Request != nil || out.LastDoneAt != nil || out.Error != nil || out.Check == nil {
		t.Fatalf("read before any request = %+v", out)
	}
	if len(refreshMessages(t, root)) != 0 {
		t.Fatal("a read stored a message")
	}

	out, _ = runRefresh(t, root, herdr, okCheck, "b", "--request", "--format", "json")
	r := out.Request
	if r == nil || !r.Created || r.Assignment != "ASSIGNMENT-1" || r.State != "available" || r.RequestedAt == "" || r.TakenAt != nil || r.DoneAt != nil ||
		r.Delivery.Outcome != "delivered" || r.Delivery.Reason != nil || r.Delivery.Retry || out.Error != nil {
		t.Fatalf("request = %+v %+v", out, r)
	}
	items := refreshMessages(t, root)
	if len(items) != 1 || items[0].To != "b-plan" || items[0].From != "ply:project-refresh" || !reflect.DeepEqual(items[0].Refs, []string{"project-refresh:b"}) ||
		!reflect.DeepEqual(items[0].Repos, []string{"b-app"}) || items[0].Title != "Oppdater registreringen av Project b" || len(herdr.sent) != 1 {
		t.Fatalf("stored %+v, sent %v", items, herdr.sent)
	}
	message, err := refreshStore(t, root).Read("ASSIGNMENT-1")
	if err != nil || message.Text != "Oppdater registreringen av Project b etter skillen ply-project-setup, delen «Refresh the registration»." {
		t.Fatalf("text %q, %v", message.Text, err)
	}

	again, _ := runRefresh(t, root, herdr, okCheck, "b", "--request", "--format", "json")
	read, _ := runRefresh(t, root, herdr, okCheck, "b", "--format", "json")
	for _, o := range []projectRefreshOutput{again, read} {
		if o.Request == nil || o.Request.Created || o.Request.Assignment != "ASSIGNMENT-1" || o.Request.RequestedAt != r.RequestedAt || o.Request.Delivery.Outcome != "delivered" {
			t.Fatalf("second press or read = %+v", o.Request)
		}
	}
	if len(refreshMessages(t, root)) != 1 || len(herdr.sent) != 1 {
		t.Fatalf("a second press sent again: %v", herdr.sent)
	}

	store := refreshStore(t, root)
	taken, err := store.Take("ASSIGNMENT-1", 0, "claude:"+messageRecipientID)
	if err != nil {
		t.Fatal(err)
	}
	if out, _ := runRefresh(t, root, herdr, okCheck, "b", "--format", "json"); out.Request == nil || out.Request.State != "taken" || out.Request.TakenAt == nil || out.Request.DoneAt != nil {
		t.Fatalf("taken = %+v", out.Request)
	}
	if _, err := store.Done("ASSIGNMENT-1", taken.Holder.Claim); err != nil {
		t.Fatal(err)
	}
	out, _ = runRefresh(t, root, herdr, okCheck, "b", "--format", "json")
	if out.Request != nil || out.LastDoneAt == nil || *out.LastDoneAt == "" {
		t.Fatalf("after done = %+v", out)
	}
	done := *out.LastDoneAt
	out, _ = runRefresh(t, root, herdr, okCheck, "b", "--request", "--format", "json")
	if out.Request == nil || !out.Request.Created || out.Request.Assignment != "ASSIGNMENT-2" || out.LastDoneAt == nil || *out.LastDoneAt != done || len(herdr.sent) != 2 {
		t.Fatalf("request after done = %+v, sent %v", out, herdr.sent)
	}
	if _, text := runRefresh(t, root, herdr, okCheck, "b"); text != "Owner: b-plan\nCheck: ok\nRequest: ASSIGNMENT-2 available, delivery delivered\n" {
		t.Fatalf("text %q", text)
	}
}

// An owner that does not run gets the message when it starts: it waits, Ply
// tries again, and nothing is started.
func TestProjectRefreshToAnOwnerThatDoesNotRunWaits(t *testing.T) {
	root, herdr := refreshWorld(t, "b-dev")
	out, text := runRefresh(t, root, herdr, okCheck, "b", "--request", "--format", "json")
	r := out.Request
	if r == nil || !r.Created || r.State != "available" || r.Delivery.Outcome != "not_delivered" || r.Delivery.Reason == nil || !r.Delivery.Retry || out.Error != nil {
		t.Fatalf("request = %s", text)
	}
	if len(herdr.sent) != 0 || len(herdr.launched) != 0 {
		t.Fatalf("sent %v, started %+v", herdr.sent, herdr.launched)
	}
	if again, _ := runRefresh(t, root, herdr, okCheck, "b", "--request", "--format", "json"); again.Request == nil || again.Request.Created || again.Request.Assignment != r.Assignment {
		t.Fatalf("second press = %+v", again.Request)
	}
}

// A failed check is null; the request is still made.
func TestProjectRefreshWithAFailedCheckStillRequests(t *testing.T) {
	root, herdr := refreshWorld(t, "b-plan")
	failed := func(string) (workspaceview.RepoCheckResult, error) {
		return workspaceview.RepoCheckResult{}, errors.New("check failed")
	}
	out, text := runRefresh(t, root, herdr, failed, "b", "--request", "--format", "json")
	if out.Check != nil || !strings.Contains(text, `"check":null`) || out.Request == nil || !out.Request.Created || out.Error != nil {
		t.Fatalf("refresh = %s", text)
	}
	if _, text := runRefresh(t, root, herdr, failed, "b"); text != "Owner: b-plan\nCheck: failed: check failed\nRequest: ASSIGNMENT-1 available, delivery delivered\n" {
		t.Fatalf("text %q", text)
	}
}

// The command checks with ply workspace repo check of the Project.
func TestProjectRefreshCommandChecksTheProject(t *testing.T) {
	root, _ := refreshWorld(t, "")
	d := taskwork.SystemDependencies()
	d.Dependencies = workspace.SystemDependenciesAt(root)
	out, err := runWorkspaceView(t, d, "project", "refresh", "b", "--format", "json")
	var decoded projectRefreshOutput
	if err != nil || json.Unmarshal([]byte(out), &decoded) != nil || decoded.Check == nil || decoded.Check.Kind != workspaceview.RepoCheckKind || decoded.Check.Project != "b" ||
		len(decoded.Check.Repos) != 1 || decoded.Error == nil || decoded.Error.Code != "owner_missing" {
		t.Fatalf("refresh = %s, %v", out, err)
	}
}

// A request to an owner Ply closed when it was done does not start its
// session: the owner is a defined agent, and the message waits for it.
func TestProjectRefreshStartsNoClosedOwner(t *testing.T) {
	herdr, root, _ := closedDelegate(t, "claude")
	defineAgents(t, root, "a", "a-app", "delegate")
	if _, err := workspacedef.Apply(root, func(defs *workspacedef.Definitions) (bool, error) {
		defs.Projects[0].Owner = "delegate"
		return true, nil
	}, func(workspacedef.Definitions) error { return nil }); err != nil {
		t.Fatal(err)
	}
	out, text := runRefresh(t, root, herdr, okCheck, "a", "--request", "--format", "json")
	if out.Request == nil || !out.Request.Created || out.Request.Delivery.Outcome == "delivered" || len(herdr.launched) != 0 || len(herdr.sent) != 0 {
		t.Fatalf("refresh = %s, started %+v", text, herdr.launched)
	}
}

// The owner answers the request as the skill asks: the answer is stored for
// Ply, not delivered, the request is done, and refresh names the answer.
func TestProjectRefreshGivesTheOwnersReplyToTheLastRequest(t *testing.T) {
	root, herdr := refreshWorld(t, "b-plan")
	out, _ := runRefresh(t, root, herdr, okCheck, "b", "--request", "--format", "json")
	if out.LastReply != nil || out.Request == nil {
		t.Fatalf("request = %+v", out)
	}
	id := out.Request.Assignment
	t.Setenv("CLAUDE_CODE_SESSION_ID", messageRecipientID)
	if _, err := runMessage(t, herdr, root, "", "assignment", "take", id, "--project", "b", "--revision", "0"); err != nil {
		t.Fatal(err)
	}
	reply, err := runMessage(t, herdr, root, "Registrert: relasjonen backend b-app -> b-app.\n", "agent", "message", "reply", id, "--project", "b", "--format", "json")
	var sent sentMessage
	decodeAssignmentJSON(t, reply, &sent)
	if err != nil || sent.Assignment.To != "ply:project-refresh" || sent.Assignment.From != "b-plan" || sent.Delivery == nil || sent.Delivery.Outcome != "stored_for_ply" || sent.Delivery.Attempted || len(herdr.sent) != 1 {
		t.Fatalf("reply %s, %v, sent %v", reply, err, herdr.sent)
	}
	out, _ = runRefresh(t, root, herdr, okCheck, "b", "--format", "json")
	if out.Request != nil || out.LastDoneAt == nil || out.LastReply == nil || *out.LastReply != sent.Assignment.ID {
		t.Fatalf("refresh after the reply = %+v", out)
	}
	shown, err := runMessage(t, herdr, root, "", "assignment", "show", *out.LastReply, "--project", "b", "--format", "json")
	if err != nil || !strings.Contains(shown, "Registrert: relasjonen backend b-app -\u003e b-app.") && !strings.Contains(shown, "Registrert: relasjonen backend b-app -> b-app.") {
		t.Fatalf("show %s, %v", shown, err)
	}
	if pending, err := runMessage(t, herdr, root, "", "agent", "message", "deliver", "--pending", "--project", "b", "--format", "json"); err != nil || strings.Contains(pending, sent.Assignment.ID) {
		t.Fatalf("deliver --pending %s, %v", pending, err)
	}
}

// A request the owner finishes before the command answers is given as it is
// then: created, and done.
func TestProjectRefreshGivesACreatedRequestThatIsAlreadyDone(t *testing.T) {
	root, herdr := refreshWorld(t, "b-plan")
	herdr.beforeSend = func() {
		store := refreshStore(t, root)
		taken, err := store.Take("ASSIGNMENT-1", 0, "claude:"+messageRecipientID)
		if err == nil {
			_, err = store.Done("ASSIGNMENT-1", taken.Holder.Claim)
		}
		if err != nil {
			t.Error(err)
		}
	}
	out, text := runRefresh(t, root, herdr, okCheck, "b", "--request", "--format", "json")
	r := out.Request
	if r == nil || !r.Created || r.Assignment != "ASSIGNMENT-1" || r.State != "done" || r.DoneAt == nil || r.TakenAt == nil || r.Delivery.Outcome != "delivered" || out.Error != nil {
		t.Fatalf("refresh = %s", text)
	}
}
