// Package agentregister is the register of agents on this machine: one JSON
// file per session in a directory, written by the agent itself (ply agent
// hello) or by the operation that started it. A post has no expiry; Forget
// removes it. Merge joins the posts with what Herdr sees and the agents' own
// status posts, and computes the deviations.
// Errors are *Error with a fixed Class and a detail without paths or input.
package agentregister

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/plan"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
)

// Error classes shared with the CLI contract.
const (
	ClassInvalidArguments = "agent_register_invalid_arguments"
	ClassIOError          = "agent_register_io_error"
	ClassConflict         = "agent_register_conflict"
)

// Error is one `<class>: <detail>` failure.
type Error struct{ Class, Detail string }

func (e *Error) Error() string { return e.Class + ": " + e.Detail }

// Who wrote a post: the agent itself, or the Ply operation that started it.
const (
	StartedByAgent = "agent"
	StartedByPly   = "ply"
)

// Providers are the agents a session can belong to.
var Providers = []string{"claude", "codex"}

// QuotaOverride records the reason and quota evidence for an explicitly overridden start.
type QuotaOverride struct {
	Reason string            `json:"reason"`
	Code   string            `json:"code"`
	Rates  map[string]string `json:"rates"`
}

// Record is the post of one session. Actor, <provider>:<session>, is the key;
// Name is the identity everything stored uses. Project, Repo, Task and Model
// are empty when they are not set. Plan is the plan the agent works on now, or
// nil; only ply agent plan, a hello that creates the post and a Ply start set it.
type Record struct {
	goneSince     time.Time
	QuotaOverride *QuotaOverride `json:"quota_override,omitempty"`

	Actor        string `json:"actor"`
	Name         string `json:"name"`
	Role         string `json:"role"`
	Project      string `json:"project"`
	Repo         string `json:"repo"`
	Task         string `json:"task"`
	Plan         *Plan  `json:"plan"`
	Cwd          string `json:"cwd"`
	Provider     string `json:"provider"`
	Model        string `json:"model"`
	Effort       string `json:"effort,omitempty"`
	RegisteredAt string `json:"registered_at"`
	StartedBy    string `json:"started_by"`

	StartedByAgent *string `json:"started_by_agent"`
	// RegisteredPane is the Herdr pane the session registered from, or ""
	// outside Herdr. Bind, and with it Merge, message delivery and agent
	// start, uses it when Herdr shows an older session there.
	RegisteredPane string `json:"registered_pane,omitempty"`
	// HerdrSessionAtRegister is the other actor Herdr showed in that pane at
	// hello, if any. Each hello replaces it.
	HerdrSessionAtRegister string `json:"herdr_session_at_register,omitempty"`
	// ResumeWorkspace is the Herdr workspace of the tab Ply closed when the
	// session had reported done (ply agent close --when-idle), or "". While
	// it is set, a new message to the agent starts the session again in a
	// new tab there (see agentmessage.Delivery.Resume). SetResume sets it and
	// TakeResume uses it; a hello and a start write the post without it.
	ResumeWorkspace string `json:"resume_workspace,omitempty"`
}

// Plan names one plan of a Project: PLAN-<n> in Project.
type Plan struct {
	Project string `json:"project"`
	ID      string `json:"id"`
}

// String is the plan as <project>:PLAN-<n>.
func (p Plan) String() string { return p.Project + ":" + p.ID }

// ParsePlan reads [<project>:]PLAN-<n>; a bare ID is a plan of project. ok is
// false when value has another form, such as PLAN-<n>/<step>.
func ParsePlan(value, project string) (Plan, bool) {
	p := Plan{Project: project, ID: value}
	if before, after, found := strings.Cut(value, ":"); found {
		p = Plan{Project: before, ID: after}
	}
	return p, checkPlan(p) == ""
}

