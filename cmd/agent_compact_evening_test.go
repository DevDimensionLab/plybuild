package cmd

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

const preparationRef = "ply:PLAN-358/evening-compaction"

func runEvening(t *testing.T, herdr *fakeCompactHerdr, now func() time.Time, args ...string) (string, error) {
	t.Helper()
	var elapsed time.Duration
	return runEveningWithClock(t, herdr, func() time.Time { return now().Add(elapsed) }, func(delay time.Duration) {
		elapsed += delay
	}, args...)
}

func runEveningWithClock(t *testing.T, herdr *fakeCompactHerdr, now func() time.Time, sleep func(time.Duration), args ...string) (string, error) {
	t.Helper()
	herdr.afterCompact = func(percent int) { recordTestClaudeContext(t, messageRecipientID, &percent, now()) }
	command := newAgentCompactCommand(agentMessageDependencies{
		register: agentRegisterDependencies{state: systemAbsoluteStateDirectory, workspace: workspace.SystemDependencies(), herdr: herdr, now: func() time.Time { return registerNow }},
		herdr:    herdr, now: now, sleep: sleep,
	})
	var stdout bytes.Buffer
	command.SetOut(&stdout)
	command.SetErr(&bytes.Buffer{})
	command.SilenceUsage, command.SilenceErrors = true, true
	command.SetArgs(append([]string{"evening"}, args...))
	err := command.Execute()
	return stdout.String(), err
}

func requireEveningResult(t *testing.T, out string, err error, outcome, reason string) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	var got eveningReport
	decodeAssignmentJSON(t, out, &got)
	if len(got.Agents) != 1 || got.Agents[0].Name != "b-plan" ||
		got.Agents[0].Outcome != outcome || got.Agents[0].Reason != reason || got.Counts[outcome] != 1 {
		t.Fatalf("evening = %s, want b-plan %s %s", out, outcome, reason)
	}
}

func eveningStore(t *testing.T) assignment.Store {
	t.Helper()
	project, err := resolveAssignmentProject(workspace.SystemDependencies(), "b")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := project.Data().Assignments()
	if err != nil {
		t.Fatal(err)
	}
	return assignment.Open(dir)
}

func eveningLoop(t *testing.T) {
	t.Helper()
	writeLoopRun(t, "new-evening-job", loop.Running, true)
	t.Setenv("PLY_LOOP_RUN_ID", loopRunID)
}

