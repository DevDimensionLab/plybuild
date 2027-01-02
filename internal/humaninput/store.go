package humaninput

import (
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/privatestore"
	"github.com/devdimensionlab/plybuild/internal/storechange"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// store is the human-input store of one Project, in its work directory
// (ProjectWork.HumanInput). Each fact is its own write-once file, so no crash
// can leave a half-applied multi-file change:
//
//	questions/<id>.json      immutable question
//	answers/<id>.json        the one winning answer request
//	receipts/<id>.json       agent-reported receipt of that answer
//	continuations/<id>.json  agent-reported use of that answer
//	withdrawals/<id>.json    agent withdrawal of an unanswered question
//	queues/<id>.json         the answer's queued_items are written to the queue
//	store.lock               held only while one write decides; never while waiting
type store struct{ work workspace.ProjectWork }

func (s store) root() string { return s.work.Workspace }
func (s store) dir() string  { return s.work.HumanInput() }
func factPath(s store, kind, id string) string {
	return filepath.Join(s.dir(), kind, id+".json")
}
func questionPath(s store, id string) string     { return factPath(s, "questions", id) }
func answerPath(s store, id string) string       { return factPath(s, "answers", id) }
func receiptPath(s store, id string) string      { return factPath(s, "receipts", id) }
func continuationPath(s store, id string) string { return factPath(s, "continuations", id) }
func withdrawalPath(s store, id string) string   { return factPath(s, "withdrawals", id) }
func queuePath(s store, id string) string        { return factPath(s, "queues", id) }

// projectStore is the store of project; found is false when the workspace
// defines no such Project.
func projectStore(root, project string) (s store, found bool, err error) {
	works, e := workspace.DefinedWork(root)
	if e != nil {
		return store{}, false, invalidState("the Projects of the workspace cannot be read")
	}
	for _, work := range works {
		if string(work.Project) == project {
			return store{work}, true, nil
		}
	}
	return store{}, false, nil
}

// locate finds the store of the Project whose work holds question id. IDs
// are unique in the workspace: they bind its root and the question's Project.
func locate(root, id string) (store, error) {
	works, e := workspace.DefinedWork(root)
	if e != nil {
		return store{}, invalidState("the Projects of the workspace cannot be read")
	}
	var found []store
	for _, work := range works {
		s := store{work}
		_, e := os.Lstat(questionPath(s, id))
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return store{}, invalidState("question " + id + " cannot be inspected in Project " + string(work.Project))
		}
		found = append(found, s)
	}
	switch len(found) {
	case 0:
		return store{}, fail(CodeNotFound, "no question "+id+" exists in this workspace")
	case 1:
		return found[0], nil
	default:
		return store{}, invalidState("question " + id + " is stored in Projects " + string(found[0].work.Project) + " and " + string(found[1].work.Project))
	}
}

const maxFactBytes = 512 << 10

type questionRecord struct {
	DigestBasis    string   `json:"digest_basis"`
	RecordSHA256   string   `json:"record_sha256"`
	WorkspaceID    string   `json:"workspace_id"`
	QuestionID     string   `json:"question_id"`
	QuestionSHA256 string   `json:"question_sha256"`
	PublicationKey string   `json:"publication_key"`
	Scope          Scope    `json:"scope"`
	Source         Source   `json:"source"`
	Text           string   `json:"text"`
	Reason         string   `json:"reason"`
	AnswerKind     string   `json:"answer_kind"`
	Options        []Option `json:"options"`
	BacklogItems   []string `json:"backlog_items,omitempty"`
	Plans          []string `json:"plans,omitempty"`
	CreatedAtUTC   string   `json:"created_at_utc"`
}

type answerRecord struct {
	EvidenceSHA256 string        `json:"evidence_sha256"`
	Request        AnswerRequest `json:"request"`
	RequestSHA256  string        `json:"request_sha256"`
	RecordedAtUTC  string        `json:"recorded_at_utc"`
	QueuedItems    []string      `json:"queued_items,omitempty"`
}

type queueRecord struct {
	RequestID     string `json:"request_id"`
	RequestSHA256 string `json:"request_sha256"`
	WrittenAtUTC  string `json:"written_at_utc"`
}

func canonical(v any) []byte {
	b, e := privatestore.Canonical(v)
	if e != nil {
		panic(e)
	}
	return b
}
func digestOf(v any) string {
	x := sha256.Sum256(canonical(v))
	return "sha256:" + hex.EncodeToString(x[:])
}

