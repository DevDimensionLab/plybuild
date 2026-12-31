package engagement

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentstatus"
	"github.com/devdimensionlab/plybuild/internal/loop"
)

var waitNow = time.Date(2026, 12, 31, 19, 12, 30, 0, time.UTC)

func minute(m int) time.Time { return time.Date(2026, 12, 31, 18, m, 0, 0, time.UTC) }

func stamp(m int) string { return minute(m).Format(time.RFC3339) }

func planner(name, state, ref string, reported int, expired bool) agentregister.Agent {
	a := agentregister.Agent{Record: agentregister.Record{Actor: "claude:" + name, Name: name, Role: agentregister.RolePlanner}}
	if state != "" {
		a.Status = &agentregister.Status{Item: agentstatus.Item{State: state, Ref: ref, ReportedAt: stamp(reported), ExpiresAt: stamp(reported + 30), Expired: expired}}
	}
	return a
}

func wakeJob(id, owner, schedule string, enabled, requested bool) loop.Job {
	job := loop.Job{ID: id, Type: loop.WakeJob, Owner: owner, Schedule: schedule, Enabled: enabled}
	if requested {
		job.RequestedRunAt = &waitNow
	}
	return job
}

func skipped(code string) *loop.Run {
	return &loop.Run{Status: loop.Skipped, Error: &loop.Error{Code: code}}
}

func ptr[T any](v T) *T { return &v }

// rounds gives the wake jobs and the latest run of each, and notes which
// runs were read.
type rounds struct {
	jobs []loop.Job
	last map[string]*loop.Run
	read []string
}

func (r *rounds) facts(f WaitFacts) WaitFacts {
	f.Rounds = func() ([]loop.Job, error) { return r.jobs, nil }
	f.LastRun = func(job string) (*loop.Run, error) {
		r.read = append(r.read, job)
		if run, found := r.last[job]; found && run == nil {
			return nil, errors.New("unreadable run")
		}
		return r.last[job], nil
	}
	return f
}

func TestWaitingTakesTheFirstRuleThatHolds(t *testing.T) {
	publication := &Publication{Project: "ply", Repo: "ply", Agent: "", Run: "20261231T185807738Z-58e5022c"}
	r := &rounds{
		jobs: []loop.Job{
			wakeJob("round-expired", "expired-background", "0 * * * *", true, false),
			wakeJob("round-skipped", "skipped", "0 * * * *", true, false),
			wakeJob("round-requested", "requested", "0 * * * *", true, true),
			wakeJob("round-carded", "carded", "0 * * * *", true, false),
			wakeJob("round-working", "working", "0 * * * *", true, false),
		},
		last: map[string]*loop.Run{
			"round-expired": skipped(loop.OwnerNotIdle), "round-skipped": skipped(loop.MachineBusy), "round-requested": {Status: loop.OK},
		},
	}
	facts := r.facts(WaitFacts{
		Now: waitNow,
		Agents: []agentregister.Agent{
			planner("carded", agentstatus.StateWorking, "PLAN-1", 1, false),
			planner("delegating", agentstatus.StateWaitingBackground, "ASSIGNMENT-7", 2, false),
			planner("backgrounded", agentstatus.StateWaitingBackground, "PLAN-358", 3, false),
			planner("expired-background", agentstatus.StateWaitingBackground, "ASSIGNMENT-7", 4, true),
			planner("working", agentstatus.StateWorking, "ASSIGNMENT-9", 5, false),
			planner("skipped", agentstatus.StateDone, "", 6, false),
			planner("requested", agentstatus.StateDone, "", 7, false),
			planner("asked-by-session", agentstatus.StateDone, "", 8, false),
		},
		Cards: []Card{
			{QuestionID: "hiq_card", Agent: "carded", Asked: minute(9), PublicationKey: "review/20261231t185807738z-58e5022c"},
			{QuestionID: "hiq_session", Actor: "claude:asked-by-session", Asked: minute(10), PublicationKey: "plain"},
		},
		Publication: func(key string) (*Publication, error) {
			if key == "review/20261231t185807738z-58e5022c" {
				return publication, nil
			}
			return nil, nil
		},
		Delegated: func(ref string) (bool, error) { return ref == "ASSIGNMENT-7", nil },
		Title: func(ref string) (*string, error) {
			if ref == "ASSIGNMENT-9" {
				return ptr("Bygg: waiting"), nil
			}
			return nil, nil
		},
	})
	hour := time.Date(2026, 12, 31, 20, 0, 0, 0, time.UTC)
	next := time.Date(2026, 12, 31, 19, 13, 0, 0, time.UTC)
	want := []Wait{
		{Agent: "asked-by-session", Kind: WaitCard, Since: ptr(minute(10)), QuestionID: "hiq_session"},
		{Agent: "backgrounded", Kind: WaitBackground, Since: ptr(minute(3)), Ref: "PLAN-358"},
		{Agent: "carded", Kind: WaitCard, Since: ptr(minute(9)), QuestionID: "hiq_card", Publication: publication},
		{Agent: "delegating", Kind: WaitDelegate, Since: ptr(minute(2)), Ref: "ASSIGNMENT-7"},
		{Agent: "expired-background", Kind: WaitRoundSkipped, Since: ptr(minute(34)), NextRunAt: &hour, Reason: loop.OwnerNotIdle},
		{Agent: "requested", Kind: WaitRound, Since: ptr(minute(7)), NextRunAt: &next},
		{Agent: "skipped", Kind: WaitRoundSkipped, Since: ptr(minute(6)), NextRunAt: &hour, Reason: loop.MachineBusy},
		{Agent: "working", Kind: WaitWorking, Since: ptr(minute(5)), Ref: "ASSIGNMENT-9", Title: ptr("Bygg: waiting")},
	}
	got, err := Waiting(facts)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Waiting =\n%+v, %v\nwant\n%+v", got, err, want)
	}
	slices.Sort(r.read)
	if !slices.Equal(r.read, []string{"round-expired", "round-requested", "round-skipped"}) {
		t.Errorf("runs read = %v; want only those of planners the round rule reaches", r.read)
	}
}

