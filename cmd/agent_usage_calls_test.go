package cmd

import (
	"bytes"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/workmeasure"
)

func TestPlannerCallsReadTheRecordedDateAndAttributeOnlyOneHeldBacklogMessage(t *testing.T) {
	w := newPlannerUsageWorld(t)
	const actor = "claude:call-session"
	w.post("alpha", "byggeplan", "planner", actor)
	w.write(w.claude("call-session"),
		plannerClaudeLine("before-midnight", "claude-opus-5-5", "2027-01-01T22:59:59Z", 100, 0, 900, 1),
		plannerClaudeLine("owned", "claude-opus-5-5", "2027-01-01T23:00:01Z", 100, 0, 900, 2),
		plannerClaudeLine("overlap", "claude-opus-5-5", "2027-01-01T23:00:03Z", 100, 0, 900, 3),
		plannerClaudeLine("after-release", "claude-opus-5-5", "2027-01-01T23:00:05Z", 100, 0, 900, 4),
		`{"type":"system","subtype":"compact_boundary","timestamp":"2027-01-01T23:00:06Z","compactMetadata":{"trigger":"auto","preTokens":1000,"durationMs":500}}`,
	)
	w.write(filepath.Join(strings.TrimSuffix(w.claude("call-session"), ".jsonl"), "subagents", "h.jsonl"),
		plannerClaudeLine("helper", "claude-haiku-5-5", "2027-01-01T23:00:08Z", 20, 0, 80, 5),
	)
	data := filepath.Join(w.root, "alpha", "data")
	b := backlog.Open(filepath.Join(data, "backlog"))
	item, err := b.Add("One", "Work one", "byggeplan")
	if err != nil {
		t.Fatal(err)
	}
	other, err := b.Add("Two", "Work two", "byggeplan")
	if err != nil {
		t.Fatal(err)
	}
	now := plannerUsageTime(t, "2027-01-01T23:00:00Z")
	a := assignment.Open(filepath.Join(data, "assignments")).WithClock(func() time.Time { return now })
	post := func(ref string) (string, string) {
		t.Helper()
		msg, err := a.AddMessage("Round", "Work", []string{"r"}, nil, "byggeplan", "loop:backlog-round-alpha", ref)
		if err != nil {
			t.Fatal(err)
		}
		claim, err := a.Take(msg.ID, 0, actor)
		if err != nil {
			t.Fatal(err)
		}
		return msg.ID, claim.Holder.Claim
	}
	id, claim := post(item.ID)
	now = now.Add(2 * time.Second)
	otherID, otherClaim := post(other.ID)
	now = now.Add(2 * time.Second)
	if _, err := a.Release(otherID, otherClaim); err != nil {
		t.Fatal(err)
	}
	now = now.Add(3 * time.Second)
	if _, err := a.Done(id, claim); err != nil {
		t.Fatal(err)
	}
	_ = w.record("2027-01-01T23:01:00Z")
	if err := os.RemoveAll(w.sessions.Claude); err != nil {
		t.Fatal(err)
	}

	run := func(agent, date string) (string, error) {
		t.Helper()
		command := newAgentUsageCommand(w.d.Dependencies, func() time.Time { return plannerUsageTime(t, "2027-01-01T23:02:00Z") })
		var out bytes.Buffer
		command.SetOut(&out)
		command.SetErr(&bytes.Buffer{})
		command.SetArgs([]string{"calls", "--project", "alpha", "--agent", agent, "--date", date, "--format", "json"})
		err := command.Execute()
		return out.String(), err
	}
	raw, err := run("byggeplan", "2027-01-02")
	if err != nil {
		t.Fatal(err)
	}
	var report struct {
		Kind, Date string
		PriceList  struct {
			ValidFrom *string `json:"valid_from"`
			Estimate  bool
		} `json:"price_list"`
		Calls []struct {
			Session, Binding string
			Helper           bool
			Item             *string  `json:"backlog_item"`
			Seconds          *float64 `json:"seconds_since_previous_call"`
			Cost             *float64 `json:"cost_usd"`
		}
		Compactions []struct {
			Previous *float64 `json:"seconds_since_previous_call"`
		}
	}
	if err := json.Unmarshal([]byte(raw), &report); err != nil {
		t.Fatal(err)
	}
	if report.Kind != "PlyPlannerCalls@1" || report.Date != "2027-01-02" || !report.PriceList.Estimate ||
		!reflect.DeepEqual(report.PriceList.ValidFrom, new("2027-01-02")) || len(report.Calls) != 4 || len(report.Compactions) != 1 {
		t.Fatalf("unexpected calls report: %s", raw)
	}
	first := report.Calls[0]
	if first.Session != workmeasure.SessionRef(actor) || first.Binding != "direct" || first.Helper ||
		!reflect.DeepEqual(first.Item, &item.ID) || !reflect.DeepEqual(first.Seconds, new(2.0)) || first.Cost == nil ||
		report.Calls[1].Item != nil || !reflect.DeepEqual(report.Calls[2].Item, &item.ID) ||
		!report.Calls[3].Helper || report.Calls[3].Seconds != nil || report.Calls[3].Cost == nil || math.Abs(*report.Calls[3].Cost-0.0000053) > 1e-12 ||
		!reflect.DeepEqual(report.Compactions[0].Previous, new(0.5)) || strings.Contains(raw, w.sessions.Claude) {
		t.Fatalf("unexpected call details: %s", raw)
	}
	for _, invalid := range []struct{ agent, date, detail string }{
		{"bygger", "2027-01-02", "plan agent"},
		{"byggeplan", "2026-12-19", "14 dates"},
		{"byggeplan", "2027-01-2", "YYYY-MM-DD"},
	} {
		if _, err := run(invalid.agent, invalid.date); err == nil || !strings.Contains(err.Error(), invalid.detail) {
			t.Errorf("%+v: error %v", invalid, err)
		}
	}
}