func TestEveningPreparation(t *testing.T) {
	for _, tc := range []struct {
		name, state, threshold, outcome, reason string
		send, storedOnly, duplicate, dry        bool
		context                                 string        // context use Herdr shows; "" is 40
		still                                   time.Duration // time since the status post; 0 is no post
		wantStillMinutes                        int
	}{
		{name: "low threshold and still", state: "idle", threshold: "40", context: "25", still: 30 * time.Minute, outcome: "skipped", reason: "preparation_pending", send: true, wantStillMinutes: 30},
		{name: "low threshold and still, dry run", state: "done", threshold: "40", context: "20", still: 45 * time.Minute, outcome: "would_send", dry: true, wantStillMinutes: 45},
		{name: "low threshold, not still long enough", state: "idle", threshold: "40", context: "25", still: 29*time.Minute + 59*time.Second, outcome: "skipped", reason: "below_threshold"},
		{name: "low threshold without status", state: "idle", threshold: "40", context: "39", outcome: "skipped", reason: "below_threshold"},
		{name: "below low threshold and still", state: "idle", threshold: "40", context: "19", still: time.Hour, outcome: "skipped", reason: "below_threshold"},
		{name: "high threshold without status", state: "idle", threshold: "40", context: "40", outcome: "skipped", reason: "preparation_pending", send: true},
		{name: "at threshold", state: "idle", threshold: "40", outcome: "skipped", reason: "preparation_pending", send: true},
		{name: "done", state: "done", threshold: "40", outcome: "skipped", reason: "preparation_pending", send: true},
		{name: "below threshold", state: "idle", threshold: "41", outcome: "skipped", reason: "below_threshold"},
		{name: "working", state: "working", threshold: "40", outcome: "skipped", reason: "agent_not_idle"},
		{name: "ambiguous", state: "idle", threshold: "40", outcome: "skipped", reason: "several_live_sessions", duplicate: true},
		{name: "dry run", state: "idle", threshold: "40", outcome: "would_send", dry: true},
		{name: "stored but not delivered", state: "idle", threshold: "40", outcome: "skipped", reason: "preparation_pending", storedOnly: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, herdr := compactWorld(t)
			herdr.agents[0].Status = tc.state
			context := tc.context
			if context == "" {
				context = "40"
			}
			percent, _ := strconv.Atoi(context)
			now := registerNow
			if tc.still > 0 {
				now = setEveningStatus(t, "claude:"+messageRecipientID, "w1:p2").Add(tc.still)
			}
			recordTestClaudeContext(t, messageRecipientID, &percent, now)
			if tc.storedOnly {
				herdr.screen = messageFieldTyped
			}
			if tc.duplicate {
				registerPost(t, agentregister.Record{Actor: "claude:" + messageSenderID, Name: "b-plan", Project: "b", Repo: "b-app"})
				herdr.agents = append(herdr.agents, herdrAgent("claude", messageSenderID, "w1:p3", "w1:t3", root))
			}
			args := []string{"--threshold", tc.threshold, "--format", "json"}
			if tc.dry {
				args = append(args, "--dry-run")
			} else {
				eveningLoop(t)
			}
			out, err := runEvening(t, herdr, func() time.Time { return now }, args...)
			requireEveningResult(t, out, err, tc.outcome, tc.reason)
			var report eveningReport
			decodeAssignmentJSON(t, out, &report)
			if got := report.Agents[0].StillMinutes; (got == nil) != (tc.wantStillMinutes == 0) || got != nil && *got != tc.wantStillMinutes {
				t.Fatalf("still_minutes in %s, want %d", out, tc.wantStillMinutes)
			}
			items, err := eveningStore(t).ListAll(assignment.Filter{View: assignment.ViewAll, Refs: []string{preparationRef}})
			if err != nil {
				t.Fatal(err)
			}
			wantStored := 0
			if tc.send || tc.storedOnly {
				wantStored = 1
			}
			if len(items.Items) != wantStored || (len(herdr.sent) == 1) != tc.send {
				t.Fatalf("messages %+v, typed %q", items.Items, herdr.sent)
			}
			if wantStored > 0 && items.Items[0].From != "loop:new-evening-job" {
				t.Fatalf("message sender %q", items.Items[0].From)
			}
			if wantStored > 0 {
				stored, err := eveningStore(t).Read(items.Items[0].ID)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(stored.Text, "ply-agent-self-learning") || !strings.Contains(stored.Text, "ply assignment done") {
					t.Fatalf("message %q does not ask for learning and done", stored.Text)
				}
			}
		})
	}
}

func TestEveningSkipsAgentWithoutRepo(t *testing.T) {
	for _, tc := range []struct {
		name, state, reason string
		dryRun              bool
	}{
		{name: "idle", state: "idle", reason: "no_repo"},
		{name: "dry run", state: "idle", reason: "no_repo", dryRun: true},
		{name: "busy", state: "working", reason: "agent_not_idle"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, herdr := compactWorld(t)
			herdr.agents[0].Status = tc.state
			percent := 40
			recordTestClaudeContext(t, messageRecipientID, &percent, registerNow)
			record := agentregister.Record{Actor: "claude:" + messageRecipientID, Name: "b-plan", Project: "b", Repo: "b-app"}
			registerPost(t, record)
			state, err := stateDirectory(systemAbsoluteStateDirectory).plyDir()
			if err != nil {
				t.Fatal(err)
			}
			digest := sha256.Sum256([]byte(record.Actor))
			postPath := filepath.Join(state, "agents", hex.EncodeToString(digest[:16])+".json")
			data, err := os.ReadFile(postPath)
			if err != nil {
				t.Fatal(err)
			}
			var post map[string]any
			if err := json.Unmarshal(data, &post); err != nil {
				t.Fatal(err)
			}
			delete(post, "repo")
			data, err = json.Marshal(post)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(postPath, data, 0600); err != nil {
				t.Fatal(err)
			}
			args := []string{"--format", "json"}
			if tc.dryRun {
				args = append(args, "--dry-run")
			} else {
				eveningLoop(t)
			}
			out, err := runEvening(t, herdr, func() time.Time { return registerNow }, args...)
			requireEveningResult(t, out, err, "skipped", tc.reason)
			if got := len(herdr.sent); got != 0 {
				t.Fatalf("sent %d messages, want none", got)
			}
		})
	}
}