func TestWaitingLeavesOutPlannersInWorkGoneOrUnknownAndRowsWhatPlyKnows(t *testing.T) {
	gone := planner("gone", agentstatus.StateDone, "", 1, false)
	gone.Deviations = []string{agentregister.DeviationGone}
	delegate := planner("delegate", agentstatus.StateDone, "", 1, false)
	delegate.Role = "delegate"
	older := planner("twice", agentstatus.StateWorking, "ASSIGNMENT-1", 1, false)
	newer := planner("twice", agentstatus.StateDone, "", 2, false)
	newer.Actor = "claude:twice-again"
	r := &rounds{jobs: []loop.Job{
		wakeJob("in-work", "in-work", "0 * * * *", true, false),
		wakeJob("gone", "gone", "0 * * * *", true, false),
		wakeJob("no-status", "no-status", "0 * * * *", true, false),
	}}
	facts := r.facts(WaitFacts{
		Now: waitNow,
		Agents: []agentregister.Agent{
			planner("in-work", agentstatus.StateDone, "", 1, false), gone, delegate,
			planner("unknown", "", "", 0, false), planner("no-round", agentstatus.StateDone, "", 3, false),
			planner("no-status", "", "", 0, false), older, newer,
		},
		InWork: map[string]bool{"in-work": true},
		Cards:  []Card{{QuestionID: "hiq_gone", Agent: "gone", Asked: minute(1)}, {QuestionID: "hiq_delegate", Agent: "delegate", Asked: minute(1)}},
	})
	hour := time.Date(2026, 12, 31, 20, 0, 0, 0, time.UTC)
	want := []Wait{
		{Agent: "no-round", Kind: WaitRound, Since: ptr(minute(3))},
		{Agent: "no-status", Kind: WaitRound, NextRunAt: &hour},
		{Agent: "twice", Kind: WaitRound, Since: ptr(minute(2))},
	}
	if got, err := Waiting(facts); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Waiting =\n%+v, %v\nwant\n%+v", got, err, want)
	}
}

func TestWaitingShowsThePlannersOldestCard(t *testing.T) {
	facts := WaitFacts{
		Now:    waitNow,
		Agents: []agentregister.Agent{planner("carded", agentstatus.StateDone, "", 1, false)},
		Cards: []Card{
			{QuestionID: "hiq_newer", Agent: "carded", Asked: minute(20)},
			{QuestionID: "hiq_oldest", Agent: "carded", Asked: minute(5)},
			{QuestionID: "hiq_other", Agent: "other", Asked: minute(1)},
		},
		Publication: func(string) (*Publication, error) { return nil, nil },
	}
	got, err := Waiting(facts)
	if err != nil || len(got) != 1 || got[0].QuestionID != "hiq_oldest" || !got[0].Since.Equal(minute(5)) {
		t.Fatalf("Waiting = %+v, %v; want the card hiq_oldest", got, err)
	}
}

func TestWaitingUsesTheEnabledWakeJobWithTheEarliestNextRunAndNoTimeForADisabledOne(t *testing.T) {
	r := &rounds{
		jobs: []loop.Job{
			wakeJob("a-disabled", "several", "* * * * *", false, true),
			wakeJob("b-hourly", "several", "0 * * * *", true, false),
			wakeJob("c-quarter", "several", "*/15 * * * *", true, false),
			wakeJob("only-disabled", "disabled", "* * * * *", false, true),
		},
		last: map[string]*loop.Run{"a-disabled": skipped(loop.WakeOff), "c-quarter": skipped(loop.MachineBusy), "only-disabled": skipped(loop.WakeOff)},
	}
	facts := r.facts(WaitFacts{
		Now:    waitNow,
		Agents: []agentregister.Agent{planner("several", agentstatus.StateDone, "", 1, false), planner("disabled", agentstatus.StateDone, "", 2, false)},
	})
	quarter := time.Date(2026, 12, 31, 19, 15, 0, 0, time.UTC)
	want := []Wait{
		{Agent: "disabled", Kind: WaitRoundSkipped, Since: ptr(minute(2)), Reason: loop.WakeOff},
		{Agent: "several", Kind: WaitRoundSkipped, Since: ptr(minute(1)), NextRunAt: &quarter, Reason: loop.MachineBusy},
	}
	if got, err := Waiting(facts); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Waiting =\n%+v, %v\nwant\n%+v", got, err, want)
	}
}

