package cmd

import (
	"encoding/json"
	"os"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/origin"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// writeOrigin is who writes a record now: this session, its post in the
// agent register under state, its ply loop run and the Assignments it holds.
// What cannot be found is left out; a write never stops on it.
func writeOrigin(ws workspace.Dependencies, state stateDirectory) *origin.Origin {
	actor := ""
	if provider, session, err := optionalAgentSession(); err == nil && session != "" {
		actor = provider + ":" + session
	}
	register := agentRegisterDependencies{state: state, workspace: ws, now: time.Now}
	found, _ := origin.Find(origin.Surroundings{Actor: actor, LoopRun: os.Getenv(loop.RunIDEnv),
		Post: func(actor string) (origin.Agent, bool, error) {
			store, err := register.store()
			if err != nil {
				return origin.Agent{}, false, err
			}
			r, found, err := store.Find(actor)
			return origin.Agent{Name: r.Name, Actor: r.Actor, Project: r.Project}, found, err
		},
		Run:  loopRunIn(ws),
		Held: heldAssignments(ws),
	})
	return found.Known()
}

// postIn finds a post in records read before, as origin reads it.
func postIn(records []agentregister.Record) func(string) (origin.Agent, bool, error) {
	return func(actor string) (origin.Agent, bool, error) {
		for _, r := range records {
			if r.Actor == actor {
				return origin.Agent{Name: r.Name, Actor: r.Actor, Project: r.Project}, true, nil
			}
		}
		return origin.Agent{}, false, nil
	}
}

// loopRunIn finds a run in the run records of the workspace's Projects that
// is running and whose job holds its run lock.
func loopRunIn(ws workspace.Dependencies) func(string) (string, string, bool, error) {
	return func(id string) (string, string, bool, error) {
		projects, err := dataUsageProjects(ws, "")
		if err != nil {
			return "", "", false, err
		}
		for _, project := range projects {
			store, err := loop.Open(string(project.ID), project.Data())
			if err != nil {
				return "", "", false, err
			}
			run, found, err := store.Running(id)
			if err != nil || found {
				return run.Job, string(project.ID), found, err
			}
		}
		return "", "", false, nil
	}
}

// heldAssignments lists the Assignments of a Project that an actor holds.
func heldAssignments(ws workspace.Dependencies) func(string, string) ([]string, error) {
	return func(project, actor string) ([]string, error) {
		resolved, err := resolveAssignmentProject(ws, project)
		if err != nil {
			return nil, err
		}
		dir, err := resolved.Data().Assignments()
		if err != nil {
			return nil, err
		}
		return assignment.Open(dir).HeldBy(actor)
	}
}

// loopResult is the receipt file ply loop named for this process in
// PLY_LOOP_RESULT; takeLoopResult sets it.
var loopResult string

// takeLoopResult reads PLY_LOOP_RESULT once, as the first thing Ply does,
// and removes it from the environment. Only the process ply loop started then
// writes the receipt: no process it starts, also not another ply command,
// inherits the variable.
func takeLoopResult() {
	loopResult = os.Getenv(loop.ResultEnv)
	_ = os.Unsetenv(loop.ResultEnv)
}

// writeLoopReceipt writes a command's PlyLoopResult@1 receipt of counts to
// the file ply loop named for this process (see takeLoopResult), which the
// run records as its result. Without one it writes nothing.
func writeLoopReceipt(counts ...loop.Count) error {
	if loopResult == "" {
		return nil
	}
	line, err := json.Marshal(loop.Result{Kind: loop.ResultKind, SchemaVersion: 1, BacklogItems: []string{}, Counts: counts})
	if err != nil {
		return err
	}
	return os.WriteFile(loopResult, append(line, '\n'), 0o600)
}