// setEveningStatus sets actor's Ply status post in Project b, as ply
// agent-status does, and returns when it was reported.
func setEveningStatus(t *testing.T, actor, pane string) time.Time {
	t.Helper()
	project, err := resolveAssignmentProject(workspace.SystemDependencies(), "b")
	if err != nil {
		t.Fatal(err)
	}
	store, err := openAgentStatus(project)
	if err != nil {
		t.Fatal(err)
	}
	item, err := store.Set(actor, pane, "done", "", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	reported, err := time.Parse(time.RFC3339, item.ReportedAt)
	if err != nil {
		t.Fatal(err)
	}
	return reported
}

func TestEveningValidatesRuleFlags(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--low-threshold", "-1"}, "--low-threshold must be between 0 and 100"},
		{[]string{"--low-threshold", "101", "--threshold", "100"}, "--low-threshold must be between 0 and 100"},
		{[]string{"--low-threshold", "41"}, "--low-threshold must not be above --threshold"},
		{[]string{"--threshold", "15"}, "--low-threshold must not be above --threshold"},
		{[]string{"--idle-for", "0s"}, "--idle-for must be above zero"},
		{[]string{"--idle-for", "-5m"}, "--idle-for must be above zero"},
		{[]string{"--idle-for", "soon"}, "invalid value for --idle-for"},
	} {
		_, herdr := compactWorld(t)
		_, err := runEvening(t, herdr, func() time.Time { return registerNow }, append(tc.args, "--dry-run")...)
		requireAssignmentError(t, err, "assignment_invalid_arguments: "+tc.want)
	}
}

func TestEveningUsesPreparationHistory(t *testing.T) {
	for _, tc := range []struct {
		name, prior, outcome, reason string
		done, late, dry, tomorrow    bool
		alreadyCompacted             bool
		wantCompact                  bool
	}{
		{name: "prepared today", outcome: "skipped", reason: "preparation_pending"},
		{name: "done", done: true, outcome: "compacted", wantCompact: true},
		{name: "self-compacted after preparation", done: true, alreadyCompacted: true, outcome: "skipped", reason: "already_compacted"},
		{name: "already tried", done: true, prior: agentmessage.OutcomeCompacted, outcome: "skipped", reason: "already_attempted"},
		{name: "retry when nothing typed", done: true, prior: agentmessage.OutcomeNotCompacted, outcome: "compacted", wantCompact: true},
		{name: "wait for next run", done: true, late: true, outcome: "skipped", reason: "start_deadline_passed"},
		{name: "dry run", done: true, dry: true, outcome: "would_compact"},
		{name: "yesterday does not count", dry: true, tomorrow: true, outcome: "would_send"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, herdr := compactWorld(t)
			store := eveningStore(t)
			msg, err := store.AddMessage("Forbered komprimering etter agent-restart", "Forbered komprimering etter agent-restart\n", []string{"b-app"}, nil, "b-plan", "loop:compact-evening", preparationRef)
			if err != nil {
				t.Fatal(err)
			}
			if tc.done {
				taken, err := store.Take(msg.ID, 0, "test")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := store.Done(msg.ID, taken.Holder.Claim); err != nil {
					t.Fatal(err)
				}
			}
			start, err := time.Parse(time.RFC3339, msg.CreatedAt)
			if err != nil {
				t.Fatal(err)
			}
			if tc.tomorrow {
				start = start.Add(25 * time.Hour)
			}
			if tc.prior != "" {
				herdr.agents[0].Status = "idle"
				if tc.prior == agentmessage.OutcomeNotCompacted {
					herdr.screen = messageFieldTyped
				}
				recordPriorEveningAttempt(t, herdr, start, tc.prior)
				herdr.sent, herdr.screen, herdr.states = nil, messageFieldEmpty, []string{"working", "done"}
			}
			percent := 0
			if !tc.alreadyCompacted {
				percent = 40
			}
			recordTestClaudeContext(t, messageRecipientID, &percent, start.Add(time.Minute))
			start = start.Add(time.Minute)
			if !tc.dry {
				eveningLoop(t)
			}
			calls := 0
			now := func() time.Time {
				calls++
				if tc.late && calls > 1 {
					return start.Add(4*time.Minute + time.Second)
				}
				return start
			}
			args := []string{"--format", "json"}
			if tc.dry {
				args = append(args, "--dry-run")
			}
			out, err := runEvening(t, herdr, now, args...)
			requireEveningResult(t, out, err, tc.outcome, tc.reason)
			if (len(herdr.sent) == 1 && herdr.sent[0] == "/compact") != tc.wantCompact || !tc.wantCompact && len(herdr.sent) != 0 {
				t.Fatalf("typed %q", herdr.sent)
			}
			if tc.alreadyCompacted {
				log := compactLogJSON(t, herdr, root, "--project", "b")
				if len(log.Attempts) != 0 || len(log.Invalid) != 0 {
					t.Fatalf("unexpected compaction log %+v", log)
				}
			}
			items, err := store.ListAll(assignment.Filter{View: assignment.ViewAll, Refs: []string{preparationRef}})
			if err != nil || len(items.Items) != 1 {
				t.Fatalf("messages %+v, %v", items, err)
			}
		})
	}
}