// The question identity is stable for one workspace, project and key, so a
// resumed agent re-publishing the same key finds the same question.
func questionIDFor(workspaceID, project, key string) string {
	x := sha256.Sum256(canonical(map[string]string{"purpose": "human_input_question_identity_v1", "workspace": workspaceID, "project_id": project, "publication_key": key}))
	return "hiq_" + hex.EncodeToString(x[:16])
}

// question_sha256 binds scope, title, text, reason, kind, options and backlog
// items; agent source facts and later status observations are deliberately
// outside it. Without backlog items the digest is that of a question from
// before the field existed.
func questionDigest(r questionRecord) string {
	return digestOf(struct {
		Purpose        string   `json:"purpose"`
		Workspace      string   `json:"workspace"`
		QuestionID     string   `json:"question_id"`
		PublicationKey string   `json:"publication_key"`
		Scope          Scope    `json:"scope"`
		Text           string   `json:"text"`
		Reason         string   `json:"reason"`
		AnswerKind     string   `json:"answer_kind"`
		Options        []Option `json:"options"`
		BacklogItems   []string `json:"backlog_items,omitempty"`
		Plans          []string `json:"plans,omitempty"`
	}{"human_input_question_v1", r.DigestBasis, r.QuestionID, r.PublicationKey, r.Scope, r.Text, r.Reason, r.AnswerKind, r.Options, r.BacklogItems, r.Plans})
}

func questionProof(r questionRecord) string {
	return digestOf([]string{"human_input_question_record_v1", r.WorkspaceID, r.QuestionSHA256})
}

func bindingOf(r AnswerRequest) string {
	return digestOf(struct {
		Kind           string      `json:"kind"`
		SchemaVersion  int         `json:"schema_version"`
		Mode           string      `json:"mode"`
		Purpose        string      `json:"purpose"`
		Workspace      string      `json:"workspace"`
		QuestionID     string      `json:"question_id"`
		QuestionSHA256 string      `json:"question_sha256"`
		Scope          Scope       `json:"scope"`
		RequestID      string      `json:"request_id"`
		Answer         AnswerValue `json:"answer"`
		QueueItems     []string    `json:"queue_items,omitempty"`
	}{r.Kind, r.SchemaVersion, r.Mode, r.Purpose, r.Workspace, r.QuestionID, r.QuestionSHA256, r.Scope, r.RequestID, r.Answer, r.QueueItems})
}

// RequestSHA256 is the digest of the complete canonical request.
func RequestSHA256(r AnswerRequest) string { return digestOf(r) }

func answerEvidence(workspaceID, questionSHA, requestSHA string) string {
	return digestOf([]string{"human_input_answer_evidence_v1", workspaceID, questionSHA, requestSHA})
}

func sameString(a, b *string) bool { return (a == nil) == (b == nil) && (a == nil || *a == *b) }
func sameScope(a, b Scope) bool {
	return a.ProjectID == b.ProjectID && sameString(a.RepoID, b.RepoID) && sameString(a.TaskID, b.TaskID) && a.ActivityID == b.ActivityID && a.ActivityTitle == b.ActivityTitle
}

func invalidState(detail string) error {
	return fail(CodeStateInvalid, detail+"; nothing was repaired or changed")
}

// readFact decodes one optional private fact. A missing file is (false, nil);
// a symlink, wrong type, public mode or malformed content is an error.
func readFact(path string, out any) (bool, error) {
	raw, e := privatestore.PrivateRead(path, maxFactBytes)
	return decodeFact(path, out, raw, e)
}

func decodeFact(path string, out any, raw []byte, e error) (bool, error) {
	if os.IsNotExist(e) {
		return false, nil
	}
	if e != nil {
		return false, invalidState("unsafe or unreadable human-input file " + filepath.Base(filepath.Dir(path)) + "/" + filepath.Base(path) + ": " + e.Error())
	}
	if e = privatestore.StrictDecode(raw, maxFactBytes, out); e != nil {
		return false, invalidState("malformed human-input file " + filepath.Base(filepath.Dir(path)) + "/" + filepath.Base(path))
	}
	return true, nil
}

func readQuestionRecord(s store, id string) (questionRecord, error) {
	raw, err := privatestore.PrivateRead(questionPath(s, id), maxFactBytes)
	return decodeQuestionRecord(s, id, raw, err)
}

