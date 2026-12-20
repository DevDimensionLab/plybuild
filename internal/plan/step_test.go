package plan

import (
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func stringPointer(s string) *string { return &s }

func addSpecExample(t *testing.T) (Store, string, View) {
	t.Helper()
	store, dir := testStore(t)
	added, err := store.Add([]byte(specExample), "ply-epic", "start")
	if err != nil {
		t.Fatal(err)
	}
	return store, dir, added
}

func TestSetStepChangesOnlyThatStepAsTheNextRevision(t *testing.T) {
	store, _, added := addSpecExample(t)
	set, err := store.SetStep("PLAN-1", "implement", StepChange{Status: stringPointer("active"), NextAction: stringPointer("Skriv tester")}, "plan-step-set", "Implementasjon startet")
	if err != nil {
		t.Fatal(err)
	}
	if set.Revision != 2 || set.Actor != "plan-step-set" || set.Reason != "Implementasjon startet" {
		t.Fatalf("revision %+v", set)
	}
	want := added.Plan
	want.Steps = append([]Step(nil), added.Plan.Steps...)
	want.Steps[1].Status, want.Steps[1].NextAction = "active", "Skriv tester"
	if !reflect.DeepEqual(set.Plan, want) {
		t.Fatalf("plan %+v", set.Plan)
	}
	if shown, err := store.Show("PLAN-1", 2); err != nil || encodeView(t, shown) != encodeView(t, set) {
		t.Fatalf("show %+v %v", shown, err)
	}
	if want := (Progress{Total: 4, Planned: 2, Active: 2}); set.Progress != want {
		t.Fatalf("progress %+v", set.Progress)
	}
}

func TestSetStepAppendsResultOnANewLine(t *testing.T) {
	store, _, _ := addSpecExample(t)
	first, err := store.SetStep("PLAN-1", "spec", StepChange{ResultAppend: "Spec skrevet"}, "a", "r")
	if err != nil || first.Plan.Steps[0].Result != "Spec skrevet" {
		t.Fatalf("created result %q %v", first.Plan.Steps[0].Result, err)
	}
	second, err := store.SetStep("PLAN-1", "spec", StepChange{ResultAppend: "Review grønn"}, "a", "r")
	if err != nil || second.Plan.Steps[0].Result != "Spec skrevet\nReview grønn" {
		t.Fatalf("appended result %q %v", second.Plan.Steps[0].Result, err)
	}
}

func TestSetStepKeepsTheAttentionRuleOfUpdate(t *testing.T) {
	store, dir, _ := addSpecExample(t)
	before := treeState(t, dir)
	_, err := store.SetStep("PLAN-1", "implement", StepChange{Status: stringPointer("waiting")}, "a", "r")
	if detail := requireClass(t, err, ClassInvalidArguments).Detail; !strings.Contains(detail, "step 2: status waiting requires attention") {
		t.Fatal(detail)
	}
	if after := treeState(t, dir); !reflect.DeepEqual(after, before) {
		t.Fatal("a refused change wrote")
	}

	attention := &Attention{Reason: "Velg lagring", Who: "eier", NeedsHuman: true}
	waiting, err := store.SetStep("PLAN-1", "implement", StepChange{Status: stringPointer("waiting"), Attention: attention}, "a", "r")
	if err != nil || !reflect.DeepEqual(waiting.Plan.Steps[1].Attention, attention) || !waiting.NeedsHuman {
		t.Fatalf("waiting %+v %v", waiting, err)
	}
	_, err = store.SetStep("PLAN-1", "implement", StepChange{ClearAttention: true}, "a", "r")
	requireClass(t, err, ClassInvalidArguments)
	active, err := store.SetStep("PLAN-1", "implement", StepChange{Status: stringPointer("active"), ClearAttention: true}, "a", "r")
	if err != nil || active.Plan.Steps[1].Attention != nil || active.NeedsHuman || active.Revision != 3 {
		t.Fatalf("cleared %+v %v", active, err)
	}
}

func TestSetStepRefusesUnknownStepAndEmptyChangeWithoutWriting(t *testing.T) {
	store, dir, _ := addSpecExample(t)
	before := treeState(t, dir)
	_, err := store.SetStep("PLAN-1", "missing", StepChange{Status: stringPointer("done")}, "a", "r")
	if detail := requireClass(t, err, ClassNotFound).Detail; detail != "PLAN-1 has no step missing" {
		t.Fatal(detail)
	}
	for name, change := range map[string]StepChange{
		"no change":       {},
		"bad status":      {Status: stringPointer("paused")},
		"set and clear":   {Attention: &Attention{Reason: "r", Who: "w"}, ClearAttention: true},
		"blank attention": {Attention: &Attention{Reason: " ", Who: "w"}},
		"control in next": {NextAction: stringPointer("a\x00b")},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := store.SetStep("PLAN-1", "spec", change, "a", "r")
			requireClass(t, err, ClassInvalidArguments)
		})
	}
	for name, args := range map[string][3]string{
		"bad plan id": {"PLAN-01", "spec", "a"},
		"bad step id": {"PLAN-1", "Spec", "a"},
		"blank actor": {"PLAN-1", "spec", " "},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := store.SetStep(args[0], args[1], StepChange{Status: stringPointer("done")}, args[2], "r")
			requireClass(t, err, ClassInvalidArguments)
		})
	}
	_, err = store.SetStep("PLAN-2", "spec", StepChange{Status: stringPointer("done")}, "a", "r")
	requireClass(t, err, ClassNotFound)
	if after := treeState(t, dir); !reflect.DeepEqual(after, before) {
		t.Fatal("a refused change wrote")
	}
}

func TestConcurrentSetStepOnTwoStepsKeepsBothChanges(t *testing.T) {
	store, _, _ := addSpecExample(t)
	const writers = 16
	errs := make([]error, writers)
	var start, done sync.WaitGroup
	start.Add(1)
	for i := 0; i < writers; i++ {
		done.Add(1)
		go func(i int) {
			defer done.Done()
			start.Wait()
			stepID := []string{"review", "deliver"}[i%2]
			_, errs[i] = store.SetStep("PLAN-1", stepID, StepChange{ResultAppend: fmt.Sprintf("writer %d", i)}, "a", "race")
		}(i)
	}
	start.Done()
	done.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("writer %d: %v", i, err)
		}
	}
	latest, err := store.Show("PLAN-1", 0)
	if err != nil || latest.Revision != writers+1 {
		t.Fatalf("latest %+v %v", latest, err)
	}
	for i := 0; i < writers; i++ {
		result := latest.Plan.Steps[2+i%2].Result
		if !strings.Contains(result+"\n", fmt.Sprintf("writer %d\n", i)) {
			t.Fatalf("writer %d lost from %q", i, result)
		}
	}
}