func TestEveningWaitsForNewPreparation(t *testing.T) {
	for _, tc := range []struct {
		name, outcome, reason  string
		ready, stored, turnOff bool
		alreadyCompacted       bool
	}{
		{name: "done in this run", outcome: "compacted", ready: true},
		{name: "turned off during preparation", outcome: "skipped", reason: "compact_off", ready: true, turnOff: true},
		{name: "self-compacted in this run", outcome: "skipped", reason: "already_compacted", ready: true, alreadyCompacted: true},
		{name: "stored preparation done in this run", outcome: "compacted", ready: true, stored: true},
		{name: "pending at the deadline", outcome: "skipped", reason: "preparation_pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, herdr := compactWorld(t)
			if tc.turnOff {
				defineWakePlanner(t, root)
			}
			herdr.agents[0].Status = "idle"
			preparationPrompts := 1
			if tc.stored {
				herdr.screen = messageFieldTyped
				preparationPrompts = 0
			}
			eveningLoop(t)
			store := eveningStore(t)
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				percent := 40
				recordTestClaudeContext(t, messageRecipientID, &percent, start)
				var preparedID string
				sleep := func(delay time.Duration) {
					if tc.ready && preparedID == "" {
						items, err := store.ListAll(assignment.Filter{View: assignment.ViewAll, Refs: []string{preparationRef}})
						if err != nil || len(items.Items) != 1 || len(herdr.sent) != preparationPrompts {
							t.Fatalf("preparation at first wait: messages %+v, prompts %q, error %v", items, herdr.sent, err)
						}
						preparedID = items.Items[0].ID
						taken, err := store.Take(preparedID, 0, "test")
						if err != nil {
							t.Fatal(err)
						}
						if _, err := store.Done(preparedID, taken.Holder.Claim); err != nil {
							t.Fatal(err)
						}
						if tc.turnOff {
							writePlannerOverrides(t, root, "b", `{"b-plan":["compact"]}`)
						}
						herdr.screen = messageFieldEmpty
						if tc.alreadyCompacted {
							zero := 0
							recordTestClaudeContext(t, messageRecipientID, &zero, time.Now())
						}
						if !tc.stored {
							// The fake starts returning scripted states after any prompt.
							// The agent is done at both checks before /compact is typed.
							herdr.states = append([]string{"done", "done"}, herdr.states...)
						}
					}
					time.Sleep(delay)
				}
				out, err := runEveningWithClock(t, herdr, time.Now, sleep, "--format", "json")
				requireEveningResult(t, out, err, tc.outcome, tc.reason)
				if tc.alreadyCompacted || tc.turnOff {
					if len(herdr.sent) != preparationPrompts {
						t.Fatalf("prompts %q, want only the preparation", herdr.sent)
					}
				} else if tc.ready {
					var report eveningReport
					decodeAssignmentJSON(t, out, &report)
					if len(herdr.sent) != preparationPrompts+1 || herdr.sent[preparationPrompts] != "/compact" || report.Agents[0].Message != preparedID {
						t.Fatalf("prompts %q, report %s for preparation %q", herdr.sent, out, preparedID)
					}
				} else if elapsed := time.Since(start); elapsed != eveningStartWindow || len(herdr.sent) != 1 {
					t.Fatalf("returned after %s with prompts %q, want the full start window and one preparation", elapsed, herdr.sent)
				}
			})
		})
	}
}

