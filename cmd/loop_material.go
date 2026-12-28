package cmd

import (
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/loop"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

const loopMaterialHelp = `material lists what the run made, changed or removed, in the order it was
recorded, each once: effect (created, changed or removed), kind, project and
what looks it up with ply:
  backlog_item  id                    ply backlog show <id> --project <project>
  learning      agent, id             ply agent learning show <agent> <id> --project <project>
  publication   repo, module, agent, category, run
                ply publication show --project <project> [--repo <repo>] [--module <module>] [--agent <agent>] --category <category> --run <run>
  observation   id                    ply intelligence show <id> --project <project>
  knowledge     repo, id, path, commit
A run without material has an empty list.
The ply command that writes it records it on the run: backlog add (created);
note, tags, agent, priority, type, assess, status, wait and attach when they
change the item (changed);
archive (removed); agent learning add (created) and remove (removed);
publication publish (created); intelligence observe (created). It belongs to
the run in PLY_LOOP_RUN_ID when that is a running run. Without PLY_LOOP_RUN_ID
it belongs to the wake run whose message this session (CLAUDE_CODE_SESSION_ID
or CODEX_THREAD_ID) took last among the Assignments it still holds.
ply assignment take notes the run when the Assignment has refs
loop:<project>/<job> and loop-run:<id> and the job is a wake job, with who took
it and when; a take it could not note is a warning on stderr. A run that is no
longer stored gets none. When the material cannot be recorded, the command
writes a warning on stderr and the material stays written. Material files that
cannot be read are left out and named in material_error (material_failed).
After a run with a worktree that committed, Ply records each file under the
Project's knowledge path (knowledge in the workspace definitions, when its repo
is the job's repo) that differs between base and head: added created, modified
changed, deleted removed, with the path in the repo and the head commit.`

// recordLoopMaterial records items on the ply loop run this process writes
// for, as loopMaterialHelp says. A failure is a warning on warnings.
func recordLoopMaterial(ws workspace.Dependencies, warnings io.Writer, items ...loop.Material) {
	store, job, run, found, err := loopMaterialRun(ws)
	if err == nil && found {
		err = store.RecordMaterial(job, run, items...)
	}
	if err != nil {
		fmt.Fprintf(warnings, "warning: the material could not be recorded on the ply loop run: %v\n", err)
	}
}

func loopMaterialRun(ws workspace.Dependencies) (loop.Store, string, string, bool, error) {
	projects, err := dataUsageProjects(ws, "")
	if err != nil {
		return loop.Store{}, "", "", false, err
	}
	if id := os.Getenv(loop.RunIDEnv); id != "" {
		for _, project := range projects {
			store, err := loop.Open(string(project.ID), project.Data())
			if err != nil {
				return loop.Store{}, "", "", false, err
			}
			run, found, err := store.Running(id)
			if err != nil || found {
				return store, run.Job, id, found, err
			}
		}
		return loop.Store{}, "", "", false, nil
	}
	provider, session, err := optionalAgentSession()
	if err != nil || session == "" {
		return loop.Store{}, "", "", false, err
	}
	actor := provider + ":" + session
	var last *loop.Taker
	var lastStore loop.Store
	var lastRun heldLoopRun
	for _, project := range projects {
		held, err := heldLoopRuns(project, actor)
		if err != nil {
			return loop.Store{}, "", "", false, err
		}
		for _, run := range held {
			store, ok, err := projectLoop(projects, run.project)
			if err != nil {
				return loop.Store{}, "", "", false, err
			}
			if !ok {
				continue
			}
			taker, found, err := store.Taker(run.job, run.run, actor, string(project.ID), run.assignment)
			if err != nil {
				return loop.Store{}, "", "", false, err
			}
			if found && (last == nil || taker.TakenAt.After(last.TakenAt)) {
				last, lastStore, lastRun = &taker, store, run
			}
		}
	}
	return lastStore, lastRun.job, lastRun.run, last != nil, nil
}

func projectLoop(projects []workspace.ProjectRecord, id string) (loop.Store, bool, error) {
	i := slices.IndexFunc(projects, func(p workspace.ProjectRecord) bool { return string(p.ID) == id })
	if i < 0 {
		return loop.Store{}, false, nil
	}
	store, err := loop.Open(id, projects[i].Data())
	return store, err == nil, err
}

// heldLoopRun is the run named by an Assignment a session holds.
type heldLoopRun struct {
	assignment, project, job, run string
}

func heldLoopRuns(project workspace.ProjectRecord, actor string) ([]heldLoopRun, error) {
	dir, err := project.Data().Assignments()
	if err != nil {
		return nil, err
	}
	store := assignment.Open(dir)
	ids, err := store.HeldBy(actor)
	if err != nil {
		return nil, err
	}
	var held []heldLoopRun
	for _, id := range ids {
		read, err := store.Read(id)
		if err != nil {
			return nil, err
		}
		if run, ok := loopRunRefs(read.Refs); ok {
			run.assignment = id
			held = append(held, run)
		}
	}
	return held, nil
}

// loopRunRefs reads loop:<project>/<job> and loop-run:<id> from refs.
func loopRunRefs(refs []string) (heldLoopRun, bool) {
	var run heldLoopRun
	for _, ref := range refs {
		if value, ok := strings.CutPrefix(ref, "loop-run:"); ok {
			run.run = value
		} else if value, ok := strings.CutPrefix(ref, "loop:"); ok {
			run.project, run.job, _ = strings.Cut(value, "/")
		}
	}
	return run, run.project != "" && run.job != "" && run.run != ""
}

// noteLoopTake notes on its wake run that actor took the Assignment id of
// project at at, as loopMaterialHelp says. A failure is a warning on warnings.
func noteLoopTake(ws workspace.Dependencies, warnings io.Writer, project, id string, refs []string, actor string, at time.Time) {
	run, ok := loopRunRefs(refs)
	if !ok {
		return
	}
	projects, err := dataUsageProjects(ws, "")
	var store loop.Store
	found := false
	if err == nil {
		store, found, err = projectLoop(projects, run.project)
	}
	if err == nil && !found {
		err = fmt.Errorf("Project %s is not in the workspace", run.project)
	}
	if err == nil {
		_, err = store.RecordTaker(run.job, run.run, loop.Taker{Actor: actor, Project: project, Assignment: id, TakenAt: at.UTC()})
	}
	if err != nil {
		fmt.Fprintf(warnings, "warning: the ply loop run of %s could not be noted: %v\n", id, err)
	}
}
