package taskwork

import (
	"bytes"
	"regexp"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/canonicaljson"
)

func TestTaskIntegrationReadbackIsCanonicalAndHasOneAction(t *testing.T) {
	t.Parallel()
	fixture := newIntegrationJourneyFixture(t)
	input := TaskIntegrationInput{TaskID: "task", ExpectedResultOID: fixture.resultOID, ExpectedParentOID: fixture.oid}
	result, err := CheckTaskIntegration(fixture.dependencies, input)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := MarshalTaskIntegrationReadback(result.Readback)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := canonicaljson.DecodeStrict(encoded); err != nil || !bytes.Contains(encoded, []byte(`"kind":"WorkspaceTaskIntegrationReadback@6"`)) || bytes.HasSuffix(encoded, []byte("\n")) {
		t.Fatalf("readback = %s, error = %v", encoded, err)
	}
	text := RenderTaskIntegrationText(result.Readback)
	if strings.Count(text, "\n") != 7 || !strings.Contains(text, "Git changed: no") || !strings.Contains(text, "--confirm sha256:") {
		t.Fatalf("text = %q", text)
	}
}

func TestTaskIntegrationTextLabelsTheConfirmDigestBeforeCommitHashes(t *testing.T) {
	t.Parallel()
	fixture := newIntegrationJourneyFixture(t)
	input := TaskIntegrationInput{TaskID: "task", ExpectedResultOID: fixture.resultOID, ExpectedParentOID: fixture.oid}
	result, err := CheckTaskIntegration(fixture.dependencies, input)
	if err != nil {
		t.Fatal(err)
	}
	digest := integrationDigest(t, result.Readback)
	text := RenderTaskIntegrationText(result.Readback)
	lines := strings.Split(text, "\n")
	if len(lines) < 2 || lines[1] != "Confirm: "+digest || strings.Count(text, "Confirm: ") != 1 {
		t.Fatalf("text = %q", text)
	}
	firstHash := regexp.MustCompile(`[0-9a-f]{40,64}`).FindString(text)
	if "sha256:"+firstHash != digest {
		t.Fatalf("first hash %q is not the confirm digest %q in %q", firstHash, digest, text)
	}
}

func TestTaskIntegrationTextHasNoConfirmLineWithoutADigestToConfirm(t *testing.T) {
	t.Parallel()
	readback := WorkspaceTaskIntegrationReadback{Classification: "blocked", RecoveryStatus: "blocked", NextAction: IntegrationNextAction{Kind: "resolve_blocker", Reason: "Resolve it.", Argv: []string{}}}
	if text := RenderTaskIntegrationText(readback); strings.Contains(text, "Confirm:") {
		t.Fatalf("text = %q", text)
	}
}

func TestFormatThreeTaskShowPreservesNullableIntegrationReadback(t *testing.T) {
	t.Parallel()
	fixture := newWorkItemJourneyFixture(t)
	result, err := ShowTask(fixture.dependencies, "task")
	if err != nil {
		t.Fatal(err)
	}
	if result.Integration == nil || result.Integration.NextAction.Kind != "resolve_blocker" {
		t.Fatalf("integration = %#v", result.Integration)
	}
	encoded, err := MarshalTaskReadback(result)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encoded, []byte(`"task_result"`)) || !bytes.Contains(encoded, []byte(`"plan":null`)) {
		t.Fatalf("readback = %s", encoded)
	}
}

