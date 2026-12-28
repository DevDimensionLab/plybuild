package cmd

import (
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentstatus"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func TestPendingDeliveryTellsTheStarterOncePerSilentAssignment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root, herdr := messageWorld(t)
		d := messageDependencies(herdr, workspace.SystemDependenciesAt(root))
		d.now, d.register.now, d.sleep = time.Now, time.Now, time.Sleep
		store, err := d.register.store()
		if err != nil {
			t.Fatal(err)
		}
		delegate, err := store.Put(agentregister.Record{
			Actor: "codex:delegate-session", Name: "delegate", Role: "delegate", Provider: "codex",
			Project: "a", Repo: "a-app", Cwd: filepath.Join(root, "a", "app"),
			StartedBy: agentregister.StartedByPly, StartedByAgent: new("b-plan"),
		})
		if err != nil {
			t.Fatal(err)
		}
		herdr.agents = append(herdr.agents, herdrAgent("codex", "delegate-session", "w1:p3", "w1:t3", delegate.Cwd))
		coordinator, err := resolveAssignmentProject(d.register.workspace, "b")
		if err != nil {
			t.Fatal(err)
		}
		dir, err := coordinator.Data().Assignments()
		if err != nil {
			t.Fatal(err)
		}
		inbox := assignment.Open(dir)
		check := func(want int) []assignment.Summary {
			t.Helper()
			if _, err := d.deliverPending(io.Discard, ""); err != nil {
				t.Fatal(err)
			}
			list, err := inbox.ListAll(assignment.Filter{})
			if err != nil {
				t.Fatal(err)
			}
			var alerts []assignment.Summary
			for _, item := range list.Items {
				if strings.HasPrefix(item.Title, "delegate står ") {
					alerts = append(alerts, item.Summary)
				}
			}
			if len(alerts) != want {
				t.Fatalf("alerts = %+v, want %d (inbox: %+v)", alerts, want, list.Items)
			}
			return alerts
		}
		send := func(from, to, title string) {
			t.Helper()
			time.Sleep(time.Second)
			records, err := d.records()
			if err != nil {
				t.Fatal(err)
			}
			if to == "delegate" {
				const pad = "\x1b[48;2;65;69;76m          \x1b[0m"
				herdr.screen = pad + "\r\n\x1b[48;2;65;69;76m› \x1b[2mAsk Codex to do anything\x1b[0m\r\n" + pad
				defer func() { herdr.screen = messageFieldEmpty }()
			}
			sent, err := d.sendMessage(io.Discard, records, to, from, title, strings.NewReader(title), nil, nil, nil)
			if err != nil || sent.Delivery == nil || sent.Delivery.Outcome != agentmessage.OutcomeDelivered {
				t.Fatalf("send %s to %s: %+v, %v", from, to, sent.Delivery, err)
			}
		}

		check(0)
		herdr.agents[1].Status = "idle"
		alert := check(1)[0]
		want := "delegate står idle uten melding til deg siden " + delegate.RegisteredAt
		if alert.Title != want || alert.To != "b-plan" || len(herdr.sent) != 1 {
			t.Fatalf("alert = %+v, prompts = %q, want %q to b-plan", alert, herdr.sent, want)
		}
		taken, err := inbox.Take(alert.ID, 0, "claude:"+messageRecipientID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := inbox.Done(alert.ID, taken.Holder.Claim); err != nil {
			t.Fatal(err)
		}
		herdr.agents[1].Status = "done"
		check(1)

		send("b-plan", "delegate", "Påminnelse")
		check(1)
		send("delegate", "b-plan", "Første svar")
		check(1)
		send("b-plan", "delegate", "Neste oppdrag")
		send("delegate", "b-plan", "Svar på neste oppdrag")
		check(1)

		send("b-plan", "delegate", "Et nytt oppdrag")
		since := time.Now().UTC().Format(time.RFC3339)
		project, err := resolveAssignmentProject(d.register.workspace, "a")
		if err != nil {
			t.Fatal(err)
		}
		status, err := openAgentStatus(project)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := status.Set(delegate.Actor, herdr.agents[1].Pane, agentstatus.StateDone, "", time.Hour); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SetResume(delegate.Actor, "w1"); err != nil {
			t.Fatal(err)
		}
		herdr.agents = []agentwork.Observation{herdr.agents[0]}
		alert = check(2)[1]
		want = "delegate står done uten melding til deg siden " + since
		if alert.Title != want || alert.To != "b-plan" {
			t.Fatalf("alert = %+v, want %q to b-plan", alert, want)
		}
		check(2)
	})
}

