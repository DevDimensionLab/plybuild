package backlog

import (
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func TestWaitProjectIDFollowsTheWorkspaceRule(t *testing.T) {
	if projectID.String() != workspace.IdentifierPattern.String() {
		t.Fatalf("projectID = %s, workspace = %s", projectID, workspace.IdentifierPattern)
	}
}

func TestWaitProjectIDAcceptsWhatTheWorkspaceAccepts(t *testing.T) {
	for _, value := range []string{"", "a", "ply", "ply-cli", "a1-b2", "Ply", "1ply", "ply-", "ply--cli", "ply_cli", "æ", strings.Repeat("a", 63), strings.Repeat("a", 64)} {
		if got, want := validProjectID(value), workspace.ValidateIdentifier("project", value) == nil; got != want {
			t.Errorf("validProjectID(%q) = %t, workspace accepts %t", value, got, want)
		}
	}
}

func TestPhaseReadsTheWaitedOnItemFromItsOwnProject(t *testing.T) {
	random := []byte{0x47, 0x53, 0x0e, 0x79}
	store, other := testStore(t, append(random, 0x11, 0x22, 0x33, 0x44)...), testStore(t, random...)
	target, err := store.Add("Samme ID her", "x", fixtureAgent)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Add("Samme ID der", "x", fixtureAgent); err != nil {
		t.Fatal(err)
	}
	dependent, err := store.Add("Venter", "x", fixtureAgent)
	if err != nil {
		t.Fatal(err)
	}
	store = store.WithProjects(func(project string) (Store, error) { return other, nil })
	if _, err := store.SetWait(dependent.ID, "other", target.ID); err != nil {
		t.Fatal(err)
	}
	phase := func() (Phase, bool) {
		t.Helper()
		list, err := store.List()
		if err != nil {
			t.Fatal(err)
		}
		item, err := store.Read(dependent.ID)
		if err != nil {
			t.Fatal(err)
		}
		open, err := store.DependencyOpen(item.WaitsOn)
		if err != nil {
			t.Fatal(err)
		}
		for _, summary := range list.Items {
			if summary.ID == dependent.ID {
				return summary.Phase, open
			}
		}
		t.Fatal("dependent item not listed")
		return "", false
	}
	for _, step := range []struct {
		here, there Status
		want        Phase
	}{{StatusDone, StatusOpen, PhaseWaitingOnItem}, {StatusOpen, StatusDone, PhaseNew}} {
		if _, err := store.SetStatus(target.ID, step.here); err != nil {
			t.Fatal(err)
		}
		if _, err := other.SetStatus(target.ID, step.there); err != nil {
			t.Fatal(err)
		}
		if got, open := phase(); got != step.want || open != (step.want == PhaseWaitingOnItem) {
			t.Fatalf("here %s, there %s: phase %s, open %t", step.here, step.there, got, open)
		}
	}
}
