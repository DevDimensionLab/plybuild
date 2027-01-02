package taskjournal

import (
	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"os"
	"sort"
	"strings"
	"time"
)

func sortEntries(e []os.DirEntry) {
	sort.Slice(e, func(i, j int) bool { return e[i].Name() < e[j].Name() })
}
func (s *Snapshot) reason(code, detail string, ids ...string) {
	s.Coverage.State = "partial"
	s.Coverage.Reasons = append(s.Coverage.Reasons, Reason{code, append([]string{}, ids...), detail})
}
func (s *Snapshot) source(kind, path string, expected *string, seq *int, prev *string) string {
	id := "src_" + digest([]any{kind, workspace.StorePath(s.Workspace.Root, path), expected, seq})
	for _, v := range s.Sources {
		if v.SourceID == id {
			return id
		}
	}
	status := "valid"
	var observed *string
	key := sourceKey{path: path}
	if s.sourceCache != nil {
		key.work = s.work
	}
	h, e := cachedSourceHash(s.sourceCache, s.Workspace.Root, kind, key)
	if e != nil {
		status = "invalid"
		if os.IsNotExist(e) {
			status = "missing"
		}
	} else {
		observed = &h
		if expected != nil && h != strings.TrimPrefix(*expected, "sha256:") {
			status = "changed"
		}
	}
	if status != "valid" && kind == "artifact" && expected != nil {
		// The original is gone or changed; Ply's copy keeps the recorded bytes.
		kept := sourceCopyPath(s.work, *expected)
		if h, e := sourceHash(kept); e == nil && h == *expected {
			path, observed, status = kept, &h, "valid"
		}
	}
	s.Sources = append(s.Sources, Source{id, kind, path, observed, seq, prev, status})
	if status != "valid" {
		s.reason("source_"+status, "Source could not be read at its recorded version: "+path, id)
	}
	return id
}
func nativeID(kind, id, recordHash string) string {
	return "native_" + digest([]string{kind, id, recordHash})
}
func nativeEvent(kind, id, title string, value any, source string, recorded *string) Event {
	return Event{EventID: nativeID(kind, id, digest(value)), Origin: "native", Type: kind, Title: title, RecordedAt: normalize(recorded), TimeBasis: unknownTime(), SourceIDs: []string{source}, Relations: []Relation{}, SupersededBy: []string{}, Data: raw(map[string]any{"basis": "native state; no occurred time is asserted"})}
}
func axisEvent(e Event, axis, value string, c *Candidate) Event {
	e.Outcome = ptr(value)
	e.Candidate = c
	e.Data = raw(map[string]any{"axis": axis, "value": value})
	return e
}
func candidate(t taskwork.TaskRecord, oid, tree string) *Candidate {
	if t.Worktree == nil {
		return nil
	}
	return &Candidate{string(t.RepoID), string(t.Worktree.ID), oid, tree}
}

func (s Service) native(b taskwork.TaskJournalBasis) (Snapshot, error) {
	root := b.Workspace.Root
	t := b.Task
	storedTask := t
	storedTask.GitCommonDir = workspace.StorePath(root, t.GitCommonDir)
	if t.Worktree != nil {
		binding := *t.Worktree
		binding.GitCommonDir = workspace.StorePath(root, binding.GitCommonDir)
		binding.Locator = workspace.StorePath(root, binding.Locator)
		storedTask.Worktree = &binding
	}
	out := Snapshot{Kind: "ply.workspace.task-journal-snapshot", SchemaVersion: 1, AsOf: s.Now().UTC().Format(time.RFC3339Nano), Workspace: Workspace{b.Workspace.ID, root, b.Workspace.MarkerSHA256}, Task: Task{string(t.ID), t.Title, string(t.ProjectID), string(t.RepoID), string(t.ParentEpicID), t.Worktree, digest(storedTask)}, Sources: []Source{}, Events: []Event{}, Steps: []Step{}, Lanes: []Lane{}, Observations: []Observation{}, Coverage: Coverage{"complete", []Reason{}, []string{}, []string{}}, Selection: Selection{Order: "occurred", EventIDs: []string{}}, Current: Current{Axes: map[string]Axis{}, NextAction: NextAction{"Inspect the evidence and clarify the next action with the Task owner.", nil, []string{}}}}
	out.work = b.Work
	if s.readBatch != nil {
		out.sourceCache = s.readBatch.sources
	}
	marker := out.source("workspace", workspace.MarkerPath(root), &b.Workspace.MarkerSHA256, nil, nil)
	registry := out.source("task_registry", b.RegistryFile(), &b.Registry.RawSHA256, nil, nil)
	state := nativeEvent("task_state", string(t.ID), "Task state: "+t.Title, storedTask, registry, nil)
	state.SourceIDs = append(state.SourceIDs, marker)
	out.Events = append(out.Events, state)
	if b.Departure != "" {
		out.reason("repository_left_project", b.Departure, registry)
	}
	if t.Worktree != nil && s.readBatch == nil {
		g, e := taskwork.ObserveTaskJournalWorktree(s.Workspace, t.Worktree.Locator)
		if e == nil && g.Clean && g.InventoryMatch && g.Locator == t.Worktree.Locator && g.Ref == t.Worktree.Ref && g.GitCommonDir == t.GitCommonDir {
			out.Current.Candidate = candidate(t, g.OID, g.Tree)
		} else {
			out.reason("candidate_unknown", "The Task worktree is missing, dirty, changed in identity, or could not be observed.", registry)
		}
	}
	lifecycle, lifecycleErr := s.lifecycle(b.Work)
	if lifecycleErr != nil {
		out.reason("lifecycle_unavailable", lifecycleErr.Error())
	} else {
		appendLifecycleEvents(&out, lifecycle, "task", string(t.ID))
	}
	for _, p := range b.Registry.TaskContentPublications {
		if p.TaskID != t.ID {
			continue
		}
		versions, e := taskwork.ReadTaskJournalContent(s.Workspace, b, p)
		sources := []string{}
		for _, v := range versions {
			sources = append(sources, out.source(v.Kind, v.Locator, &v.SHA256, nil, nil))
		}
		src := sources[0]
		if e != nil {
			out.reason("source_invalid", e.Error(), src)
			continue
		}
		ev := nativeEvent(p.Operation, p.OutcomeRef.ManifestSHA256, "Task "+p.Operation, p, src, &p.RecordedAtUTC)
		ev.SourceIDs = sources
		ev.Data = raw(map[string]any{"operation": p.Operation, "manifest_sha256": p.OutcomeRef.ManifestSHA256})
		out.Events = append(out.Events, ev)
	}
	integrationSources := []string{}
	for _, source := range taskwork.IntegrationEvidenceSources(b.Work, b.Registry) {
		integrationSources = append(integrationSources, out.source(source.Kind, source.Locator, &source.SHA256, nil, nil))
	}
	for _, ir := range b.Registry.IntegrationResults {
		var a *taskwork.IntegrationAuthority
		for i := range b.Registry.IntegrationAuthorities {
			p := &b.Registry.IntegrationAuthorities[i]
			if p.ID == ir.AuthorityID && p.TaskID == t.ID {
				a = p
				break
			}
		}
		if a == nil {
			continue
		}
		e := nativeEvent("integration", string(ir.ID), "Integration: "+ir.Outcome, ir, registry, &ir.RecordedAtUTC)
		e.SourceIDs = append(e.SourceIDs, integrationSources...)
		e = axisEvent(e, "integration", ir.Outcome, candidate(t, a.Plan.Task.ResultOID, a.Plan.Task.ResultTree))
		out.Events = append(out.Events, e)
	}
	return out, nil
}
