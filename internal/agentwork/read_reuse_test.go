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
	if !n.Available || n.Partial || n.CoverageUnknown || !n.VetoCoverageComplete || len(n.Bindings) != 0 || len(n.Vetoes) != 0 {
		t.Fatalf("old Run files changed the native snapshot: %+v", n)
	}
}

func TestFollowupRevalidatesNativeBasisAfterRead(t *testing.T) {
	for _, state := range []string{"partial", "unavailable", "same_session_veto"} {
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
			first, err := s.Show(f.ID)
			if err != nil || first.Work == nil || reads != 1 {
				t.Fatalf("show did not read current native work: reads=%d work=%+v err=%v", reads, first.Work, err)
			}
			basis.Bindings = append([]Binding(nil), basis.Bindings...)
			switch state {
			case "partial":
				basis.Partial, basis.CoverageUnknown = true, true
			case "unavailable":
				basis.Available, basis.Bindings = false, nil
			case "same_session_veto":
				basis.Vetoes = map[string]string{s.Runtime.(*fakeRuntime).agents[0].Identity.sessionKey(): "native_refusal"}
			}
			out, err := s.Show(f.ID)
			wantWork := state != "unavailable"
			if err != nil || reads != 2 || (out.Work != nil) != wantWork {
				t.Fatalf("show reused native work: reads=%d work=%+v err=%v", reads, out.Work, err)
			}
			before := reads
			result, err := s.Dispatch(f.ID)
			if err != nil || sends.Load() != 0 || result.Transport.State != "not_sent" || reads <= before {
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
