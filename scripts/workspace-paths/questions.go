package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/privatestore"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func questionIDs(work workspace.ProjectWork) ([]string, error) {
	dir := work.HumanInput()
	qs, err := entries(filepath.Join(dir, "questions"))
	if err != nil {
		return nil, err
	}
	ids := []string{}
	known := map[string]bool{}
	for _, e := range qs {
		if strings.HasPrefix(e.Name(), ".publish-") {
			continue
		}
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok || !humaninput.ValidQuestionID(id) {
			return nil, fmt.Errorf("unexpected question file %s", e.Name())
		}
		ids = append(ids, id)
		known[e.Name()] = true
	}
	for _, kind := range []string{"answers", "withdrawals", "receipts", "continuations"} {
		facts, err := entries(filepath.Join(dir, kind))
		if err != nil {
			return nil, err
		}
		for _, f := range facts {
			if strings.HasPrefix(f.Name(), ".publish-") {
				continue
			}
			if !known[f.Name()] {
				return nil, fmt.Errorf("orphan %s/%s in %s", kind, f.Name(), dir)
			}
		}
	}
	return ids, nil
}

func (m *migration) questions(work workspace.ProjectWork) error {
	ids, err := questionIDs(work)
	if err != nil {
		return err
	}
	for _, id := range ids {
		m.inspect("question", id, func() error { return m.question(work, id) })
	}
	return nil
}

func (m *migration) question(work workspace.ProjectWork, id string) error {
	var q humaninput.Question
	if err := m.readCLI(m.old, &q, "workflow", "input", "show", id, "--workspace", m.root); err != nil {
		return err
	}
	if q.Workspace != m.root || q.QuestionID != id || q.Scope.ProjectID != string(work.Project) {
		return fmt.Errorf("legacy question binding differs for %s", id)
	}
	if q.State == humaninput.StateWaiting {
		m.blockers = append(m.blockers, "waiting question "+id)
	}
	c, err := load(filepath.Join(work.HumanInput(), "questions", id+".json"))
	if err != nil {
		return err
	}
	var record map[string]json.RawMessage
	if err := json.Unmarshal(c.Before, &record); err != nil {
		return err
	}
	var sha, base string
	if json.Unmarshal(record["workspace"], &base) != nil || base != m.root || json.Unmarshal(record["question_sha256"], &sha) != nil || sha != q.QuestionSHA256 {
		return fmt.Errorf("question %s differs from the validated record", id)
	}
	record["digest_basis"] = record["workspace"]
	delete(record, "workspace")
	record["workspace_id"], _ = json.Marshal(m.id)
	proof, err := digest([]string{"human_input_question_record_v1", m.id, sha})
	if err != nil {
		return err
	}
	record["record_sha256"], _ = json.Marshal("sha256:" + proof)
	source := q.Source
	source.OriginCWD = workspace.StorePath(m.root, source.OriginCWD)
	record["source"], err = json.Marshal(source)
	if err != nil {
		return err
	}
	c.After, err = privatestore.Canonical(record)
	if err != nil {
		return err
	}
	m.files = append(m.files, c)
	m.ids = append(m.ids, "question "+id)
	if q.Answer == nil {
		return nil
	}
	c, err = load(filepath.Join(work.HumanInput(), "answers", id+".json"))
	if err != nil {
		return err
	}
	var answer struct {
		Request humaninput.AnswerRequest `json:"request"`
		SHA     string                   `json:"request_sha256"`
	}
	if err := json.Unmarshal(c.Before, &answer); err != nil {
		return err
	}
	var stored map[string]json.RawMessage
	if err := json.Unmarshal(c.Before, &stored); err != nil {
		return err
	}
	if answer.SHA != q.Answer.RequestSHA256 || answer.SHA != humaninput.RequestSHA256(answer.Request) || answer.Request.QuestionSHA256 != sha {
		return fmt.Errorf("answer digest mismatch for %s", id)
	}
	proof, err = digest([]string{"human_input_answer_evidence_v1", m.id, sha, answer.SHA})
	if err != nil {
		return err
	}
	stored["evidence_sha256"], _ = json.Marshal("sha256:" + proof)
	c.After, err = privatestore.Canonical(stored)
	if err != nil {
		return err
	}
	m.files = append(m.files, c)
	m.ids = append(m.ids, "answer "+id+"/"+answer.Request.RequestID)
	return nil
}