func recordPriorEveningAttempt(t *testing.T, herdr *fakeCompactHerdr, now time.Time, outcome string) {
	t.Helper()
	percent := 40
	recordTestClaudeContext(t, messageRecipientID, &percent, now)
	herdr.afterCompact = func(percent int) { recordTestClaudeContext(t, messageRecipientID, &percent, now) }
	d := agentMessageDependencies{
		register: agentRegisterDependencies{state: systemAbsoluteStateDirectory, workspace: workspace.SystemDependencies(), now: func() time.Time { return registerNow }},
		herdr:    herdr, now: func() time.Time { return now }, sleep: func(delay time.Duration) { now = now.Add(delay) },
	}
	records, err := d.records()
	if err != nil {
		t.Fatal(err)
	}
	project, err := resolveAssignmentProject(d.register.workspace, "b")
	if err != nil {
		t.Fatal(err)
	}
	attempt, err := d.compact(project, records, agentRequester{name: "loop:compact-evening", loopRunID: loopRunID}, "b-plan")
	if err != nil || attempt.Outcome != outcome {
		t.Fatalf("prior = %+v, %v, want %q", attempt, err, outcome)
	}
}

func TestEveningRequiresLoopRun(t *testing.T) {
	_, herdr := compactWorld(t)
	_, err := runEvening(t, herdr, func() time.Time { return registerNow })
	requireAssignmentError(t, err, "assignment_invalid_arguments: PLY_LOOP_RUN_ID is required outside --dry-run")
}

func TestCompactionPreparationIsSharedAcrossRuns(t *testing.T) {
	_, h := compactWorld(t)
	d := agentMessageDependencies{
		register: agentRegisterDependencies{state: systemAbsoluteStateDirectory, workspace: workspace.SystemDependencies(), herdr: h, now: func() time.Time { return registerNow }},
		herdr:    h,
	}
	records, err := d.records()
	if err != nil {
		t.Fatal(err)
	}
	owner, skip := wakeOwner(agentregister.Merge(records, (&agentHerdrReading{agents: h.agents, listed: true}).register(), nil, nil), "b-plan")
	if skip != "" {
		t.Fatal(skip)
	}
	context := 40
	owner.Observed.ContextUsedPercent = &context
	synctest.Test(t, func(t *testing.T) {
		d.now, d.sleep = time.Now, time.Sleep
		started := d.now()
		wake := agentRequester{name: "loop:backlog-round-b-plan"}
		evening := agentRequester{name: "loop:compact-evening-ply"}
		wakeHistory := d.readEveningHistory(owner.Project, wake.name, started)
		eveningRead := d.readEveningHistory(owner.Project, evening.name, started)
		rule := eveningRule{threshold: 40, low: 20, idleFor: 30 * time.Minute}
		for _, run := range []struct {
			by      agentRequester
			history eveningHistory
		}{{wake, wakeHistory}, {evening, eveningRead}} {
			row := eveningAgentResult{Name: owner.Name, Project: owner.Project}
			if err := d.processEveningAgent(io.Discard, records, run.by, started, rule, false, run.history, owner, &row); err != nil {
				t.Fatal(err)
			}
		}
		messages, err := eveningStore(t).ListAll(assignment.Filter{View: assignment.ViewAll, Refs: []string{eveningRef}})
		if err != nil || len(messages.Items) != 1 || len(h.sent) != 1 {
			t.Fatalf("preparations %+v, prompts %q, error %v", messages.Items, h.sent, err)
		}
	})
}