func decodeQuestionRecord(s store, id string, raw []byte, err error) (questionRecord, error) {
	root := s.root()
	var r questionRecord
	found, e := decodeFact(questionPath(s, id), &r, raw, err)
	if e != nil && !questionGone(s, id) {
		return r, e
	}
	if !found {
		return r, fail(CodeNotFound, "no question "+id+" exists in this workspace")
	}
	ws, e := workspace.ObserveWorkspaceRoot(workspace.SystemDependencies().Files, root)
	if e != nil {
		return r, e
	}
	r.Source.OriginCWD, e = workspace.ExpandPath(root, r.Source.OriginCWD)
	if e != nil {
		return r, invalidState(e.Error())
	}
	draft := QuestionDraft{Kind: DraftKind, SchemaVersion: SchemaVersion, PublicationKey: r.PublicationKey, ProjectID: r.Scope.ProjectID, RepoID: r.Scope.RepoID, TaskID: r.Scope.TaskID, ActivityID: r.Scope.ActivityID, ActivityTitle: r.Scope.ActivityTitle, Provider: r.Source.Provider, SessionID: r.Source.SessionID, OriginCWD: r.Source.OriginCWD, Text: r.Text, Reason: r.Reason, AnswerKind: r.AnswerKind, Options: r.Options, Plans: r.Plans, BacklogItems: r.BacklogItems}
	if r.WorkspaceID != ws.ID || r.QuestionID != id || r.Scope.ProjectID != string(s.work.Project) || r.QuestionID != questionIDFor(r.DigestBasis, r.Scope.ProjectID, r.PublicationKey) || r.QuestionSHA256 != questionDigest(r) || r.RecordSHA256 != questionProof(r) || r.Source.Provenance != ProvenanceAgent || validateStored(draft) != nil {
		return r, invalidState("question " + id + " does not match its immutable identity or digest")
	}
	return r, nil
}

// view derives the current public question from its immutable facts. Reads
// take no lock and create nothing.
func view(s store, id string) (Question, error) {
	r, e := readQuestionRecord(s, id)
	if e != nil {
		return Question{}, e
	}
	return viewRecord(s, r)
}

func questionGone(s store, id string) bool {
	_, err := os.Lstat(questionPath(s, id))
	return os.IsNotExist(err)
}

func viewRecord(s store, r questionRecord) (Question, error) {
	q, err := readQuestionFacts(s, r)
	if questionGone(s, r.QuestionID) {
		return Question{}, fail(CodeNotFound, "no question "+r.QuestionID+" exists in this workspace")
	}
	return q, err
}

func readQuestionFacts(s store, r questionRecord) (Question, error) {
	root, id := s.root(), r.QuestionID
	q := Question{Kind: QuestionKind, SchemaVersion: SchemaVersion, Mode: Mode, Workspace: root, QuestionID: id, QuestionSHA256: r.QuestionSHA256, PublicationKey: r.PublicationKey, Scope: r.Scope, Source: r.Source, Text: r.Text, Reason: r.Reason, AnswerKind: r.AnswerKind, Options: r.Options, Plans: r.Plans, BacklogItems: r.BacklogItems, CreatedAtUTC: r.CreatedAtUTC, State: StateWaiting}
	if q.BacklogItems == nil {
		q.BacklogItems = []string{}
	}
	if q.Plans == nil {
		q.Plans = []string{}
	}
	timestamps := []string{r.CreatedAtUTC}
	var a answerRecord
	if found, e := readFact(answerPath(s, id), &a); e != nil {
		return q, e
	} else if found {
		req := a.Request
		if validateRequestContent(req) != nil || req.QuestionID != id || req.QuestionSHA256 != r.QuestionSHA256 || !sameScope(req.Scope, r.Scope) || a.RequestSHA256 != RequestSHA256(req) || a.EvidenceSHA256 != answerEvidence(r.WorkspaceID, r.QuestionSHA256, a.RequestSHA256) || validateAnswer(q, req.Answer) != nil {
			return q, invalidState("the recorded answer of " + id + " does not bind this question")
		}
		q.Answer = &Answer{RequestID: req.RequestID, RequestSHA256: a.RequestSHA256, AnswerKind: req.Answer.AnswerKind, OptionID: req.Answer.OptionID, Text: req.Answer.Text, RecordedAtUTC: a.RecordedAtUTC, QueuedItems: a.QueuedItems}
		if q.Answer.QueuedItems == nil {
			q.Answer.QueuedItems = []string{}
		}
		q.State = StateAnswered
		timestamps = append(timestamps, a.RecordedAtUTC)
	}
	var written queueRecord
	if found, e := readFact(queuePath(s, id), &written); e != nil {
		return q, e
	} else if found {
		if q.Answer == nil || len(q.Answer.QueuedItems) == 0 || written.RequestID != q.Answer.RequestID || written.RequestSHA256 != q.Answer.RequestSHA256 {
			return q, invalidState("the queue write of " + id + " does not match its recorded answer")
		}
		timestamps = append(timestamps, written.WrittenAtUTC)
	} else if q.Answer != nil {
		q.Answer.QueuePending = len(q.Answer.QueuedItems) != 0
	}
	var receipt Receipt
	if found, e := readFact(receiptPath(s, id), &receipt); e != nil {
		return q, e
	} else if found {
		if q.Answer == nil || receipt.RequestID != q.Answer.RequestID || receipt.RequestSHA256 != q.Answer.RequestSHA256 || receipt.Provenance != ProvenanceAgent {
			return q, invalidState("the receipt of " + id + " does not match its recorded answer")
		}
		q.Receipt, q.State = &receipt, StateReceived
		timestamps = append(timestamps, receipt.ReportedAtUTC)
	}
	var cont Continuation
	if found, e := readFact(continuationPath(s, id), &cont); e != nil {
		return q, e
	} else if found {
		if q.Answer == nil || cont.RequestID != q.Answer.RequestID || cont.RequestSHA256 != q.Answer.RequestSHA256 || cont.Provenance != ProvenanceAgent || !ValidReport(cont.Summary) {
			return q, invalidState("the continuation report of " + id + " does not match its recorded answer")
		}
		q.Continuation, q.State = &cont, StateContinued
		timestamps = append(timestamps, cont.ReportedAtUTC)
	}
	var w Withdrawal
	if found, e := readFact(withdrawalPath(s, id), &w); e != nil {
		return q, e
	} else if found {
		if q.Answer != nil || w.Provenance != ProvenanceAgent || !ValidReport(w.Reason) {
			return q, invalidState("question " + id + " is both answered and withdrawn or has an invalid withdrawal")
		}
		q.Withdrawal, q.State = &w, StateWithdrawn
		timestamps = append(timestamps, w.WithdrawnAtUTC)
	}
	var latest time.Time
	for i, stamp := range timestamps {
		at, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil {
			return q, invalidState("question " + id + " has an invalid timestamp")
		}
		if i == 0 || at.After(latest) {
			latest = at
		}
	}
	q.ChangedAtUTC = latest.UTC().Format(time.RFC3339Nano)
	q.NextAction = nextAction(q)
	return q, nil
}

