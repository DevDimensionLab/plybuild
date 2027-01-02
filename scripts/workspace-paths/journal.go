package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/taskjournal"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

type nativeTarget struct{ task, event string }

func resolvedNativeEvents(s taskjournal.Snapshot) map[string]bool {
	observed := make(map[string]bool)
	for _, ev := range s.Events {
		if ev.Origin == "native" && ev.Type != "unavailable_reference" {
			observed[ev.EventID] = true
		}
	}
	return observed
}

type retainedJournal struct{ digest, reason string }

func projectConflict(err error) (string, bool) {
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return "", false
	}
	reason := strings.TrimSpace(string(exit.Stderr))
	reason = strings.TrimPrefix(reason, "Error: ")
	code, _, ok := strings.Cut(reason, ": ")
	return reason, ok && code == string(workspace.ErrorWorkProjectConflict)
}

func journalFileDigest(dir string) (string, error) {
	list, err := entries(dir)
	if err != nil {
		return "", err
	}
	var files [][3]string
	for _, f := range list {
		if f.Name() == "append.lock" {
			continue
		}
		c, err := load(filepath.Join(dir, f.Name()))
		if err != nil {
			return "", err
		}
		files = append(files, [3]string{f.Name(), fmt.Sprintf("%o", c.Mode), hash(c.Before)})
	}
	return digest(files)
}

func journalIDs(s taskjournal.Snapshot) []string {
	ids := []string{}
	for _, e := range s.Events {
		if strings.HasPrefix(e.EventID, "jev_") {
			ids = append(ids, "event "+s.Task.TaskID+"/"+e.EventID)
		}
	}
	return ids
}

func (m *migration) journal(work workspace.ProjectWork, id string) error {
	dir := filepath.Join(taskjournal.JournalDir(work), id)
	files, err := entries(dir)
	if err != nil {
		return err
	}
	if len(files) == 0 {
		return nil
	}
	var s taskjournal.Snapshot
	if err := m.readCLI(m.old, &s, "workspace", "task", "journal", "show", id); err != nil {
		reason, keep := projectConflict(err)
		if !keep {
			return err
		}
		h, err := journalFileDigest(dir)
		if err != nil {
			return err
		}
		if m.retained == nil {
			m.retained = make(map[string]retainedJournal)
		}
		m.retained[id] = retainedJournal{h, reason}
		m.ids = append(m.ids, "unchanged journal "+string(work.Project)+"/"+id)
		return nil
	}
	if s.Task.TaskID != id || s.Task.ProjectID != string(work.Project) || s.Workspace.ID != m.id {
		return fmt.Errorf("journal basis differs for %s", id)
	}
	sources := map[string]string{}
	for _, v := range s.Sources {
		if v.Kind == "contribution" && v.Status == "valid" && v.SHA256 != nil {
			sources[v.Locator] = *v.SHA256
		}
	}
	observed := resolvedNativeEvents(s)
	if m.referencedNative == nil {
		m.referencedNative = make(map[nativeTarget]bool)
	}
	stateID := ""
	for _, e := range s.Events {
		if e.Type == "task_state" && e.Origin == "native" {
			stateID = e.EventID
		}
	}
	m.ids = append(m.ids, journalIDs(s)...)
	var prev *string
	for _, f := range files {
		if f.Name() == "append.lock" || strings.HasPrefix(f.Name(), ".publish-") {
			continue
		}
		c, err := load(filepath.Join(dir, f.Name()))
		if err != nil {
			return err
		}
		if hash(c.Before) != sources[c.Path] {
			return fmt.Errorf("journal record %s lacks a matching validated legacy digest", c.Path)
		}
		delete(sources, c.Path)
		var r taskjournal.Record
		if err := json.Unmarshal(c.Before, &r); err != nil {
			return err
		}
		if hash(r.Input) != r.InputSHA256 {
			return fmt.Errorf("old input digest differs in %s", c.Path)
		}
		var header struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(r.Input, &header); err != nil {
			return err
		}
		var input any
		var common *taskjournal.Common
		var links []string
		switch header.Kind {
		case "ply.workspace.task-journal-event-input":
			var ev taskjournal.EventInput
			if err := json.Unmarshal(r.Input, &ev); err != nil {
				return err
			}
			for _, rel := range ev.Relations {
				links = append(links, rel.EventID)
			}
			if p := ev.Ply; p != nil && (p.Operation == "worktree_create" || p.Operation == "worktree_discard" || p.Operation == "worktree_retire") {
				if loc := p.Refs["locator"]; loc != "" {
					p.Refs["locator"] = workspace.StorePath(m.root, loc)
				}
			}
			input, common = &ev, &ev.Common
		case "ply.workspace.task-journal-observation-input":
			var ob taskjournal.ObservationInput
			if err := json.Unmarshal(r.Input, &ob); err != nil {
				return err
			}
			links = append(links, ob.Targets.EventIDs...)
			if ob.ProposalEventID != nil {
				links = append(links, *ob.ProposalEventID)
			}
			input, common = &ob, &ob.Common
		default:
			return fmt.Errorf("unknown input kind in %s", c.Path)
		}
		for _, ref := range links {
			if !strings.HasPrefix(ref, "native_") {
				continue
			}
			if observed[ref] {
				m.referencedNative[nativeTarget{id, ref}] = true
			}
			if ref == stateID && m.changedTaskState[id] {
				m.blockers = append(m.blockers, fmt.Sprintf("%s refers to native task_state %s whose ID changes", c.Path, ref))
			}
			m.ids = append(m.ids, "reference "+id+"/"+r.EventID+"/"+ref)
		}
		for i := range common.Sources {
			common.Sources[i].Locator = workspace.StorePath(m.root, common.Sources[i].Locator)
		}
		r.Input, err = taskjournal.Canonical(input)
		if err != nil {
			return err
		}
		r.IdentitySHA256, err = digest([]string{m.id, id, common.PublicationKey, r.EventID})
		if err != nil {
			return err
		}
		r.InputSHA256 = hash(r.Input)
		r.SchemaVersion = 2
		r.PreviousSHA256 = prev
		c.After, err = taskjournal.Canonical(r)
		if err != nil {
			return err
		}
		next := hash(c.After)
		prev = &next
		m.files = append(m.files, c)
	}
	if len(sources) > 0 {
		return fmt.Errorf("journal changed during validation of %s", id)
	}
	return nil
}