func setRecipientStatus(t *testing.T, state string, duration time.Duration) {
	t.Helper()
	project, err := resolveAssignmentProject(workspace.SystemDependencies(), "b")
	if err != nil {
		t.Fatal(err)
	}
	store, err := openAgentStatus(project)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Set("claude:"+messageRecipientID, "w1:p2", state, "", duration); err != nil {
		t.Fatal(err)
	}
}

func startDelegate(t *testing.T, herdr *fakeCompactHerdr, root string, live bool) {
	t.Helper()
	starter := "b-plan"
	registerPost(t, agentregister.Record{Actor: "claude:delegate-session", Name: "b-delegate", Project: "b", Repo: "b-app", StartedByAgent: &starter})
	if live {
		herdr.agents = append(herdr.agents, herdrAgent("claude", "delegate-session", "w1:p4", "w1:t4", root))
	}
}

func eveningRow(t *testing.T, out string, err error, name string) eveningAgentResult {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	var report eveningReport
	decodeAssignmentJSON(t, out, &report)
	for _, row := range report.Agents {
		if row.Name == name {
			return row
		}
	}
	t.Fatalf("evening = %s, no row for %s", out, name)
	return eveningAgentResult{}
}

func TestEveningSkipsAgentWithWorkInProgress(t *testing.T) {
	for _, tc := range []struct {
		name, status, outcome, reason      string
		statusFor, after                   time.Duration
		delegate, liveDelegate, missingTab bool
	}{
		{name: "waiting for background work", status: "waiting_background", statusFor: time.Hour, outcome: "skipped", reason: "work_in_progress"},
		{name: "background work expired", status: "waiting_background", statusFor: time.Minute, after: time.Minute, outcome: "skipped", reason: "preparation_pending"},
		{name: "done", status: "done", statusFor: time.Hour, outcome: "skipped", reason: "preparation_pending"},
		{name: "live delegate", delegate: true, liveDelegate: true, outcome: "skipped", reason: "work_in_progress"},
		{name: "delegate pane without tab", delegate: true, liveDelegate: true, missingTab: true, outcome: "skipped", reason: "preparation_pending"},
		{name: "delegate without session", delegate: true, outcome: "skipped", reason: "preparation_pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, herdr := compactWorld(t)
			herdr.agents[0].Status = "idle"
			percent := 40
			recordTestClaudeContext(t, messageRecipientID, &percent, registerNow)
			if tc.delegate {
				startDelegate(t, herdr, root, tc.liveDelegate)
				if tc.missingTab {
					herdr.agents[len(herdr.agents)-1].Tab = ""
				}
			}
			eveningLoop(t)
			synctest.Test(t, func(t *testing.T) {
				if tc.status != "" {
					setRecipientStatus(t, tc.status, tc.statusFor)
				}
				time.Sleep(tc.after)
				out, err := runEvening(t, herdr, func() time.Time { return registerNow }, "--format", "json")
				row := eveningRow(t, out, err, "b-plan")
				if row.Outcome != tc.outcome || row.Reason != tc.reason {
					t.Fatalf("evening = %s, want b-plan %s %s", out, tc.outcome, tc.reason)
				}
			})
			items, err := eveningStore(t).ListAll(assignment.Filter{View: assignment.ViewAll, Refs: []string{preparationRef}})
			if err != nil {
				t.Fatal(err)
			}
			wantSent := tc.reason == "preparation_pending"
			if (len(items.Items) == 1) != wantSent || (len(herdr.sent) == 1) != wantSent || len(herdr.sent) > 1 {
				t.Fatalf("messages %+v, typed %q", items.Items, herdr.sent)
			}
		})
	}
}

