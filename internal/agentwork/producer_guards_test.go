package agentwork

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func privateAnswerValues() []string {
	return []string{"/Users/me", "/uSeRs/me", "/private/file", "/home/me", "/tmp/build", "~/repo", `~\repo`, "xoxb-value", "xoxa-value", "xoxp-value", "xoxr-value", "xoxs-value", "xapp-value", "TOKEN=value", "password=value", "secret=value", "run 12345678-abcd-abcd-abcd-123456789abc"}
}
func TestProducerAnswerPrivacyBeforeStorage(t *testing.T) {
	for _, field := range []string{"summary", "done", "next", "blocker"} {
		for _, value := range privateAnswerValues() {
			t.Run(field+value, func(t *testing.T) {
				s, d, _ := fixture(t)
				f, e := s.Register(s.onlyProject(), d)
				if e != nil {
					t.Fatal(e)
				}
				before, e := s.read()
				if e != nil {
					t.Fatal(e)
				}
				m := mutation(f, "answer")
				m.Outcome = "fulfilled"
				m.Summary = "TA2E037F9 implementing guards"
				switch field {
				case "summary":
					m.Summary = value
				case "done":
					m.Done = value
				case "next":
					m.Next = value
				case "blocker":
					m.Blocker = value
				}
				if _, e = s.Mutate(f.ID, "recheck", m); e == nil || e.Error() != "followup_invalid_recheck" {
					t.Fatalf("private answer accepted: %v", e)
				}
				after, e := s.read()
				if e != nil || !reflect.DeepEqual(before, after) {
					t.Fatal("rejected answer changed store", e)
				}
				if _, e = s.RequestStatus(f.ID, m.RequestID); e == nil {
					t.Fatal("rejected request cached")
				}
				m.Summary = "TA2E037F9 still implementing"
				m.Done = "Updated internal/agentwork"
				m.Next = "Review"
				m.Blocker = "none"
				got, e := s.Mutate(f.ID, "recheck", m)
				if e != nil || got.State != "fulfilled" || got.Cycle != f.Cycle || len(got.History) != 0 || got.Transport.State != f.Transport.State {
					t.Fatal(got, e)
				}
				again, e := s.Mutate(f.ID, "recheck", m)
				if e != nil || !reflect.DeepEqual(got, again) {
					t.Fatal("idempotence", e)
				}
				m.Summary = "changed"
				if _, e = s.Mutate(f.ID, "recheck", m); e == nil {
					t.Fatal("request conflict lost")
				}
			})
		}
	}
}
func TestDispatchUsesPlyFromPATH(t *testing.T) {
	s, d, calls := fixture(t)
	d.NextCheckAtUTC = s.now()
	f, err := s.Register(s.onlyProject(), d)
	if err != nil {
		t.Fatal(err)
	}

	bin, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(bin, "test's ply")
	if err := os.WriteFile(target, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Base(target), filepath.Join(bin, "ply")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	var message string
	s.Send = func(_ Identity, m string) error {
		calls.Add(1)
		message = m
		return nil
	}

	got, err := s.Dispatch(f.ID)
	if err != nil || got.Transport.State != "sent" || calls.Load() != 1 {
		t.Fatalf("dispatch = %s, sends = %d, error = %v", got.Transport.State, calls.Load(), err)
	}
	if !strings.HasPrefix(message, "Status question from the user:") {
		t.Error("useful question must come first", message)
	}
	quoted := "'" + filepath.Join(bin, "test'\\''s ply") + "'"
	for _, text := range []string{
		"`" + quoted + " workflow followup show " + f.ID + " ",
		"`" + quoted + " workflow followup recheck " + f.ID + " ",
		"outcome=fulfilled", "UTF-16", "summary", "done", "next", "blocker", "generation", "cycle", "waiting", "no authority",
	} {
		if !strings.Contains(message, text) {
			t.Errorf("missing %q in prompt: %s", text, message)
		}
	}
}

func TestDispatchRequiresPlyBeforeClaim(t *testing.T) {
	s, d, calls := fixture(t)
	t.Setenv("PATH", t.TempDir())
	d.NextCheckAtUTC = s.now()
	f, err := s.Register(s.onlyProject(), d)
	if err != nil {
		t.Fatal(err)
	}
	before, err := s.read()
	if err != nil {
		t.Fatal(err)
	}

	got, err := s.Dispatch(f.ID)
	if err == nil || err.Error() != "followup_ply_not_found" {
		t.Errorf("dispatch error = %v, want followup_ply_not_found", err)
	}
	after, err := s.read()
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 || got.Transport.State != "not_sent" || !reflect.DeepEqual(before, after) {
		t.Fatalf("missing ply consumed cycle: transport = %+v, sends = %d", got.Transport, calls.Load())
	}
}

func TestProducerAnswerTextBoundaries(t *testing.T) {
	for _, field := range []string{"summary", "done", "next", "blocker"} {
		for _, v := range []string{strings.Repeat("😀", 128), strings.Repeat("😀", 128) + "x", "bad\ntext"} {
			t.Run(field+fmt.Sprint(len(v)), func(t *testing.T) {
				s, d, _ := fixture(t)
				f, e := s.Register(s.onlyProject(), d)
				if e != nil {
					t.Fatal(e)
				}
				m := mutation(f, "boundary")
				m.Outcome = "fulfilled"
				switch field {
				case "summary":
					m.Summary = v
				case "done":
					m.Done = v
				case "next":
					m.Next = v
				case "blocker":
					m.Blocker = v
				}
				_, e = s.Mutate(f.ID, "recheck", m)
				if (e == nil) != (v == strings.Repeat("😀", 128)) {
					t.Fatal("UTF-16/control boundary", e)
				}
			})
		}
	}
}

func TestProducerHistoricalIdempotentAnswerUnchanged(t *testing.T) {
	s, d, _ := fixture(t)
	f, e := s.Register(s.onlyProject(), d)
	if e != nil {
		t.Fatal(e)
	}
	m := mutation(f, "historical")
	m.Outcome = "fulfilled"
	m.Summary = "old /Users/private"
	old := f
	old.State = "fulfilled"
	old.Revision++
	old.Recheck = &Recheck{Summary: m.Summary, Outcome: m.Outcome, ReporterRef: f.TargetRef, Cycle: f.Cycle}
	e = s.locked(func(db *database) error {
		r := db.Records[f.ID]
		r.Value = old
		r.Requests[m.RequestID] = operation{Digest: hash(struct {
			Op       string
			Mutation Mutation
		}{"recheck", m}), Result: old}
		db.Records[f.ID] = r
		return s.save(db)
	})
	if e != nil {
		t.Fatal(e)
	}
	before, _ := s.read()
	got, e := s.Mutate(f.ID, "recheck", m)
	after, _ := s.read()
	if e != nil || got.Recheck.Summary != m.Summary || !reflect.DeepEqual(before, after) {
		t.Fatal("historical idempotent result was rewritten", got, e)
	}
}
