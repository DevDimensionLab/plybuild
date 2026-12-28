package humaninput

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/plan"
	"github.com/devdimensionlab/plybuild/internal/privatestore"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func checkPlans(project workspace.ProjectRecord, refs []string) error {
	if len(refs) == 0 {
		return nil
	}
	dir, err := project.Data().Plans()
	if err != nil {
		return invalidState("the plans of project " + string(project.ID) + " cannot be resolved")
	}
	store := plan.Open(dir)
	for _, ref := range refs {
		id, step, hasStep := strings.Cut(ref, "/")
		v, err := store.Show(id, 0)
		var pe *plan.Error
		switch {
		case errors.As(err, &pe) && pe.Class == plan.ClassNotFound:
			return fail(CodeScopeInvalid, id+" is not in project "+string(project.ID))
		case err != nil:
			return invalidState("plan " + id + " cannot be read")
		case hasStep && !slices.ContainsFunc(v.Plan.Steps, func(s plan.Step) bool { return s.ID == step }):
			return fail(CodeScopeInvalid, id+" has no step "+step+" in project "+string(project.ID))
		}
	}
	return nil
}

// WaitingPlanQuestions indexes readable unanswered cards by plan and step.
// Files that cannot contribute a trustworthy result are reported separately.
func WaitingPlanQuestions(work workspace.ProjectWork) (map[string][]string, []plan.InvalidFile) {
	inv, err := openQuestionInventory(store{work})
	if err != nil {
		return nil, []plan.InvalidFile{{File: "questions", Error: "cannot read question inventory"}}
	}
	defer inv.close()
	dirs, err := inv.factDirs()
	if err != nil {
		return nil, []plan.InvalidFile{{File: "questions", Error: "cannot read question state inventory"}}
	}
	questions := make(map[string][]string)
	var invalid []plan.InvalidFile
	for _, entry := range inv.entries {
		name := entry.Name()
		card := strings.TrimSuffix(name, ".json")
		if isQuestionFile(entry) && !dirs.mayHaveState(card, StateWaiting) {
			continue
		}
		refs, problem := waitingPlanRefs(inv, entry, card)
		if problem != "" {
			invalid = append(invalid, plan.InvalidFile{File: "questions/" + name, Error: problem})
			continue
		}
		for _, ref := range refs {
			id, _, step := strings.Cut(ref, "/")
			if step {
				questions[ref] = append(questions[ref], card)
			}
			// A card can name the same plan directly and through several steps.
			ids := questions[id]
			if len(ids) == 0 || ids[len(ids)-1] != card {
				questions[id] = append(ids, card)
			}
		}
	}
	return questions, invalid
}

func waitingPlanRefs(inv questionInventory, entry os.DirEntry, id string) ([]string, string) {
	if !isQuestionFile(entry) {
		return nil, "invalid question file name or type"
	}
	// Old and unlinked question records omit plans. Read only their envelope;
	// a record with links goes through the full card and state checks.
	raw, err := privatestore.PrivateReadAt(inv.root, entry.Name(), maxFactBytes)
	if err != nil {
		if questionGone(inv.store, id) {
			return nil, ""
		}
		return nil, "unreadable question record"
	}
	var envelope struct {
		ID    string          `json:"question_id"`
		Plans json.RawMessage `json:"plans"`
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.ID != id {
		return nil, "invalid question record"
	}
	if envelope.Plans == nil {
		return nil, ""
	}
	r, err := decodeQuestionRecord(inv.store, id, raw, nil)
	if err != nil {
		return nil, "invalid or unreadable question record or state"
	}
	q, err := viewRecord(inv.store, r)
	if errorCode(err) == CodeNotFound {
		return nil, ""
	}
	if err != nil {
		return nil, "invalid or unreadable question record or state"
	}
	if q.State != StateWaiting {
		return nil, ""
	}
	return q.Plans, ""
}