func TestEveningDoesNotCompactPreparedAgentWithWorkInProgress(t *testing.T) {
	for _, tc := range []struct {
		name, outcome, reason string
		waiting, liveDelegate bool
	}{
		{name: "waiting for background work", waiting: true, outcome: "skipped", reason: "work_in_progress"},
		{name: "live delegate", liveDelegate: true, outcome: "skipped", reason: "work_in_progress"},
		{name: "no work in progress", outcome: "compacted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, herdr := compactWorld(t)
			store := eveningStore(t)
			msg, err := store.AddMessage(eveningTitle, eveningText, []string{"b-app"}, nil, "b-plan", "loop:compact-evening", preparationRef)
			if err != nil {
				t.Fatal(err)
			}
			taken, err := store.Take(msg.ID, 0, "test")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.Done(msg.ID, taken.Holder.Claim); err != nil {
				t.Fatal(err)
			}
			start, err := time.Parse(time.RFC3339, msg.CreatedAt)
			if err != nil {
				t.Fatal(err)
			}
			herdr.agents[0].Status = "idle"
			percent := 40
			recordTestClaudeContext(t, messageRecipientID, &percent, start)
			startDelegate(t, herdr, root, tc.liveDelegate)
			eveningLoop(t)
			synctest.Test(t, func(t *testing.T) {
				if tc.waiting {
					setRecipientStatus(t, "waiting_background", 4*time.Hour)
				}
				out, err := runEvening(t, herdr, func() time.Time { return start }, "--format", "json")
				row := eveningRow(t, out, err, "b-plan")
				if row.Outcome != tc.outcome || row.Reason != tc.reason {
					t.Fatalf("evening = %s, want b-plan %s %s", out, tc.outcome, tc.reason)
				}
			})
			if compacted := len(herdr.sent) == 1 && herdr.sent[0] == "/compact"; compacted != (tc.outcome == "compacted") || len(herdr.sent) > 1 {
				t.Fatalf("typed %q", herdr.sent)
			}
		})
	}
}

func TestEveningDoesNotCompactAgentThatStartedWorkDuringPreparation(t *testing.T) {
	_, herdr := compactWorld(t)
	herdr.agents[0].Status = "idle"
	eveningLoop(t)
	store := eveningStore(t)
	synctest.Test(t, func(t *testing.T) {
		percent := 40
		recordTestClaudeContext(t, messageRecipientID, &percent, time.Now())
		prepared := false
		sleep := func(delay time.Duration) {
			if !prepared {
				items, err := store.ListAll(assignment.Filter{View: assignment.ViewAll, Refs: []string{preparationRef}})
				if err != nil || len(items.Items) != 1 {
					t.Fatalf("preparation at first wait: messages %+v, error %v", items, err)
				}
				taken, err := store.Take(items.Items[0].ID, 0, "test")
				if err != nil {
					t.Fatal(err)
				}
				if _, err := store.Done(items.Items[0].ID, taken.Holder.Claim); err != nil {
					t.Fatal(err)
				}
				setRecipientStatus(t, "waiting_background", 4*time.Hour)
				herdr.states = append([]string{"done", "done"}, herdr.states...)
				prepared = true
			}
			time.Sleep(delay)
		}
		out, err := runEveningWithClock(t, herdr, time.Now, sleep, "--format", "json")
		requireEveningResult(t, out, err, "skipped", "work_in_progress")
		if len(herdr.sent) != 1 || herdr.sent[0] == "/compact" {
			t.Fatalf("prompts %q, want only the preparation", herdr.sent)
		}
	})
}

func TestEveningHonorsPlannerChoices(t *testing.T) {
	for _, tc := range []struct{ choice, outcome, reason string }{
		{"wake", "skipped", "wake_off"}, {"compact", "skipped", "compact_off"}, {"backlog", "would_send", ""},
	} {
		t.Run(tc.choice, func(t *testing.T) {
			root, h := compactWorld(t)
			defineWakePlanner(t, root)
			writePlannerOverrides(t, root, "b", `{"b-plan":["`+tc.choice+`"]}`)
			percent := 40
			recordTestClaudeContext(t, messageRecipientID, &percent, registerNow)
			out, err := runEvening(t, h, func() time.Time { return registerNow }, "--dry-run", "--format", "json")
			requireEveningResult(t, out, err, tc.outcome, tc.reason)
		})
	}
}
