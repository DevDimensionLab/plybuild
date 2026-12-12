package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

func TestFollowupRetargetRemoved(t *testing.T) {
	for _, args := range [][]string{{"retarget", "id", "--file", "unused"}, {"--help"}} {
		c := newFollowupCommand(func(string) (*agentwork.Service, error) { t.Fatal("removed command reached service"); return nil, nil })
		var out bytes.Buffer
		c.SetOut(&out)
		c.SetErr(&out)
		c.SetArgs(args)
		err := c.Execute()
		if args[0] == "retarget" {
			if err == nil || !strings.Contains(err.Error(), `unknown command "retarget"`) {
				t.Fatalf("removed command: %v", err)
			}
		} else if err != nil || strings.Contains(out.String(), "retarget") {
			t.Fatalf("help: %v %s", err, out.String())
		}
	}
	found := map[string]bool{}
	for _, op := range coreCapabilities(capabilityBuild{}).WorkflowExtensions {
		if strings.HasPrefix(op.ID, "workflow.followup.") {
			found[strings.TrimPrefix(op.ID, "workflow.followup.")] = true
		}
	}
	if found["retarget"] || len(found) != 8 {
		t.Fatal(found)
	}
	for _, op := range []string{"register", "show", "list", "request", "dispatch", "recheck", "cancel", "request-status"} {
		if !found[op] {
			t.Fatal("missing operation", op)
		}
	}
}

func TestAgentWorkCLIReadAndErrors(t *testing.T) {
	root := &cobra.Command{Use: "ply"}
	root.AddCommand(newAgentWorkCommand(func(string) (*agentwork.Service, error) { return nil, errAgentFixture{} }, herdrAgentMetadata))
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&bytes.Buffer{})
	root.SetArgs([]string{"agents", "--format", "json"})
	if e := root.Execute(); e == nil {
		t.Fatal("expected fixture failure")
	}
	if out.Len() != 0 {
		t.Fatal("error must not leak source bytes")
	}
}

type errAgentFixture struct{}

func (errAgentFixture) Error() string { return "fixture unavailable" }
func TestAgentWorkCapabilityDiscovery(t *testing.T) {
	c := coreCapabilities(capabilityBuild{})
	found := false
	for _, op := range c.ReadExtensions {
		if op.ID == "workflow.agents" {
			found = true
			b, _ := json.Marshal(op)
			if len(b) == 0 {
				t.Fatal("empty")
			}
		}
	}
	if !found {
		t.Fatal("agent work read missing")
	}
}
func TestAgentWorkStrictRequestDecoder(t *testing.T) {
	for _, data := range []string{`{"owner_ref":"a","owner_ref":"b"}`, `{"unknown":1}`, `{"owner_ref":"\ud800"}`, `{} {}`, strings.Repeat("x", 16385)} {
		p := filepath.Join(t.TempDir(), "input.json")
		if e := os.WriteFile(p, []byte(data), 0600); e != nil {
			t.Fatal(e)
		}
		var d agentwork.Draft
		if e := readAgentWorkInput(p, &d); e == nil {
			t.Fatalf("invalid input accepted: %.60s", data)
		}
	}
}
func TestAgentWorkMutationSchemaRejectsExplicitNull(t *testing.T) {
	p := filepath.Join(t.TempDir(), "mutation.json")
	if e := os.WriteFile(p, []byte(`{"request_id":"request","owner_ref":"owner","expected_revision":1,"generation":1,"summary":null}`), 0600); e != nil {
		t.Fatal(e)
	}
	var m agentwork.Mutation
	if e := readAgentWorkInput(p, &m); e == nil {
		t.Fatal("schema-disallowed null accepted as omitted report text")
	}
}
func TestAgentWorkMutationCapabilitiesAdvertiseRequiredInputs(t *testing.T) {
	c := coreCapabilities(capabilityBuild{})
	for _, op := range c.WorkflowExtensions {
		want := ""
		switch op.ID {
		case "workflow.followup.register", "workflow.followup.request", "workflow.followup.cancel", "workflow.followup.recheck":
			want = "--file"
		case "workflow.followup.list":
			want = "--due"
		case "workflow.followup.request-status":
			want = "--request-id"
		}
		if want != "" && !strings.Contains(strings.Join(op.Selectors, " "), want) {
			t.Errorf("%s omits %s", op.ID, want)
		}
	}
}

// r001-f02: summary-only is a supported recipient report shape and must be
// visible wherever the shared public text readback includes that follow-up.
func TestAgentWorkSummaryOnlyTextReadback(t *testing.T) {
	f := agentwork.Followup{ID: "fixture", State: "fulfilled", Recheck: &agentwork.Recheck{Outcome: "fulfilled", Summary: "Checked actual fixture sources", RecordedAtUTC: "2026-10-23T13:00:00Z"}}
	for name, value := range map[string]any{"show-and-mutation": f, "list": agentwork.List{Items: []agentwork.Followup{f}}, "agents": agentwork.Overview{Followups: []agentwork.Followup{f}}} {
		t.Run(name, func(t *testing.T) {
			c := &cobra.Command{}
			var out bytes.Buffer
			c.SetOut(&out)
			if e := agentWorkOutput(c, "text", value); e != nil {
				t.Fatal(e)
			}
			if !strings.Contains(out.String(), f.Recheck.Summary) {
				t.Fatal("accepted summary missing from text", out.String())
			}
		})
	}
}

