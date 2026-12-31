package agentregister

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
)

const StartRecordEnv = "PLY_AGENT_START_RECORD"

type startRecord struct {
	Record
	ID  string      `json:"start_id,omitempty"`
	For *StartedFor `json:"started_for,omitempty"`
}

// StartedFor is the Assignment a start was made for, in the Ply workspace
// whose physical root is Workspace.
type StartedFor struct {
	Assignment string `json:"assignment"`
	Workspace  string `json:"workspace"`
}

// StartedForOf reads the Assignment of the start record raw, or nil when the
// start was made for none or raw is no start record.
func StartedForOf(raw string) *StartedFor {
	var launch startRecord
	if json.Unmarshal([]byte(raw), &launch) != nil {
		return nil
	}
	return launch.For
}

var startIDPattern = regexp.MustCompile(`^[A-Z2-7]{26}$`)

const StartBindingsKept = 15 * 24 * time.Hour

func (r Record) StartEnv(starter *string, startID string) string {
	return r.AssignmentStartEnv(starter, startID, nil)
}

// AssignmentStartEnv is StartEnv for a start made for an Assignment.
func (r Record) AssignmentStartEnv(starter *string, startID string, startedFor *StartedFor) string {
	r = r.BindStart("", "")
	r.Actor, r.RegisteredAt, r.StartedByAgent = "", "", starter
	raw, _ := json.Marshal(startRecord{Record: r, ID: startID, For: startedFor})
	return StartRecordEnv + "=" + string(raw)
}

func (s Store) startBinding(id string) (string, error) {
	if !startIDPattern.MatchString(id) {
		return "", invalidArguments("invalid Ply start ID; use a new start")
	}
	data, err := os.ReadFile(filepath.Join(s.dir, "start-bindings", id))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", ioError("read start binding", err)
	}
	actor := string(data)
	if !actorPattern.MatchString(actor) {
		return "", ioError("read start binding", errors.New("invalid actor"))
	}
	return actor, nil
}

func (s Store) bindStart(id, actor string) (bool, error) {
	bound, err := s.startBinding(id)
	if err != nil {
		return false, err
	}
	if bound == actor {
		return true, nil
	}
	if bound != "" {
		return false, invalidArguments("the Ply start is already bound to another session")
	}
	if !actorPattern.MatchString(actor) {
		return false, invalidArguments("invalid session actor")
	}
	dir := filepath.Join(s.dir, "start-bindings")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return false, ioError("create start bindings", err)
	}
	if err := atomicfile.Replace(filepath.Join(dir, id), []byte(actor), 0600); err != nil {
		return false, ioError("write start binding", err)
	}
	return false, s.removeExpiredStartBindings(dir)
}

func (s Store) removeExpiredStartBindings(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ioError("read start bindings", err)
	}
	expired := s.now().Add(-StartBindingsKept)
	var failures []error
	for _, entry := range entries {
		if !startIDPattern.MatchString(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if !info.ModTime().Before(expired) {
			continue
		}
		if actor, err := s.startBinding(entry.Name()); err == nil && actor != "" {
			if _, err := os.Lstat(s.path(actor)); err == nil {
				continue
			}
		}
		if err := os.Remove(filepath.Join(dir, entry.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			failures = append(failures, err)
		}
	}
	if err := errors.Join(failures...); err != nil {
		return ioError("remove expired start bindings", err)
	}
	return nil
}

func (s Store) CheckStartBinding(actor, startID string) error {
	if startIDPattern.MatchString(startID) {
		bound, err := s.startBinding(startID)
		if err != nil || bound == actor {
			return err
		}
	}
	dir := filepath.Join(s.dir, "start-bindings")
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return ioError("read start bindings", err)
	}
	for _, entry := range entries {
		if !startIDPattern.MatchString(entry.Name()) {
			continue
		}
		bound, err := s.startBinding(entry.Name())
		if err != nil {
			return err
		}
		if bound == actor {
			return nil
		}
	}
	return invalidArguments("the registered Ply session has no start ID; use a new start")
}

func (r Record) BindStart(session, pane string) Record {
	r.Actor = r.Provider + ":" + session
	r.RegisteredPane = pane
	r.StartedBy = StartedByPly
	r.ResumeWorkspace, r.HerdrSessionAtRegister = "", ""
	return r
}

type StartBinding struct {
	Start  string
	Actor  string
	At     time.Time
	Unread bool
}

func (s Store) StartBindingsSince(after time.Time, also []string) ([]StartBinding, error) {
	entries, err := os.ReadDir(filepath.Join(s.dir, "start-bindings"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, ioError("read start bindings", err)
	}
	var bindings []StartBinding
	for _, entry := range entries {
		if !startIDPattern.MatchString(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, ioError("read start binding", err)
		}
		if info.ModTime().Before(after) && !slices.Contains(also, entry.Name()) {
			continue
		}
		actor, err := s.startBinding(entry.Name())
		bindings = append(bindings, StartBinding{Start: entry.Name(), Actor: actor, At: info.ModTime(), Unread: err != nil || actor == ""})
	}
	return bindings, nil
}
