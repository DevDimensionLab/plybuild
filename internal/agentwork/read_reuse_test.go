package agentwork

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func ptr(s string) *string { return &s }

type rootedFiles struct {
	workspace.FileSystem
	root string
}

func (f rootedFiles) Getwd() (string, error) { return f.root, nil }

// Without the old Run engine the native snapshot is the workflow status read:
// files left under workflow-runs carry no meaning and veto nothing.
func TestNativeSnapshotIgnoresOldRunFiles(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	d := taskwork.SystemDependencies()
	d.Files = rootedFiles{d.Files, root}
	if _, err := workspace.Init(d.Dependencies); err != nil {
		t.Fatal(err)
	}
	requests := filepath.Join(root, ".ply", "workflow-runs", "requests")
	if err := os.MkdirAll(requests, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(requests, "unrecognized.json"), []byte("damaged"), 0600); err != nil {
		t.Fatal(err)
	}
	n := readNative(d, root)
	if !n.Available || n.Partial || n.CoverageUnknown || !n.VetoCoverageComplete || len(n.Vetoes) != 0 {
		t.Fatalf("old Run files changed the native snapshot: %+v", n)
	}
}

func TestFollowupRevalidatesNativeBasisAfterRead(t *testing.T) {
	for state, reason := range map[string]string{
		"coverage_unknown":    "native_veto_coverage_unknown",
		"coverage_incomplete": "native_veto_coverage_unknown",
		"unavailable":         "native_coverage_unknown",
		"same_session_veto":   "native_refusal",
	} {
		t.Run(state, func(t *testing.T) {
			s, d, sends := fixture(t)
			d.NextCheckAtUTC = s.now()
			f, err := s.Register(s.onlyProject(), d)
			if err != nil {
				t.Fatal(err)
			}
			basis := s.native()
			reads := 0
			s.Native = func() NativeSnapshot { reads++; return basis }
			if _, err := s.Show(f.ID); err != nil || reads != 0 {
				t.Fatalf("show read the native basis: reads=%d err=%v", reads, err)
			}
			switch state {
			case "coverage_unknown":
				basis.Partial, basis.CoverageUnknown = true, true
			case "coverage_incomplete":
				basis.Partial, basis.VetoCoverageComplete = true, false
			case "unavailable":
				basis.Available = false
			case "same_session_veto":
				basis.Vetoes = map[string]string{s.Runtime.(*fakeRuntime).agents[0].Identity.sessionKey(): "native_refusal"}
			}
			result, err := s.Dispatch(f.ID)
			if err != nil || sends.Load() != 0 || result.Transport.State != "not_sent" || result.Transport.Reason != reason || reads == 0 {
				t.Fatalf("dispatch reused read authority: reads=%d sends=%d result=%+v err=%v", reads, sends.Load(), result, err)
			}
		})
	}
}

// The list carries no work facts, so it never pays for the native read, which
// scans the journal of every Task in the workspace.
func TestListReadsNoNativeBasis(t *testing.T) {
	s, draft, _ := fixture(t)
	if _, err := s.Register(s.onlyProject(), draft); err != nil {
		t.Fatal(err)
	}
	calls := 0
	native := s.Native
	s.Native = func() NativeSnapshot { calls++; return native() }
	for _, due := range []bool{false, true} {
		out, err := s.List(due)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range out.Items {
			if f.Work != nil {
				t.Error("list row carries work", f.Work)
			}
		}
	}
	if calls != 0 {
		t.Errorf("list read native %d times; want 0", calls)
	}
}