// SM01: metadata selects its transport before constructing the full native service.
// The reader is injected: the Herdr process and its deadline are tested in internal/agentwork.
func TestAgentStatusMetadataCLIBypassesNative(t *testing.T) {
	label, observed := "Actual 🌱", "2026-11-22T00:00:00Z"
	want := agentwork.MetadataReadback{Kind: agentwork.MetadataKind, SchemaVersion: 1, ObservedAtUTC: observed,
		Sources: []agentwork.MetadataSource{{Source: "herdr.agent.list", Status: "available", Freshness: "fresh", SourceObservedAtUTC: &observed, Coverage: "complete", Scope: "fixture"}},
		Agents:  []agentwork.StatusAgent{{Pane: "w1:p1", Provider: "codex", Status: "done", Tab: "w1:t1", Workspace: "w1", TabLabel: label}}}
	wantJSON, e := json.Marshal(want)
	if e != nil {
		t.Fatal(e)
	}
	reads := 0
	for n := 0; n < 2; n++ {
		c := newAgentWorkCommand(func(string) (*agentwork.Service, error) { t.Fatal("full/native factory called"); return nil, nil },
			func(context.Context) agentwork.MetadataReadback { reads++; return want })
		var out bytes.Buffer
		c.SetOut(&out)
		c.SetErr(&bytes.Buffer{})
		c.SetArgs([]string{"--metadata-only", "--format", "json", "--workspace", "/nonexistent-metadata-needs-no-ply"})
		if e := c.Execute(); e != nil {
			t.Fatal(e)
		}
		if strings.TrimSpace(out.String()) != string(wantJSON) {
			t.Fatal(out.String())
		}
	}
	if reads != 2 {
		t.Fatal("metadata reads", reads)
	}
}

func TestAgentStatusMetadataCapability(t *testing.T) {
	for _, op := range coreCapabilities(capabilityBuild{}).ReadExtensions {
		if op.ID == "workflow.agents" && op.Mode == "metadata-only" {
			if len(op.ResultSchemas) != 1 || op.ResultSchemas[0].Kind != "AgentStatusMetadataReadback@1" || strings.Join(op.Selectors, " ") != "--metadata-only" {
				t.Fatal(op)
			}
			return
		}
	}
	t.Fatal("SM01 metadata capability missing")
}

func TestFollowupListSelectsTargetAndReportsStore(t *testing.T) {
	root := newAssignmentWorkspace(t)
	first := herdrAgent("codex", "first", "w1:p1", "w1:t1", root)
	second := herdrAgent("codex", "second", "w1:p2", "w1:t2", root)
	svc := &agentwork.Service{
		Root:    root,
		Now:     func() time.Time { return registerNow },
		Runtime: &fakeAgentHerdr{agents: []agentwork.Observation{first, second}},
	}
	for _, observation := range []agentwork.Observation{first, second} {
		_, err := svc.Register("a", agentwork.Draft{
			PublicationKey: observation.Session,
			OwnerRef:       "owner", MandateRef: "mandate",
			Registrar: agentwork.Registrar{Kind: agentwork.HumanRequested, ActorRef: "human"},
			TargetRef: observation.Ref(), WaitKind: "status", WaitRef: observation.Ref(),
			NextCheckAtUTC: registerNow.Format(time.RFC3339),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	run := func(args ...string) (string, error) {
		c := newFollowupCommand(func(string) (*agentwork.Service, error) { return svc, nil })
		var out bytes.Buffer
		c.SetOut(&out)
		c.SetErr(&bytes.Buffer{})
		c.SetArgs(append([]string{"list", "--format", "json"}, args...))
		err := c.Execute()
		return out.String(), err
	}
	for _, tc := range []struct {
		name  string
		flags []string
		count int
	}{
		{"all", nil, 2},
		{"selected", []string{"--target", first.Ref()}, 1},
		{"unknown", []string{"--target", "unknown"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := run(tc.flags...)
			var got struct {
				agentwork.List
				Sources []agentwork.Source `json:"sources"`
			}
			if err != nil || json.Unmarshal([]byte(out), &got) != nil {
				t.Fatalf("list = %q, %v", out, err)
			}
			if len(got.Items) != tc.count || got.Items == nil || (tc.count == 1 && got.Items[0].TargetRef != first.Ref()) {
				t.Errorf("items = %+v, want %d matching", got.Items, tc.count)
			}
			if len(got.Sources) != 1 || got.Sources[0].Source != "ply.followups" || got.Sources[0].Status != "available" {
				t.Errorf("sources = %+v", got.Sources)
			}
		})
	}
	catalog := coreCapabilities(capabilityBuild{})
	for _, operation := range catalog.WorkflowExtensions {
		if operation.ID == "workflow.followup.list" && slices.Contains(operation.Selectors, "--target") {
			return
		}
	}
	t.Error("catalog is missing --target on workflow.followup.list")
}

func TestFollowupListReportsInvalidStoreAsError(t *testing.T) {
	root := newAssignmentWorkspace(t)
	work, err := workspace.DefinedProjectWork(root, "a")
	if err != nil {
		t.Fatal(err)
	}
	revisions := filepath.Join(work.AgentWork(), "revisions")
	if err := os.MkdirAll(revisions, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(revisions, "000000000001.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := &agentwork.Service{Root: root, Now: func() time.Time { return registerNow }}
	cmd := newFollowupCommand(func(string) (*agentwork.Service, error) { return svc, nil })
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"list", "--target", "unknown", "--format", "json"})
	if err := cmd.Execute(); err == nil || err.Error() != "ply.followups: followup_store_invalid" {
		t.Fatalf("list error = %v, want an invalid ply.followups store", err)
	}
	if out.Len() != 0 {
		t.Fatalf("invalid store produced a result: %q", out.String())
	}
}
