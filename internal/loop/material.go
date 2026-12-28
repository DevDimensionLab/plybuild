package loop

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// MaterialKind is what a run made or changed and how to look it up with ply.
type MaterialKind string

const (
	BacklogItemMaterial MaterialKind = "backlog_item"
	LearningMaterial    MaterialKind = "learning"
	PublicationMaterial MaterialKind = "publication"
	ObservationMaterial MaterialKind = "observation"
	KnowledgeMaterial   MaterialKind = "knowledge"
)

// Material is one thing a run made, changed or removed.
type Material struct {
	Effect   Effect       `json:"effect"`
	Kind     MaterialKind `json:"kind"`
	Project  string       `json:"project"`
	Repo     string       `json:"repo,omitempty"`
	Module   string       `json:"module,omitempty"`
	Agent    string       `json:"agent,omitempty"`
	Category string       `json:"category,omitempty"`
	ID       string       `json:"id,omitempty"`
	Run      string       `json:"run,omitempty"`
	Path     string       `json:"path,omitempty"`
	Commit   string       `json:"commit,omitempty"`
}

func (s Store) materialDir(job, runID string) string {
	return filepath.Join(s.root, "runs", job, runID+".material")
}

// RecordMaterial adds items to the material of the stored run runID of job,
// in order, leaving out those it already has. Each item is one file created
// with a hard link, so parallel writers need no lock.
func (s Store) RecordMaterial(job, runID string, items ...Material) error {
	if !jobIDPattern.MatchString(job) || !runIDPattern.MatchString(runID) {
		return fmt.Errorf("run %s of job %s is not a run ID of a job", runID, job)
	}
	var run Run
	if err := readJSON(filepath.Join(s.root, "runs", job, runID+".json"), &run); err != nil {
		return fmt.Errorf("run %s of job %s cannot be read: %w", runID, job, err)
	}
	if run.Project != s.project || run.Job != job || run.ID != runID {
		return fmt.Errorf("stored run %s does not match its identity", runID)
	}
	dir := s.materialDir(job, runID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for _, item := range items {
		if err := recordOne(dir, item); err != nil {
			return err
		}
	}
	return nil
}

func recordOne(dir string, item Material) (err error) {
	known, names, _, err := readMaterial(dir)
	if err != nil || slices.Contains(known, item) {
		return err
	}
	body, err := json.Marshal(item)
	if err != nil {
		return err
	}
	temporary := filepath.Join(dir, ".new-"+strings.ToLower(rand.Text()))
	if err := os.WriteFile(temporary, append(body, '\n'), 0o600); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.Remove(temporary)) }()
	for n := len(names) + 1; ; n++ {
		err := os.Link(temporary, filepath.Join(dir, fmt.Sprintf("%06d.json", n)))
		if !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
}

// readMaterial gives the material in dir in the order it was recorded,
// without repeats, the names of its files and those it could not read.
func readMaterial(dir string) (items []Material, names, invalid []string, err error) {
	entries, err := readDir(dir)
	if err != nil {
		return nil, nil, nil, err
	}
	items = []Material{}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		names = append(names, entry.Name())
		var item Material
		if err := readJSON(filepath.Join(dir, entry.Name()), &item); err != nil {
			invalid = append(invalid, entry.Name())
			continue
		}
		if !slices.Contains(items, item) {
			items = append(items, item)
		}
	}
	return items, names, invalid, nil
}

// withMaterial gives run its material; what cannot be read is material_error.
func (s Store) withMaterial(run *Run) {
	items, _, invalid, err := readMaterial(s.materialDir(run.Job, run.ID))
	run.Material, run.MaterialError = items, nil
	switch {
	case err != nil:
		run.Material = []Material{}
		run.MaterialError = fail("material_failed", "the material of the run cannot be read: "+err.Error())
	case len(invalid) > 0:
		run.MaterialError = fail("material_failed", "material files that cannot be read are left out: "+strings.Join(invalid, ", "))
	}
}

// Taker is who took the message of a wake run, as an Assignment of Project,
// and when.
type Taker struct {
	Actor      string    `json:"actor"`
	Project    string    `json:"project"`
	Assignment string    `json:"assignment"`
	TakenAt    time.Time `json:"taken_at"`
}

func (s Store) takerDir(job, runID string) string {
	return filepath.Join(s.root, "runs", job, runID+".takers")
}

func takerFile(actor, project, assignment string) string {
	sum := sha256.Sum256([]byte(actor + "\x00" + project + "\x00" + assignment))
	return hex.EncodeToString(sum[:16]) + ".json"
}

// RecordTaker notes taker on the stored run runID of job when job is a wake
// job, and reports whether it did. A later take of the same Assignment by the
// same actor replaces it.
func (s Store) RecordTaker(job, runID string, taker Taker) (bool, error) {
	if !jobIDPattern.MatchString(job) || !runIDPattern.MatchString(runID) {
		return false, fmt.Errorf("run %s of job %s is not a run ID of a job", runID, job)
	}
	stored, err := s.Show(job)
	if err != nil || stored.Type != WakeJob {
		return false, err
	}
	var run Run
	if err := readJSON(filepath.Join(s.root, "runs", job, runID+".json"), &run); err != nil {
		return false, fmt.Errorf("run %s of job %s cannot be read: %w", runID, job, err)
	}
	return true, writeJSON(filepath.Join(s.takerDir(job, runID), takerFile(taker.Actor, taker.Project, taker.Assignment)), taker)
}

// Taker reads what RecordTaker noted for this actor and Assignment.
func (s Store) Taker(job, runID, actor, project, assignment string) (Taker, bool, error) {
	if !jobIDPattern.MatchString(job) || !runIDPattern.MatchString(runID) {
		return Taker{}, false, nil
	}
	var taker Taker
	err := readJSON(filepath.Join(s.takerDir(job, runID), takerFile(actor, project, assignment)), &taker)
	if errors.Is(err, fs.ErrNotExist) {
		return Taker{}, false, nil
	}
	if err != nil || taker.Actor != actor || taker.Project != project || taker.Assignment != assignment {
		return Taker{}, false, errors.Join(err, fmt.Errorf("taker record of run %s does not match", runID))
	}
	return taker, true, nil
}