func checkPlan(p Plan) string {
	if workspace.ValidateIdentifier("project", p.Project) != nil || !plan.ValidID(p.ID) {
		return "plan must be <project>:PLAN-<n> with a Project ID"
	}
	return ""
}

// InvalidFile is a file that cannot be read; File is only its name.
type InvalidFile struct {
	File  string `json:"file"`
	Error string `json:"error"`
}

// Store reads and writes the posts of one directory.
type Store struct {
	dir string
	now func() time.Time
}

// Open returns the store for directory, the absolute register directory
// itself, with the clock now. Nothing is created until Put.
func Open(directory string, now func() time.Time) Store {
	return Store{dir: directory, now: now}
}

// OpenState opens the machine register below the XDG state root.
func OpenState(root string, now func() time.Time) Store {
	return Open(filepath.Join(root, "ply", "agents"), now)
}

const (
	fileSuffix    = ".json"
	schemaVersion = 1
	maxFileBytes  = 16 << 10
	maxTextRunes  = 200
	maxCwdRunes   = 1024
	timeLayout    = "2006-01-02T15:04:05Z"
)

var (
	// NamePattern is the rule for an agent's name.
	NamePattern  = workspacedef.AgentNamePattern
	actorPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,19}:[A-Za-z0-9._-]{1,80}$`)
	filePattern  = regexp.MustCompile(`^[0-9a-f]{32}\.json$`)
)

// document is the content of one post file.
type document struct {
	GoneSince     time.Time `json:"gone_since,omitzero"`
	SchemaVersion int       `json:"schema_version"`
	Record
}

// OwnerName is reserved for a message sent outside an agent session.
const OwnerName = "owner"

// Put replaces the post of r.Actor with r, registered now, and returns it.
func (s Store) Put(r Record) (Record, error) {
	return s.writeLocked(func() (Record, error) { return s.put(r) })
}

// RegisterStart records a launch, preserving session-reported choices on
// resume. A plan the session has already set stays: r.Plan is given only to a
// post without one.
func (s Store) RegisterStart(r Record, resume bool, startID string) (Record, error) {
	return s.writeLocked(func() (Record, error) {
		sameStart := false
		if startID != "" {
			var err error
			sameStart, err = s.bindStart(startID, r.Actor)
			if err != nil {
				return Record{}, err
			}
		}
		if _, err := os.Lstat(s.path(r.Actor)); err == nil {
			old, detail := s.read(fileName(r.Actor))
			switch {
			case detail != "" && resume:
				return Record{}, ioError("read existing post", errors.New(detail))
			case detail != "":
				// A new start replaces an unreadable post, as before.
			default:
				if resume {
					r.QuotaOverride = old.QuotaOverride
				}
				if resume || (old.StartedBy == StartedByPly && (old.RegisteredPane == "" || old.RegisteredPane == r.RegisteredPane)) {
					r.Model, r.Effort = old.Model, old.Effort
				}
				if sameStart && r.Repo == "" {
					r.Repo = old.Repo
				}
				if old.Plan != nil {
					r.Plan = old.Plan
				}
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return Record{}, ioError("read existing post", err)
		}
		return s.put(r)
	})
}

// RepairStart writes r only when the session has no post, as a repeated start
// of a finished launch does; an existing post stays as it is and is returned.
// written says whether r was written.
func (s Store) RepairStart(r Record, startID string) (stored Record, written bool, err error) {
	stored, err = s.writeLocked(func() (Record, error) {
		if startID != "" {
			if _, err := s.bindStart(startID, r.Actor); err != nil {
				return Record{}, err
			}
		}
		if _, err := os.Lstat(s.path(r.Actor)); err == nil {
			old, detail := s.read(fileName(r.Actor))
			if detail != "" {
				return Record{}, ioError("read existing post", errors.New(detail))
			}
			return old, nil
		} else if !errors.Is(err, fs.ErrNotExist) {
			return Record{}, ioError("read existing post", err)
		}
		written = true
		return s.put(r)
	})
	return stored, written && err == nil, err
}

const (
	RoleDelegate = "delegate"
	roleReviewer = "reviewer"
)

type HelloStart struct {
	StartedByPly bool
	Record       string
	Observed     []LiveAgent
	CheckRepo    func(project, repo string) error
	PrepareHand  func(*Record) error
}

func (s Store) Hello(r Record, supplied map[string]bool, start HelloStart) (Record, error) {
	return s.writeLocked(func() (Record, error) {
		var old Record
		var found bool
		if _, err := os.Lstat(s.path(r.Actor)); err == nil {
			var detail string
			old, detail = s.read(fileName(r.Actor))
			if detail != "" && start.StartedByPly {
				return Record{}, ioError("read existing post", errors.New(detail))
			}
			found = detail == ""
		} else if !errors.Is(err, fs.ErrNotExist) {
			return Record{}, ioError("read existing post", err)
		}
		if old.StartedBy == StartedByPly {
			var launch startRecord
			_ = json.Unmarshal([]byte(start.Record), &launch)
			if err := s.CheckStartBinding(r.Actor, launch.ID); err != nil {
				return Record{}, err
			}
			id := ""
			if start.StartedByPly && launch.Provider == old.Provider && launch.Name == old.Name && startIDPattern.MatchString(launch.ID) {
				bound, err := s.startBinding(launch.ID)
				if err != nil {
					return Record{}, err
				}
				if bound == "" {
					id = launch.ID
				}
			}
			return s.bindHello(r, supplied, start, old, id, true)
		}
		if !found && start.StartedByPly {
			var launch startRecord
			if start.Record == "" {
				return Record{}, invalidArguments("Ply started this session but its start record is missing; use a new start")
			}
			if err := json.Unmarshal([]byte(start.Record), &launch); err != nil {
				return Record{}, invalidArguments("the Ply start record is invalid; use a new start")
			}
			if launch.ID == "" {
				return Record{}, invalidArguments("the Ply start record has no start ID; use a new start")
			}
			bound, err := s.startBinding(launch.ID)
			if err != nil {
				return Record{}, err
			}
			if launch.Provider == r.Provider && (bound == "" || bound == r.Actor) {
				_, session, _ := strings.Cut(r.Actor, ":")
				return s.bindHello(r, supplied, start, launch.Record.BindStart(session, ""), launch.ID, false)
			}
		}
		if start.PrepareHand != nil {
			if err := start.PrepareHand(&r); err != nil {
				return Record{}, err
			}
		}
		if found {
			r.Task, r.StartedBy, r.QuotaOverride, r.Plan = old.Task, old.StartedBy, old.QuotaOverride, old.Plan
			r.StartedByAgent = old.StartedByAgent
			if !supplied["project"] {
				r.Project = old.Project
			}
			if !supplied["repo"] {
				r.Repo = old.Repo
			}
			if !supplied["model"] {
				r.Model = old.Model
			}
			if !supplied["effort"] {
				r.Effort = old.Effort
			}
		}
		return s.put(r)
	})
}

func (s Store) bindHello(r Record, supplied map[string]bool, start HelloStart, record Record, startID string, existing bool) (Record, error) {
	role := r.Role
	if role == RoleDelegate && record.Role == roleReviewer {
		role = record.Role
	}
	for _, field := range []struct{ flag, asked, started string }{
		{"name", r.Name, record.Name}, {"role", role, record.Role},
		{"project", r.Project, record.Project}, {"repo", r.Repo, record.Repo},
	} {
		if field.flag == "repo" && field.started == "" {
			continue
		}
		if supplied[field.flag] && field.asked != field.started {
			return Record{}, invalidArguments(fmt.Sprintf("--%s conflicts with the Ply start, which registered %q; omit the flag or use that value", field.flag, field.started))
		}
	}
	previous := record
	if supplied["repo"] && record.Repo == "" && r.Repo != "" {
		if start.CheckRepo != nil {
			if err := start.CheckRepo(record.Project, r.Repo); err != nil {
				return Record{}, err
			}
		}
		record.Repo = r.Repo
	}
	if supplied["model"] {
		record.Model = r.Model
	}
	if supplied["effort"] {
		record.Effort = r.Effort
	}
	if pane := r.RegisteredPane; pane != "" && (pane != record.RegisteredPane || record.ResumeWorkspace != "") {
		for _, a := range start.Observed {
			if a.Pane != pane || a.Provider == "" || a.Session == "" {
				continue
			}
			if a.Provider+":"+a.Session != record.Actor {
				return Record{}, invalidArguments(fmt.Sprintf("Herdr shows a different session in pane %q; check the pane and run ply agent hello again", pane))
			}
			record.RegisteredPane, record.HerdrSessionAtRegister, record.ResumeWorkspace = pane, "", ""
			break
		}
	}
	if startID != "" {
		if _, err := s.bindStart(startID, record.Actor); err != nil {
			return Record{}, err
		}
	}
	if !existing {
		return s.put(record)
	}
	if record == previous {
		return record, nil
	}
	return s.write(record)
}

// SetPlan sets the plan of the post of actor, or clears it when plan is nil.
// Every other field, registered_at too, stays as it is. A non-empty project is
// the Project a bare plan ID was read in: the post must still have it.
func (s Store) SetPlan(actor string, p *Plan, project string) (Record, error) {
	return s.writeLocked(func() (Record, error) {
		if _, err := os.Lstat(s.path(actor)); errors.Is(err, fs.ErrNotExist) {
			return Record{}, invalidArguments("this session has no post; run ply agent hello first")
		} else if err != nil {
			return Record{}, ioError("read existing post", err)
		}
		r, detail := s.read(fileName(actor))
		if detail != "" {
			return Record{}, ioError("read existing post", errors.New(detail))
		}
		if project != "" && r.Project != project {
			return Record{}, &Error{Class: ClassConflict, Detail: "the post's project changed from " + project + " while the plan was read; run ply agent plan set again"}
		}
		r.Plan = p
		return s.write(r)
	})
}

// SetResume marks the post of actor as one of a session Ply closed in the
// Herdr workspace workspace. Every other field, registered_at too, stays as
// it is.
func (s Store) SetResume(actor, workspace string) (Record, error) {
	return s.writeLocked(func() (Record, error) {
		r, found, err := s.Find(actor)
		if err != nil {
			return Record{}, err
		}
		if !found {
			return Record{}, invalidArguments("the session has no post")
		}
		r.ResumeWorkspace = workspace
		return s.write(r)
	})
}

// TakeResume removes the mark SetResume set on the post of actor and returns
// the workspace it held, or "" when the post has none, is gone, or is no
// longer the one to start: the post must have project, every post with its
// name too, and be the only newest one with the name (see Newest), read from
// the whole register. The mark is read and removed under the register lock,
// so only one caller gets it.
func (s Store) TakeResume(actor, project string) (workspace string, err error) {
	_, err = s.writeLocked(func() (Record, error) {
		records, invalid, err := s.List()
		if err == nil && len(invalid) != 0 {
			err = ioError("read the register", errors.New(invalid[0].File+": "+invalid[0].Error))
		}
		if err != nil {
			return Record{}, err
		}
		r, found, err := s.Find(actor)
		if err != nil || !found || r.ResumeWorkspace == "" {
			return Record{}, err
		}
		if newest, _, only := Newest(records, r.Name); !only || newest.Actor != actor {
			return Record{}, nil
		}
		for _, other := range records {
			if other.Name == r.Name && other.Project != project {
				return Record{}, nil
			}
		}
		workspace, r.ResumeWorkspace = r.ResumeWorkspace, ""
		return s.write(r)
	})
	if err != nil {
		return "", err
	}
	return workspace, nil
}

// ClearResume removes the mark SetResume set on the post of actor, if the
// post has one: the session is closed by hand and no message starts it.
func (s Store) ClearResume(actor string) error {
	_, err := s.writeLocked(func() (Record, error) {
		r, found, err := s.Find(actor)
		if err != nil || !found || r.ResumeWorkspace == "" {
			return Record{}, err
		}
		r.ResumeWorkspace = ""
		return s.write(r)
	})
	return err
}

// Newest is the post with name that was registered last, and whether it is
// the only post with name registered at that time. registered_at has whole
// seconds, so two sessions can share it.
func Newest(records []Record, name string) (newest Record, found, only bool) {
	for _, r := range records {
		switch {
		case r.Name != name:
		case !found || r.RegisteredAt > newest.RegisteredAt:
			newest, found, only = r, true, true
		case r.RegisteredAt == newest.RegisteredAt:
			only = false
		}
	}
	return newest, found, only
}

func (s Store) writeLocked(write func() (Record, error)) (r Record, err error) {
	err = s.withLock(func() error {
		var writeErr error
		r, writeErr = write()
		return writeErr
	})
	return r, err
}

func (s Store) withLock(write func() error) (err error) {
	if !filepath.IsAbs(s.dir) {
		return invalidArguments("register directory must be absolute")
	}
	if err = os.MkdirAll(filepath.Dir(s.dir), 0755); err != nil {
		return ioError("create register parent", err)
	}
	lock, err := filelock.Acquire(s.dir+".lock", filelock.Options{})
	if err != nil {
		return ioError("lock register", err)
	}
	defer func() {
		if e := lock.Release(); e != nil {
			err = errors.Join(err, ioError("unlock register", e))
		}
	}()
	return write()
}

func (s Store) put(r Record) (Record, error) {
	if !filepath.IsAbs(s.dir) {
		return Record{}, invalidArguments("register directory must be absolute")
	}
	if r.Name == OwnerName {
		return Record{}, invalidArguments("owner is reserved")
	}
	r.goneSince = time.Time{}
	r.RegisteredAt = s.now().UTC().Format(timeLayout)
	return s.write(r)
}

// write stores r as it is.
func (s Store) write(r Record) (Record, error) {
	if detail := check(r); detail != "" {
		return Record{}, invalidArguments(detail)
	}
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(document{SchemaVersion: schemaVersion, Record: r, GoneSince: r.goneSince}); err != nil {
		return Record{}, ioError("encode post", err)
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return Record{}, ioError("create register directory", err)
	}
	if err := atomicfile.Replace(s.path(r.Actor), buffer.Bytes(), 0o644); err != nil {
		return Record{}, ioError("write post", err)
	}
	return r, nil
}

// Forget removes the post of actor and reports whether one was removed.
func (s Store) Forget(actor string) (bool, error) {
	if !actorPattern.MatchString(actor) {
		return false, invalidArguments(actorRule)
	}
	removed := false
	_, err := s.writeLocked(func() (Record, error) {
		err := os.Remove(s.path(actor))
		if errors.Is(err, fs.ErrNotExist) {
			return Record{}, nil
		}
		if err != nil {
			return Record{}, ioError("remove post", err)
		}
		removed = true
		return Record{}, nil
	})
	return removed && err == nil, err
}

// Changed is the modification time of the post of actor: the last time it
// was written.
func (s Store) Changed(actor string) (time.Time, error) {
	info, err := os.Lstat(s.path(actor))
	if err != nil {
		return time.Time{}, ioError("read post", err)
	}
	return info.ModTime(), nil
}

// Removed is the file of a removed post and its size; Path is empty when
// nothing was removed.
type Removed struct {
	Path  string
	Bytes int64
}

// ForgetUnchangedSince removes the post of actor when it is a regular file
// that has not changed since cutoff, checked under the register lock. With apply false it
// only reports the post it would remove.
func (s Store) ForgetUnchangedSince(actor string, cutoff time.Time, apply bool) (Removed, error) {
	if !actorPattern.MatchString(actor) {
		return Removed{}, invalidArguments(actorRule)
	}
	var removed Removed
	_, err := s.writeLocked(func() (Record, error) {
		path := s.path(actor)
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			return Record{}, nil
		}
		if err != nil {
			return Record{}, ioError("read post", err)
		}
		if !info.Mode().IsRegular() || info.ModTime().After(cutoff) {
			return Record{}, nil
		}
		if apply {
			if err := os.Remove(path); err != nil {
				return Record{}, ioError("remove post", err)
			}
		}
		removed = Removed{Path: path, Bytes: info.Size()}
		return Record{}, nil
	})
	if err != nil {
		return Removed{}, err
	}
	return removed, nil
}

// List returns every readable post sorted by actor, and every file that
// cannot be read.
func (s Store) List() ([]Record, []InvalidFile, error) {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, ioError("read register directory", err)
	}
	var records []Record
	var invalid []InvalidFile
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, fileSuffix) {
			continue
		}
		r, detail := s.read(name)
		if detail != "" {
			invalid = append(invalid, InvalidFile{File: name, Error: detail})
			continue
		}
		records = append(records, r)
	}
	sort.Slice(records, func(i, j int) bool { return records[i].Actor < records[j].Actor })
	return records, invalid, nil
}

// Find reads the post of actor. found is false when the session has no post;
// an error means it has one that cannot be read, which is not the same.
func (s Store) Find(actor string) (r Record, found bool, err error) {
	if _, err := os.Lstat(s.path(actor)); errors.Is(err, fs.ErrNotExist) {
		return Record{}, false, nil
	} else if err != nil {
		return Record{}, false, ioError("read post", err)
	}
	r, detail := s.read(fileName(actor))
	if detail != "" {
		return Record{}, false, ioError("read post", errors.New(detail))
	}
	return r, true, nil
}

// read decodes one post. Fields this version does not know are kept out, not
// refused: a later version may write more.
func (s Store) read(name string) (Record, string) {
	if !filePattern.MatchString(name) {
		return Record{}, "invalid file name"
	}
	path := filepath.Join(s.dir, name)
	info, err := os.Lstat(path)
	if err != nil {
		return Record{}, "cannot inspect file"
	}
	if !info.Mode().IsRegular() {
		return Record{}, "not a regular file"
	}
	if info.Size() > maxFileBytes {
		return Record{}, "file too large"
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return Record{}, "cannot read file"
	}
	var d document
	if json.Unmarshal(contents, &d) != nil {
		return Record{}, "invalid JSON"
	}
	if d.SchemaVersion != schemaVersion {
		return Record{}, "unknown schema_version"
	}
	if check(d.Record) != "" {
		return Record{}, "invalid post"
	}
	if fileName(d.Actor) != name {
		return Record{}, "actor does not match file name"
	}
	d.Record.goneSince = d.GoneSince
	return d.Record, ""
}

const actorRule = "actor must be <provider>:<session> such as claude:<session-id>"

// check returns what is wrong with r, or "".
func check(r Record) string {
	provider, _, _ := strings.Cut(r.Actor, ":")
	_, registeredErr := time.Parse(timeLayout, r.RegisteredAt)
	switch {
	case !actorPattern.MatchString(r.Actor):
		return actorRule
	case provider != r.Provider || (provider != Providers[0] && provider != Providers[1]):
		return "provider must be " + strings.Join(Providers, " or ") + " and start the actor"
	case !NamePattern.MatchString(r.Name):
		return "name must match " + NamePattern.String()
	case !plainText(r.Role):
		return "role must be one line of 1 to 200 characters"
	case r.Project != "" && workspace.ValidateIdentifier("project", r.Project) != nil:
		return "project must be a Project ID"
	case r.Repo != "" && workspace.ValidateIdentifier("repository", r.Repo) != nil:
		return "repo must be a repository ID"
	case r.Plan != nil && checkPlan(*r.Plan) != "":
		return checkPlan(*r.Plan)
	case r.Task != "" && !plainText(r.Task), r.Model != "" && !plainText(r.Model), r.Effort != "" && !plainText(r.Effort):
		return "task, model and effort must be one line of at most 200 characters"
	case r.RegisteredPane != "" && !plainText(r.RegisteredPane):
		return "registered_pane must be one line of at most 200 characters"
	case r.HerdrSessionAtRegister != "" && !plainText(r.HerdrSessionAtRegister):
		return "herdr_session_at_register must be one line of at most 200 characters"
	case r.ResumeWorkspace != "" && !plainText(r.ResumeWorkspace):
		return "resume_workspace must be one line of at most 200 characters"
	case !filepath.IsAbs(r.Cwd):
		return "cwd must be an absolute path"
	case utf8.RuneCountInString(r.Cwd) > maxCwdRunes:
		return "cwd must be at most 1024 characters"
	case !plainTextOf(r.Cwd, maxCwdRunes):
		return "cwd must be one line without control characters"
	case r.StartedBy != StartedByAgent && r.StartedBy != StartedByPly:
		return "started_by must be " + StartedByAgent + " or " + StartedByPly
	case r.StartedByAgent != nil && !NamePattern.MatchString(*r.StartedByAgent):
		return "started_by_agent must match the agent name format"
	case registeredErr != nil:
		return "registered_at must be a UTC time"
	}
	return ""
}

// plainText reports whether s is one non-blank line of at most maxTextRunes
// without control characters and surrounding space.
func plainText(s string) bool { return plainTextOf(s, maxTextRunes) }

// plainTextOf is plainText with the limit max.
func plainTextOf(s string, max int) bool {
	if s == "" || !utf8.ValidString(s) || strings.TrimSpace(s) != s || utf8.RuneCountInString(s) > max {
		return false
	}
	return !strings.ContainsFunc(s, unicode.IsControl)
}

// fileName keeps actor characters such as ':' out of file names.
func fileName(actor string) string {
	sum := sha256.Sum256([]byte(actor))
	return hex.EncodeToString(sum[:16]) + fileSuffix
}

func (s Store) path(actor string) string { return filepath.Join(s.dir, fileName(actor)) }

func invalidArguments(detail string) error {
	return &Error{Class: ClassInvalidArguments, Detail: detail}
}

// ioError keeps only the error kind, never the path inside err.
func ioError(action string, err error) error {
	kind := "failed"
	switch {
	case errors.Is(err, fs.ErrPermission):
		kind = "permission denied"
	case errors.Is(err, fs.ErrNotExist):
		kind = "not found"
	}
	return &Error{Class: ClassIOError, Detail: action + ": " + kind}
}

// RenameAgent gives the posts of project named name the name newName, and the
// posts of every Project that name started the starter newName. Every other
// field, registered_at too, stays. It returns how many posts changed, by the
// Project of the post. A post that cannot be read stays as it is.
func (s Store) RenameAgent(project, name, newName string) (map[string]int, error) {
	changed := map[string]int{}
	_, err := s.writeLocked(func() (Record, error) {
		records, _, err := s.List()
		if err != nil {
			return Record{}, err
		}
		for _, r := range records {
			named := r.Project == project && r.Name == name
			started := r.StartedByAgent != nil && *r.StartedByAgent == name
			if !named && !started {
				continue
			}
			if named {
				r.Name = newName
			}
			if started {
				r.StartedByAgent = &newName
			}
			if _, err := s.write(r); err != nil {
				return Record{}, err
			}
			changed[r.Project]++
		}
		return Record{}, nil
	})
	return changed, err
}
