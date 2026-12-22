package backlog

import (
	"reflect"
	"testing"
	"time"
)

func TestPhaseFollowsStatusThenOwnerQuestionThenNewThenLatestOutcome(t *testing.T) {
	const assessedAt = "2026-11-04T22:30:00Z"
	assessed := func(outcome Outcome, job string) Assessment {
		return Assessment{At: assessedAt, Outcome: outcome, Why: "w", Agent: fixtureAgent, Job: job}
	}
	open := func(notes []Note, assessments ...Assessment) Item {
		return Item{Status: StatusOpen, Notes: notes, Assessments: assessments}
	}
	note := func(at, author string) []Note { return []Note{{At: at, Text: "n", Author: author}} }
	const before, after = "2026-11-04T22:29:59Z", "2026-11-04T22:30:01Z"
	for _, test := range []struct {
		name    string
		item    Item
		waiting bool
		want    Phase
	}{
		{"no assessment", open(nil), false, PhaseNew},
		{"no assessment and notes", open(note(after, fixtureAgent)), false, PhaseNew},
		{"ready", open(nil, assessed(OutcomeReady, "")), false, "ready"},
		{"owner_choice", open(nil, assessed(OutcomeOwnerChoice, "")), false, "owner_choice"},
		{"unknown_cause", open(nil, assessed(OutcomeUnknownCause, "")), false, "unknown_cause"},
		{"other_owner", open(nil, assessed(OutcomeOtherOwner, "")), false, "other_owner"},
		{"close", open(nil, assessed(OutcomeClose, "")), false, "close"},
		{"the latest assessment counts", open(nil, assessed(OutcomeReady, ""), Assessment{At: after, Outcome: OutcomeClose, Agent: "other"}), false, "close"},
		{"done before everything else", Item{Status: StatusDone, Notes: note(after, "other"), Assessments: []Assessment{assessed(OutcomeReady, "")}}, true, PhaseDone},
		{"done without assessment", Item{Status: StatusDone}, false, PhaseDone},
		{"waiting on owner before the outcome", open(nil, assessed(OutcomeReady, "")), true, PhaseWaitingOnOwner},
		{"waiting on owner before new", open(nil), true, PhaseWaitingOnOwner},
		{"note by another after the assessment", open(note(after, "other"), assessed(OutcomeReady, "")), false, PhaseNew},
		{"note without author after the assessment", open(note(after, ""), assessed(OutcomeReady, "")), false, PhaseNew},
		{"note by the assessing agent after the assessment", open(note(after, fixtureAgent), assessed(OutcomeReady, "")), false, "ready"},
		{"note by the assessing job after the assessment", open(note(after, "loop:backlog-assess"), assessed(OutcomeOwnerChoice, "backlog-assess")), false, "owner_choice"},
		{"note by another loop job after the assessment", open(note(after, "loop:backlog-prioritize"), assessed(OutcomeOwnerChoice, "backlog-assess")), false, "owner_choice"},
		{"note by a loop job after an assessment without a job", open(note(after, "loop:backlog-prioritize"), assessed(OutcomeOwnerChoice, "")), false, "owner_choice"},
		{"note by another before the assessment", open(note(before, "other"), assessed(OutcomeReady, "")), false, "ready"},
		{"note by another in the same second", open(note(assessedAt, "other"), assessed(OutcomeReady, "")), false, "ready"},
		{"one later note by another among own notes", open([]Note{{At: after, Author: fixtureAgent}, {At: after, Author: "other"}, {At: after, Author: fixtureAgent}}, assessed(OutcomeReady, "")), false, PhaseNew},
		{"assessed again after the note by another", open(note(after, "other"), assessed(OutcomeReady, ""), Assessment{At: "2026-11-04T22:30:02Z", Outcome: OutcomeOtherOwner, Agent: fixtureAgent}), false, "other_owner"},
		{"times are compared as instants: earlier", open(note("2026-11-04T23:29:00+01:00", "other"), assessed(OutcomeReady, "")), false, "ready"},
		{"times are compared as instants: later", open(note("2026-11-04T21:31:00-01:00", "other"), assessed(OutcomeReady, "")), false, PhaseNew},
		{"note with an unreadable time", open(note("yesterday", "other"), assessed(OutcomeReady, "")), false, "ready"},
		{"outcome unknown to this version", open(nil, assessed("future", "")), false, "future"},
		{"other_owner by another agent than the item's", Item{Status: StatusOpen, Agent: "next-agent", Assessments: []Assessment{assessed(OutcomeOtherOwner, "")}}, false, PhaseNew},
		{"other_owner by the item's agent", Item{Status: StatusOpen, Agent: fixtureAgent, Assessments: []Assessment{assessed(OutcomeOtherOwner, "")}}, false, "other_owner"},
		{"another outcome by another agent than the item's", Item{Status: StatusOpen, Agent: "next-agent", Assessments: []Assessment{assessed(OutcomeReady, "")}}, false, "ready"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := test.item.Phase(test.waiting, false); got != test.want {
				t.Fatalf("phase = %q, want %q", got, test.want)
			}
		})
	}
}