const notTracked = " Progress of the whole assignment and any later human steps are not tracked here."

func nextAction(q Question) NextAction {
	switch q.State {
	case StateWaiting:
		if q.AnswerKind == AnswerText {
			return NextAction{ActorHuman, "Write one short text answer to this question."}
		}
		return NextAction{ActorHuman, "Choose one of the listed options."}
	case StateAnswered:
		return NextAction{ActorAgent, "The answer is recorded. The agent has not reported receiving it; an interrupted agent must be resumed before it can use the answer."}
	case StateReceived:
		return NextAction{ActorAgent, "The agent reported receiving the answer and has not yet reported using it."}
	case StateContinued:
		return NextAction{ActorNone, "The agent reported that it continued its work with this answer." + notTracked}
	default:
		return NextAction{ActorNone, "The agent withdrew this unanswered question." + notTracked}
	}
}

var inventoryName = regexp.MustCompile(`^hiq_[a-f0-9]{32}\.json$`)

// The same verified directory is used for enumeration and all question reads.
type questionInventory struct {
	store   store
	root    *os.Root
	entries []os.DirEntry
}

func (inv questionInventory) close() {
	if inv.root != nil {
		_ = inv.root.Close()
	}
}

func (inv questionInventory) record(id string) (questionRecord, error) {
	raw, err := privatestore.PrivateReadAt(inv.root, id+".json", maxFactBytes)
	return decodeQuestionRecord(inv.store, id, raw, err)
}

func (inv questionInventory) view(id string) (Question, error) {
	r, err := inv.record(id)
	if err != nil {
		return Question{}, err
	}
	return viewRecord(inv.store, r)
}

// Validate the whole inventory before a caller starts paginating it.
func (inv questionInventory) ids() ([]string, error) {
	ids := make([]string, 0, len(inv.entries))
	for _, entry := range inv.entries {
		if !isQuestionFile(entry) {
			return nil, invalidState("unexpected entry in the question inventory: " + entry.Name())
		}
		ids = append(ids, strings.TrimSuffix(entry.Name(), ".json"))
	}
	return ids, nil
}

func isQuestionFile(entry os.DirEntry) bool {
	return inventoryName.MatchString(entry.Name()) && entry.Type().IsRegular()
}