func TestTaskShowPreservesDurableIntegrationWhenLiveObservationFails(t *testing.T) {
	t.Parallel()
	fixture := newIntegrationJourneyFixture(t)
	input := TaskIntegrationInput{TaskID: "task", ExpectedResultOID: fixture.resultOID, ExpectedParentOID: fixture.oid}
	checked, err := CheckTaskIntegration(fixture.dependencies, input)
	if err != nil {
		t.Fatal(err)
	}
	input.Apply, input.Confirmation = true, integrationDigest(t, checked.Readback)
	if _, err := ApplyTaskIntegration(fixture.dependencies, input); err != nil {
		t.Fatal(err)
	}
	fixture.dependencies.IntegrationGit = unsupportedIntegrationGit{TaskIntegrationGit: fixture.dependencies.IntegrationGit}

	shown, err := ShowTask(fixture.dependencies, "task")
	if err != nil {
		t.Fatal(err)
	}
	if shown.Integration == nil || shown.Integration.Classification != "exact_effect" || shown.Integration.RecoveryStatus != "complete" || shown.Integration.NextAction.Kind != "none" {
		t.Fatalf("integration = %#v", shown.Integration)
	}
	encoded, err := MarshalTaskReadback(shown)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"authority":{`, `"intent":{`, `"attempt":{`, `"integration_result":{`, `"plan":null`} {
		if !bytes.Contains(encoded, []byte(field)) {
			t.Fatalf("readback does not preserve %s: %s", field, encoded)
		}
	}
}

func TestTaskShowKeepsDurableOutcomeSeparateFromFreshSourceObservation(t *testing.T) {
	t.Parallel()
	fixture := newIntegrationJourneyFixture(t)
	input := TaskIntegrationInput{TaskID: "task", ExpectedResultOID: fixture.resultOID, ExpectedParentOID: fixture.oid}
	checked, err := CheckTaskIntegration(fixture.dependencies, input)
	if err != nil {
		t.Fatal(err)
	}
	input.Apply, input.Confirmation = true, integrationDigest(t, checked.Readback)
	if _, err := ApplyTaskIntegration(fixture.dependencies, input); err != nil {
		t.Fatal(err)
	}
	runLocalGit(t, fixture.taskPath, "commit", "--allow-empty", "-m", "source moved after durable result")
	currentSourceOID := runLocalGit(t, fixture.taskPath, "rev-parse", "HEAD")

	shown, err := ShowTask(fixture.dependencies, "task")
	if err != nil {
		t.Fatal(err)
	}
	if shown.Integration == nil || shown.Integration.Classification != "exact_effect" || shown.Integration.RecoveryStatus != "complete" {
		t.Fatalf("integration = %#v", shown.Integration)
	}
	assertBaseGuidance(t, *shown.Integration)
	assertStoredSuccessNextAction(t, *shown.Integration)
	observedSource := integrationReadbackObject(t, integrationReadbackMember(t, shown.Integration.Value, "observed_source"), "observed_source")
	values := integrationReadbackObject(t, integrationReadbackMember(t, observedSource, "values"), "observed_source.values")
	freshness := integrationReadbackObject(t, integrationReadbackMember(t, observedSource, "freshness"), "observed_source.freshness")
	if got := integrationReadbackMember(t, values, "oid"); got != currentSourceOID {
		t.Fatalf("fresh observed source OID = %#v, want %s", got, currentSourceOID)
	}
	if got := integrationReadbackMember(t, freshness, "oid"); got != "fresh" {
		t.Fatalf("fresh observed source OID freshness = %#v", got)
	}
	authority := integrationReadbackObject(t, integrationReadbackMember(t, shown.Integration.Value, "authority"), "authority")
	plan := integrationReadbackObject(t, integrationReadbackMember(t, authority, "plan"), "authority.plan")
	authoritySource := integrationReadbackObject(t, integrationReadbackMember(t, plan, "observed_source"), "authority.plan.observed_source")
	if got := integrationReadbackMember(t, authoritySource, "oid"); got != fixture.resultOID {
		t.Fatalf("durable authority source OID = %#v, want %s", got, fixture.resultOID)
	}
	result := integrationReadbackObject(t, integrationReadbackMember(t, shown.Integration.Value, "integration_result"), "integration_result")
	if got := integrationReadbackMember(t, result, "outcome"); got != "exact_effect" {
		t.Fatalf("durable integration outcome = %#v", got)
	}
}