func (m *migration) afterIDs() ([]string, error) {
	var inventory struct {
		Tasks []struct {
			ID      string `json:"task_id"`
			Project string `json:"project_id"`
		}
	}
	if err := m.readCLI(m.candidate, &inventory, "workspace", "task", "list", "--all"); err != nil {
		return nil, err
	}
	observed, err := workspace.ObserveWorkspaceRoot(workspace.SystemDependencies().Files, m.root)
	if err != nil {
		return nil, err
	}
	ids := []string{"workspace " + observed.ID}
	works, err := workspace.DefinedWork(m.root)
	if err != nil {
		return nil, err
	}
	for _, work := range works {
		registry, err := storedRegistryIDs(work)
		if err != nil {
			return nil, err
		}
		ids = append(ids, registry...)
		questions, err := questionIDs(work)
		if err != nil {
			return nil, err
		}
		for _, id := range questions {
			var q humaninput.Question
			if err := m.readCLI(m.candidate, &q, "workflow", "input", "show", id, "--workspace", m.root); err != nil {
				return nil, err
			}
			if q.QuestionID != id || q.Scope.ProjectID != string(work.Project) {
				return nil, fmt.Errorf("question binding differs for %s", id)
			}
			ids = append(ids, "question "+id)
			if q.Answer != nil {
				ids = append(ids, "answer "+id+"/"+q.Answer.RequestID)
			}
		}
		for _, task := range inventory.Tasks {
			if task.Project != string(work.Project) {
				continue
			}
			id := task.ID
			ids = append(ids, "task "+task.Project+"/"+id)
			_, err := os.Stat(filepath.Join(taskjournal.JournalDir(work), id))
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				return nil, err
			}
			var s taskjournal.Snapshot
			err = m.readCLI(m.candidate, &s, "workspace", "task", "journal", "show", id)
			if kept, ok := m.retained[id]; ok {
				if _, conflict := projectConflict(err); !conflict {
					return nil, fmt.Errorf("candidate did not report the original project conflict for retained journal %s: %v", id, err)
				}
				h, err := journalFileDigest(filepath.Join(taskjournal.JournalDir(work), id))
				if err != nil {
					return nil, err
				}
				if h != kept.digest {
					return nil, fmt.Errorf("retained journal %s changed", id)
				}
				ids = append(ids, "unchanged journal "+task.Project+"/"+id)
				continue
			}
			if err != nil {
				return nil, err
			}
			if s.Workspace.ID != m.id || s.Task.TaskID != id {
				return nil, fmt.Errorf("journal identity differs for %s", id)
			}
			ids = append(ids, journalIDs(s)...)
			current := resolvedNativeEvents(s)
			add := func(event, ref string) error {
				if !strings.HasPrefix(ref, "native_") {
					return nil
				}
				if m.referencedNative[nativeTarget{id, ref}] && !current[ref] {
					return fmt.Errorf("%s/%s lost native reference %s", id, event, ref)
				}
				ids = append(ids, "reference "+id+"/"+event+"/"+ref)
				return nil
			}
			for _, ev := range s.Events {
				if strings.HasPrefix(ev.EventID, "jev_") {
					for _, rel := range ev.Relations {
						if err := add(ev.EventID, rel.EventID); err != nil {
							return nil, err
						}
					}
				}
			}
			for _, ob := range s.Observations {
				if ob.ProposalEventID != nil {
					if err := add(ob.EventID, *ob.ProposalEventID); err != nil {
						return nil, err
					}
				}
				for _, ref := range ob.Targets.EventIDs {
					if err := add(ob.EventID, ref); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	return ids, nil
}