// ReadDir orders names. Incomplete publications are invisible to inventory readers.
func openQuestionInventory(s store) (questionInventory, error) {
	root, entries, err := openFactDir(s, "questions")
	return questionInventory{store: s, root: root, entries: entries}, err
}

func openFactDir(s store, kind string) (*os.Root, []os.DirEntry, error) {
	name := "the " + strings.TrimSuffix(kind, "s") + " inventory"
	dir := filepath.Join(s.dir(), kind)
	e := privatestore.PhysicalPath(dir)
	if os.IsNotExist(e) {
		return nil, nil, nil
	}
	if e != nil {
		return nil, nil, invalidState("unsafe " + strings.TrimPrefix(name, "the ") + ": " + e.Error())
	}
	before, e := os.Lstat(dir)
	if e != nil || !before.IsDir() || before.Mode().Perm()&0077 != 0 {
		return nil, nil, invalidState(name + " is not a private directory")
	}
	root, e := privatestore.OpenPhysicalDir(dir)
	if e != nil {
		return nil, nil, invalidState(name + " cannot be read")
	}
	info, e := root.Stat(".")
	if e != nil || !os.SameFile(before, info) || info.Mode().Perm()&0077 != 0 {
		_ = root.Close()
		return nil, nil, invalidState(name + " is not a private directory")
	}
	entries, e := fs.ReadDir(root.FS(), ".")
	if e != nil {
		_ = root.Close()
		return nil, nil, invalidState(name + " cannot be read")
	}
	entries = slices.DeleteFunc(entries, func(entry os.DirEntry) bool { return strings.HasPrefix(entry.Name(), ".publish-") })
	return root, entries, nil
}

var stateKinds = []string{"answers", "receipts", "continuations", "withdrawals", "queues"}

type factDirs map[string]map[string]os.DirEntry

func (inv questionInventory) factDirs() (factDirs, error) {
	dirs := factDirs{}
	for _, kind := range stateKinds {
		root, entries, err := openFactDir(inv.store, kind)
		if err != nil {
			return nil, err
		}
		if root != nil {
			_ = root.Close()
		}
		dirs[kind] = map[string]os.DirEntry{}
		for _, entry := range entries {
			if inventoryName.MatchString(entry.Name()) {
				dirs[kind][strings.TrimSuffix(entry.Name(), ".json")] = entry
			}
		}
	}
	return dirs, nil
}

func (dirs factDirs) has(kind, id string) bool {
	_, found := dirs[kind][id]
	return found
}

func (dirs factDirs) mayHaveState(id, state string) bool {
	answered, received, continued, withdrawn := dirs.has("answers", id), dirs.has("receipts", id), dirs.has("continuations", id), dirs.has("withdrawals", id)
	switch state {
	case StateWaiting:
		return !answered && !withdrawn
	case StateAnswered:
		return answered && !received && !continued
	case StateReceived:
		return received && !continued
	case StateContinued:
		return continued
	default:
		return withdrawn
	}
}

const factClockTolerance = time.Minute

func (inv questionInventory) mayHaveChangedSince(dirs factDirs, question os.DirEntry, since time.Time) bool {
	cutoff := since.Add(-factClockTolerance)
	if modifiedSince(question, cutoff) {
		return true
	}
	id := strings.TrimSuffix(question.Name(), ".json")
	for _, kind := range stateKinds {
		if entry, found := dirs[kind][id]; found && modifiedSince(entry, cutoff) {
			return true
		}
	}
	return false
}

func modifiedSince(entry os.DirEntry, cutoff time.Time) bool {
	info, err := entry.Info()
	return err != nil || !info.ModTime().Before(cutoff)
}

func (inv questionInventory) waitingIDs() ([]string, error) {
	ids, err := inv.ids()
	if err != nil {
		return nil, err
	}
	dirs, err := inv.factDirs()
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(ids, func(id string) bool { return !dirs.mayHaveState(id, StateWaiting) }), nil
}

// publish writes one immutable fact under the held store lock.
func (s store) publish(path string, v any) error {
	return storechange.After(s.dir(), privatestore.PrivateWriteOnce(path, canonical(v)))
}

// WithStoreLock runs fn under the store lock of work's questions; no question
// is created, answered or removed meanwhile.
func WithStoreLock(work workspace.ProjectWork, fn func() error) error {
	return withLock(store{work}, fn)
}

// withLock holds the store lock of s. The Project's work directory is made
// first, so a missing wrapper is never created.
func withLock(s store, fn func() error) error {
	if e := s.work.Create(); e != nil {
		return e
	}
	return privatestore.WithPrivateLock(s.dir(), fn)
}