func TestWaitingKeepsWhatCanBeReadWhenALookupFails(t *testing.T) {
	failed := errors.New("unreadable")
	r := &rounds{
		jobs: []loop.Job{wakeJob("broken", "broken-run", "0 * * * *", true, false)},
		last: map[string]*loop.Run{"broken": nil},
	}
	facts := r.facts(WaitFacts{
		Now: waitNow,
		Agents: []agentregister.Agent{
			planner("carded", agentstatus.StateDone, "", 1, false),
			planner("delegating", agentstatus.StateWaitingBackground, "ASSIGNMENT-7", 2, false),
			planner("working", agentstatus.StateWorking, "ASSIGNMENT-9", 3, false),
			planner("broken-run", agentstatus.StateDone, "", 4, false),
		},
		Cards:       []Card{{QuestionID: "hiq_card", Agent: "carded", Asked: minute(5), PublicationKey: "review/x"}},
		Publication: func(string) (*Publication, error) { return nil, failed },
		Delegated:   func(string) (bool, error) { return false, failed },
		Title:       func(string) (*string, error) { return nil, failed },
	})
	want := []Wait{
		{Agent: "carded", Kind: WaitCard, Since: ptr(minute(5)), QuestionID: "hiq_card"},
		{Agent: "delegating", Kind: WaitBackground, Since: ptr(minute(2)), Ref: "ASSIGNMENT-7"},
		{Agent: "working", Kind: WaitWorking, Since: ptr(minute(3)), Ref: "ASSIGNMENT-9"},
	}
	got, err := Waiting(facts)
	if err == nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Waiting =\n%+v, %v\nwant\n%+v and an error", got, err, want)
	}
	facts.Rounds = func() ([]loop.Job, error) { return nil, failed }
	if got, err := Waiting(facts); err == nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("Waiting without wake jobs =\n%+v, %v\nwant\n%+v and an error", got, err, want)
	}
}

func TestWaitJSONHasTheFieldsOfItsKind(t *testing.T) {
	hour := time.Date(2026, 12, 31, 20, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		wait Wait
		want string
	}{
		{Wait{Agent: "a", Kind: WaitCard, Since: ptr(minute(1)), QuestionID: "hiq_1", Publication: &Publication{Project: "ply", Repo: "ply", Run: "r"}},
			`{"agent":"a","kind":"card","since":"2026-12-31T18:01:00Z","question_id":"hiq_1","publication":{"project":"ply","repo":"ply","agent":"","run":"r"}}`},
		{Wait{Agent: "a", Kind: WaitCard, QuestionID: "hiq_1"},
			`{"agent":"a","kind":"card","since":null,"question_id":"hiq_1","publication":null}`},
		{Wait{Agent: "a", Kind: WaitDelegate, Since: ptr(minute(1)), Ref: "ASSIGNMENT-7"},
			`{"agent":"a","kind":"delegate","since":"2026-12-31T18:01:00Z","ref":"ASSIGNMENT-7"}`},
		{Wait{Agent: "a", Kind: WaitBackground, Since: ptr(minute(1)), Ref: "PLAN-1"},
			`{"agent":"a","kind":"background","since":"2026-12-31T18:01:00Z","ref":"PLAN-1"}`},
		{Wait{Agent: "a", Kind: WaitWorking, Since: ptr(minute(1)), Ref: "x"},
			`{"agent":"a","kind":"working","since":"2026-12-31T18:01:00Z","ref":"x","title":null}`},
		{Wait{Agent: "a", Kind: WaitRound},
			`{"agent":"a","kind":"round","since":null,"next_run_at":null}`},
		{Wait{Agent: "a", Kind: WaitRoundSkipped, Since: ptr(minute(1)), NextRunAt: &hour, Reason: loop.WakeOff},
			`{"agent":"a","kind":"round_skipped","since":"2026-12-31T18:01:00Z","next_run_at":"2026-12-31T20:00:00Z","reason":"wake_off"}`},
	} {
		got, err := json.Marshal(tc.wait)
		if err != nil || string(got) != tc.want {
			t.Errorf("json(%+v) = %s, %v; want %s", tc.wait, got, err, tc.want)
		}
	}
}
