package origin

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"slices"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/testutil"
)

func TestMain(m *testing.M) { os.Exit(testutil.Isolate(m)) }

type world struct {
	agents []Agent
	runs   map[string][2]string // run ID -> job, Project
	held   map[string][]string  // Project/actor -> IDs
	failed error
}

func (w world) surroundings(actor, run string) Surroundings {
	return Surroundings{Actor: actor, LoopRun: run,
		Post: func(actor string) (Agent, bool, error) {
			i := slices.IndexFunc(w.agents, func(a Agent) bool { return a.Actor == actor })
			if w.failed != nil || i < 0 {
				return Agent{}, false, w.failed
			}
			return w.agents[i], true, nil
		},
		Run: func(id string) (string, string, bool, error) {
			found, ok := w.runs[id]
			return found[0], found[1], ok, nil
		},
		Held: func(project, actor string) ([]string, error) { return w.held[project+"/"+actor], nil },
	}
}

func TestFindGivesTheRegisteredAgentAndTheAssignmentsItsSessionHolds(t *testing.T) {
	w := world{agents: []Agent{{Name: "other", Actor: "codex:2", Project: "ply"}, {Name: "plybuild-plan", Actor: "claude:1", Project: "ply"}},
		held: map[string][]string{"ply/claude:1": {"ASSIGNMENT-3", "ASSIGNMENT-7"}}}
	found, err := Find(w.surroundings("claude:1", ""))
	want := Found{Origin: Origin{Agent: "plybuild-plan", Actor: "claude:1", Project: "ply", Assignments: []string{"ASSIGNMENT-3", "ASSIGNMENT-7"}}}
	if err != nil || !reflect.DeepEqual(found, want) {
		t.Fatalf("found %+v %v, want %+v", found, err, want)
	}
}

func TestFindGivesTheLoopJobOfARunningRunAndItsProject(t *testing.T) {
	w := world{runs: map[string][2]string{"run1": {"deliver-pending", "ply"}}}
	found, err := Find(w.surroundings("", "run1"))
	want := Found{Origin: Origin{LoopJob: "deliver-pending", LoopRun: "run1"}, LoopProject: "ply"}
	if err != nil || !reflect.DeepEqual(found, want) {
		t.Fatalf("found %+v %v, want %+v", found, err, want)
	}
}

// The Assignments belong to the Project of the agent's post. A post without
// a Project gives neither, and Find does not look for them elsewhere.
func TestFindGivesNoAssignmentsForAPostWithoutAProject(t *testing.T) {
	w := world{agents: []Agent{{Name: "plybuild-plan", Actor: "claude:1"}}}
	s := w.surroundings("claude:1", "")
	s.Held = func(project, actor string) ([]string, error) {
		t.Fatalf("held read in %q", project)
		return nil, nil
	}
	found, err := Find(s)
	if err != nil || !reflect.DeepEqual(found, Found{Origin: Origin{Agent: "plybuild-plan", Actor: "claude:1"}}) {
		t.Fatalf("found %+v %v", found, err)
	}
}

func TestFindLeavesOutWhatItCannotEstablish(t *testing.T) {
	w := world{failed: errors.New("register unreadable")}
	found, err := Find(w.surroundings("claude:1", "unknown-run"))
	if !reflect.DeepEqual(found, Found{Origin: Origin{Actor: "claude:1"}}) {
		t.Fatalf("found %+v", found)
	}
	if err == nil {
		t.Fatal("a register that cannot be read is reported")
	}
}

func TestAnEmptyOriginIsLeftOutAndUnknownFieldsAreNotWritten(t *testing.T) {
	if (Origin{}).Known() != nil {
		t.Fatal("an origin without any field is unknown")
	}
	known := Origin{Actor: "claude:1"}.Known()
	raw, err := json.Marshal(known)
	if err != nil || string(raw) != `{"actor":"claude:1"}` {
		t.Fatalf("json %s %v", raw, err)
	}
}