func TestPendingDeliveryChecksDelegateWorkInProgress(t *testing.T) {
	for _, tc := range []struct {
		name                             string
		withChild, missingTab, wantAlert bool
	}{
		{name: "waiting for background work"},
		{name: "live delegate", withChild: true},
		{name: "delegate pane without tab", withChild: true, missingTab: true, wantAlert: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testPendingDeliveryChecksDelegateWorkInProgress(t, tc.withChild, tc.missingTab, tc.wantAlert)
		})
	}
}

func testPendingDeliveryChecksDelegateWorkInProgress(t *testing.T, withChild, missingTab, wantAlert bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		root, herdr := messageWorld(t)
		d := messageDependencies(herdr, workspace.SystemDependenciesAt(root))
		d.now, d.register.now, d.sleep = time.Now, time.Now, time.Sleep
		store, err := d.register.store()
		if err != nil {
			t.Fatal(err)
		}
		delegate, err := store.Put(agentregister.Record{
			Actor: "codex:delegate-session", Name: "delegate", Role: "delegate", Provider: "codex",
			Project: "a", Repo: "a-app", Cwd: filepath.Join(root, "a", "app"),
			StartedBy: agentregister.StartedByPly, StartedByAgent: new("b-plan"),
		})
		if err != nil {
			t.Fatal(err)
		}
		herdr.agents = append(herdr.agents, herdrAgent("codex", "delegate-session", "w1:p3", "w1:t3", delegate.Cwd))
		if withChild {
			child, err := store.Put(agentregister.Record{
				Actor: "codex:child-session", Name: "child", Role: "delegate", Provider: "codex",
				Project: "a", Repo: "a-app", Cwd: delegate.Cwd,
				StartedBy: agentregister.StartedByPly, StartedByAgent: &delegate.Name,
			})
			if err != nil {
				t.Fatal(err)
			}
			observation := herdrAgent("codex", "child-session", "w1:p4", "w1:t4", child.Cwd)
			if missingTab {
				observation.Tab = ""
			}
			herdr.agents = append(herdr.agents, observation)
		} else {
			project, err := resolveAssignmentProject(d.register.workspace, "a")
			if err != nil {
				t.Fatal(err)
			}
			status, err := openAgentStatus(project)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := status.Set(delegate.Actor, herdr.agents[1].Pane, agentstatus.StateWaitingBackground, "", time.Hour); err != nil {
				t.Fatal(err)
			}
		}
		herdr.agents[1].Status = "idle"
		if _, err := d.deliverPending(io.Discard, ""); err != nil {
			t.Fatal(err)
		}
		coordinator, err := resolveAssignmentProject(d.register.workspace, "b")
		if err != nil {
			t.Fatal(err)
		}
		dir, err := coordinator.Data().Assignments()
		if err != nil {
			t.Fatal(err)
		}
		list, err := assignment.Open(dir).ListAll(assignment.Filter{})
		if err != nil {
			t.Fatal(err)
		}
		gotAlert := slices.ContainsFunc(list.Items, func(item assignment.ViewItem) bool {
			return strings.HasPrefix(item.Title, "delegate står ")
		})
		if gotAlert != wantAlert {
			t.Fatalf("alert = %t, want %t (inbox: %+v)", gotAlert, wantAlert, list.Items)
		}
	})
}
