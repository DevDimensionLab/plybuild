package agentwork

import (
	"os"
	"reflect"
	"testing"
	"time"
)

func TestHumanFollowupIgnoresOpenQuestion(t *testing.T) {
	d, h, root, repo := questionWorkspace(t)
	target := Identity{"claude", "human-chosen-session", "workspace", "tab", "pane", "terminal"}
	askQuestion(t, h, root, repo, "human-followup", &target.Session)
	before := treeSnapshot(t, humanInputStore(t, root))
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	qualifyTestCallback(t, root, binary)
	now := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	sends := 0
	agents := []Observation{{Identity: target, Status: "idle", Ready: boolp(true)}}
	s := Service{Root: root, Now: func() time.Time { return now }, Runtime: &fakeRuntime{agents: agents}, Records: noPosts, Native: func() NativeSnapshot { return readNative(d, root) }, Send: func(got Identity, _ string) error {
		if got != target {
			t.Fatal("follow-up changed the selected transport identity")
		}
		sends++
		return nil
	}}
	ref := refIn(t, nil, agents, target.Pane)
	f, err := s.Register(s.onlyProject(), Draft{PublicationKey: "human-followup", OwnerRef: "owner", MandateRef: "mandate", Registrar: Registrar{Kind: HumanRequested, ActorRef: "human"}, TargetRef: ref, WaitKind: "status", WaitRef: ref, NextCheckAtUTC: s.now()})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		f, err = s.Dispatch(f.ID)
		if err != nil {
			t.Fatal(err)
		}
	}
	if sends != 1 || f.Transport.State != "sent" {
		t.Fatalf("human follow-up vetoed by an open question: sends=%d transport=%+v", sends, f.Transport)
	}
	if !reflect.DeepEqual(before, treeSnapshot(t, humanInputStore(t, root))) {
		t.Fatal("follow-up changed the separate question history")
	}
}