func TestPhaseInWorkComesAfterTheOwnerQuestionAndBeforeNew(t *testing.T) {
	assessed := []Assessment{{At: "2026-11-04T22:30:00Z", Outcome: OutcomeReady, Why: "w", Agent: fixtureAgent}}
	noted := []Note{{At: "2026-11-04T22:30:01Z", Text: "n", Author: "other"}}
	for _, test := range []struct {
		name            string
		item            Item
		waiting, inWork bool
		want            Phase
	}{
		{"done before in_work", Item{Status: StatusDone, Assessments: assessed}, true, true, PhaseDone},
		{"waiting on owner before in_work", Item{Status: StatusOpen, Assessments: assessed}, true, true, PhaseWaitingOnOwner},
		{"in_work before new without assessment", Item{Status: StatusOpen}, false, true, PhaseInWork},
		{"in_work before new after a note", Item{Status: StatusOpen, Notes: noted, Assessments: assessed}, false, true, PhaseInWork},
		{"in_work before the outcome", Item{Status: StatusOpen, Assessments: assessed}, false, true, PhaseInWork},
		{"the outcome without in_work", Item{Status: StatusOpen, Assessments: assessed}, false, false, "ready"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := test.item.Phase(test.waiting, test.inWork); got != test.want {
				t.Fatalf("phase = %q, want %q", got, test.want)
			}
		})
	}
	if !ValidPhase(PhaseInWork) || PhaseValues != "done, waiting_on_owner, in_work, waiting_on_item, new, "+OutcomeValues {
		t.Fatalf("in_work is not a listed phase: %s", PhaseValues)
	}
}

func TestListGivesPhaseNoteTimesAndTheOwnerQuestionPhase(t *testing.T) {
	store := testStore(t, 0x01, 0x01, 0x01, 0x01, 0x02, 0x02, 0x02, 0x02, 0x03, 0x03, 0x03, 0x03)
	now := fixedTime
	store.now = func() time.Time { now = now.Add(time.Minute); return now }
	ids := map[string]string{}
	for _, title := range []string{"ready", "noted", "closed"} {
		item, err := store.Add(title, "x", fixtureAgent)
		if err != nil {
			t.Fatal(err)
		}
		ids[title] = item.ID
		if _, err := store.Assess(item.ID, Assessment{Outcome: OutcomeReady, Why: "w", Agent: fixtureAgent, Job: "backlog-assess"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.AddNoteAs(ids["noted"], "own", "loop:backlog-assess"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddNoteAs(ids["noted"], "from someone else", "other"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetStatus(ids["closed"], StatusDone); err != nil {
		t.Fatal(err)
	}
	phases := func(result ListResult) map[string]Phase {
		got := map[string]Phase{}
		for _, item := range result.Items {
			got[item.Title] = item.Phase
		}
		return got
	}
	result, err := store.List()
	if want := map[string]Phase{"ready": "ready", "noted": PhaseNew, "closed": PhaseDone}; err != nil || !reflect.DeepEqual(phases(result), want) {
		t.Fatalf("phases = %v, %v, want %v", phases(result), err, want)
	}
	for _, item := range result.Items {
		want := []NoteTime(nil)
		if item.Title == "noted" {
			want = []NoteTime{{At: "2026-11-04T21:37:00Z", Author: "loop:backlog-assess"}, {At: "2026-11-04T21:38:00Z", Author: "other"}}
		}
		if !reflect.DeepEqual(item.NoteTimes, want) {
			t.Fatalf("note times of %s = %+v, want %+v", item.Title, item.NoteTimes, want)
		}
	}
	result.SetPhases(map[string]bool{ids["ready"]: true, ids["noted"]: true, ids["closed"]: true, "20261104-ffffffff": true}, nil)
	if want := map[string]Phase{"ready": PhaseWaitingOnOwner, "noted": PhaseWaitingOnOwner, "closed": PhaseDone}; !reflect.DeepEqual(phases(result), want) {
		t.Fatalf("phases with owner questions = %v, want %v", phases(result), want)
	}
	result.SetPhases(nil, map[string]bool{ids["noted"]: true, ids["closed"]: true})
	if want := map[string]Phase{"ready": "ready", "noted": PhaseInWork, "closed": PhaseDone}; !reflect.DeepEqual(phases(result), want) {
		t.Fatalf("phases with an Epic at work = %v, want %v", phases(result), want)
	}
	result.SetPhases(nil, nil)
	if want := map[string]Phase{"ready": "ready", "noted": PhaseNew, "closed": PhaseDone}; !reflect.DeepEqual(phases(result), want) {
		t.Fatalf("phases without owner questions = %v, want %v", phases(result), want)
	}
}
