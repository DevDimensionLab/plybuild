package machine

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/filelock"
)

// QueueKind is the kind of ply machine queue.
const QueueKind = "MachineQueue@1"

// QueueDir is the directory below $XDG_STATE_HOME. It holds one <sequence>.json
// per heavy job that runs or waits on this machine, and the lock of the queue.
//
// The process of a job holds an exclusive lock on its own file for as long as
// it lives, so a file that can be locked belongs to a dead process and is
// removed by whoever reads the queue next. The pid in the file is only shown.
// Files are created, probed, changed and removed under the lock of the queue,
// and written in place: a rename would leave the owner's lock on the old file.
const QueueDir = "ply/machine-queue"

const (
	RegularJobSlots     = 2
	ShortJobMaxEstimate = 5 * time.Minute

	queueLock      = ".lock"
	jobWaiting     = "waiting"
	jobRunning     = "running"
	shortSlotLabel = "short slot"
)

var jobKind = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// QueueJob is one heavy job as ply machine queue shows it. WaitedSeconds is the
// time from QueuedAt to StartedAt, or until now for a job that still waits.
type QueueJob struct {
	Kind            string  `json:"kind"`
	Agent           *string `json:"agent"`
	Cwd             *string `json:"cwd"`
	Repo            *string `json:"repo"`
	PID             int     `json:"pid"`
	EstimateSeconds *int64  `json:"estimate_seconds"`
	QueuedAt        string  `json:"queued_at"`
	StartedAt       *string `json:"started_at"`
	WaitedSeconds   int64   `json:"waited_seconds"`
	ShortSlot       bool    `json:"short_slot"`
}

// Queue is the heavy jobs of this machine: those that run, those that wait in
// the order they came, and the files of live jobs that cannot be read, each of
// which holds a place.
type Queue struct {
	Kind          string     `json:"kind"`
	SchemaVersion int        `json:"schema_version"`
	ObservedAt    string     `json:"observed_at"`
	MaxRunning    int        `json:"max_running"`
	Running       []QueueJob `json:"running"`
	Waiting       []QueueJob `json:"waiting"`
	Unreadable    []string   `json:"unreadable"`
}

// JobRequest is what a job tells the queue about itself. Agent is empty when
// only the process is known, and Cwd when the working directory is not. A job
// with a Repo runs alone among the jobs with that Repo, whatever their kind.
type JobRequest struct {
	Kind     string
	Agent    string
	Cwd      string
	Repo     string
	PID      int
	Estimate time.Duration
}

// jobFile is the content of a job's file.
type jobFile struct {
	State           string  `json:"state"`
	Kind            string  `json:"kind"`
	Agent           *string `json:"agent"`
	Cwd             *string `json:"cwd,omitempty"`
	Repo            *string `json:"repo,omitempty"`
	PID             int     `json:"pid"`
	EstimateSeconds *int64  `json:"estimate_seconds"`
	QueuedAt        string  `json:"queued_at"`
	StartedAt       *string `json:"started_at"`
	ShortSlot       bool    `json:"short_slot"`
}

// queueEntry is the file of a live job; job is nil when it cannot be read.
type queueEntry struct {
	seq  int
	name string
	job  *jobFile
}

// QueuePlace is a job's own entry in the queue. Its process holds it until
// Leave or until the process ends.
type QueuePlace struct {
	dir, path string
	seq       int
	own       *filelock.Lock
	job       jobFile
}

// QueueDirEnv moves the queue, so an isolated test has a queue of its own.
const QueueDirEnv = "PLY_MACHINE_QUEUE_DIR"

// DefaultQueueDir is the queue below the user account's home directory,
// whatever HOME and XDG_STATE_HOME say, or QueueDirEnv when set.
func DefaultQueueDir(getenv func(string) string, accountHome func() (string, error)) (string, error) {
	if dir := getenv(QueueDirEnv); dir != "" {
		if !filepath.IsAbs(dir) {
			return "", fmt.Errorf("%s must be an absolute path, not %q", QueueDirEnv, dir)
		}
		return dir, nil
	}
	home, err := accountHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state", filepath.FromSlash(QueueDir)), nil
}

// AccountHome is the home directory of the user account that runs Ply, read
// from the account and not from HOME.
func AccountHome() (string, error) {
	account, err := user.Current()
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(account.HomeDir) {
		return "", fmt.Errorf("the home directory of user %s is not an absolute path: %q", account.Username, account.HomeDir)
	}
	return account.HomeDir, nil
}

// ValidJobKind accepts a short identifier of lower-case letters, digits and hyphens.
func ValidJobKind(kind string) error {
	if !jobKind.MatchString(kind) {
		return fmt.Errorf("%s: --kind must be 1 to 32 lower-case letters, digits and hyphens, and not begin with a hyphen", codeInvalidArgs)
	}
	return nil
}

// ReadQueue shows the queue in dir at now and removes the files of dead jobs.
// A directory that does not exist is an empty queue and is not created.
func ReadQueue(dir string, now time.Time) (Queue, error) {
	if err := queueSupported(); err != nil {
		return Queue{}, err
	}
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return queueOf(nil, now), nil
	}
	var q Queue
	err := underQueueLock(dir, func() error {
		entries, err := liveEntries(dir, 0)
		q = queueOf(entries, now)
		return err
	})
	return q, err
}

// JoinQueue adds a job last in the queue of dir and starts it when the queue
// lets it; Started tells which. The queue returned includes the job.
func JoinQueue(dir string, r JobRequest, now time.Time) (*QueuePlace, Queue, error) {
	if err := ValidJobKind(r.Kind); err != nil {
		return nil, Queue{}, err
	}
	if err := queueSupported(); err != nil {
		return nil, Queue{}, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, Queue{}, err
	}
	p := &QueuePlace{dir: dir, job: jobFile{State: jobWaiting, Kind: r.Kind, PID: r.PID, QueuedAt: queueStamp(now)}}
	if r.Agent != "" {
		p.job.Agent = &r.Agent
	}
	if r.Cwd != "" {
		p.job.Cwd = &r.Cwd
	}
	if r.Repo != "" {
		p.job.Repo = &r.Repo
	}
	if r.Estimate > 0 {
		seconds := int64(r.Estimate / time.Second)
		if r.Estimate%time.Second > 0 {
			seconds++
		}
		p.job.EstimateSeconds = &seconds
	}
	var q Queue
	err := underQueueLock(dir, func() error {
		entries, err := liveEntries(dir, 0)
		if err != nil {
			return err
		}
		p.seq = 1
		if len(entries) > 0 {
			p.seq = entries[len(entries)-1].seq + 1
		}
		name := jobFileName(p.seq)
		p.path = filepath.Join(dir, name)
		if p.own, err = filelock.Acquire(p.path, filelock.Options{}); err != nil {
			return err
		}
		entries = append(entries, queueEntry{seq: p.seq, name: name, job: &p.job})
		job := p.job
		if next, short := nextJob(entries); next == p.seq {
			job = startedJob(job, now, short)
		}
		if err := p.write(job); err != nil {
			_ = os.Remove(p.path)
			_ = p.own.Release()
			return err
		}
		q = queueOf(entries, now)
		return nil
	})
	if err != nil {
		return nil, Queue{}, err
	}
	return p, q, nil
}

// Started reports whether the job has got its place to run.
func (p *QueuePlace) Started() bool { return p.job.State == jobRunning }

// TryStart reads the queue once and starts the job when the queue lets it.
func (p *QueuePlace) TryStart(now time.Time) (bool, error) {
	if p.Started() {
		return true, nil
	}
	err := underQueueLock(p.dir, func() error {
		entries, err := liveEntries(p.dir, p.seq)
		if err != nil {
			return err
		}
		own := sort.Search(len(entries), func(i int) bool { return entries[i].seq >= p.seq })
		if own == len(entries) || entries[own].seq != p.seq {
			return fmt.Errorf("%s: the queue entry %s of this job is gone", ReasonReadFailed, p.path)
		}
		entries[own].job = &p.job
		next, short := nextJob(entries)
		if next != p.seq {
			return nil
		}
		return p.write(startedJob(p.job, now, short))
	})
	return p.Started(), err
}

// Leave removes the job from the queue. If the queue cannot be locked, the
// entry is left for the next reader, which finds its owner gone.
func (p *QueuePlace) Leave() error {
	err := underQueueLock(p.dir, func() error { return os.Remove(p.path) })
	if releaseErr := p.own.Release(); releaseErr != nil && err == nil {
		err = releaseErr
	}
	return err
}

// write stores job in the place's file, in place so that the lock stays on it.
func (p *QueuePlace) write(job jobFile) error {
	b, err := json.Marshal(job)
	if err != nil {
		return err
	}
	if err := os.WriteFile(p.path, append(b, '\n'), 0o600); err != nil {
		return err
	}
	p.job = job
	return nil
}

func startedJob(job jobFile, now time.Time, short bool) jobFile {
	at := queueStamp(now)
	job.State, job.StartedAt, job.ShortSlot = jobRunning, &at, short
	return job
}

func jobFileName(seq int) string { return fmt.Sprintf("%06d.json", seq) }

type serialKey struct{ kind, repo string }

func (j *jobFile) serial() serialKey {
	if j.Repo != nil {
		return serialKey{repo: *j.Repo}
	}
	return serialKey{kind: j.Kind}
}

func nextJob(entries []queueEntry) (seq int, short bool) {
	regular, shortFree := 0, true
	taken := map[serialKey]bool{}
	for _, e := range entries {
		switch {
		case e.job == nil:
			regular++
		case e.job.State == jobRunning:
			if e.job.ShortSlot {
				shortFree = false
			} else {
				regular++
			}
			taken[e.job.serial()] = true
		}
	}
	regularFree := regular < RegularJobSlots
	shortFree = shortFree && regular == RegularJobSlots
	if !regularFree && !shortFree {
		return 0, false
	}
	for _, e := range entries {
		if e.job == nil || e.job.State != jobWaiting || taken[e.job.serial()] {
			continue
		}
		if regularFree {
			return e.seq, false
		}
		if estimate := e.job.EstimateSeconds; estimate != nil && *estimate > 0 && *estimate <= int64(ShortJobMaxEstimate/time.Second) {
			return e.seq, true
		}
		taken[e.job.serial()] = true
	}
	return 0, false
}

// liveEntries lists the files of the live jobs in dir in sequence order and
// removes those whose owner is dead. own is the caller's sequence, which it
// holds itself; 0 for none. Call it under the lock of the queue.
func liveEntries(dir string, own int) ([]queueEntry, error) {
	files, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var entries []queueEntry
	for _, f := range files {
		seq, err := strconv.Atoi(strings.TrimSuffix(f.Name(), ".json"))
		if err != nil || seq < 1 || f.Name() != jobFileName(seq) || !f.Type().IsRegular() {
			continue // not a job file
		}
		path := filepath.Join(dir, f.Name())
		if seq != own {
			probe, err := filelock.Acquire(path, filelock.Options{Nonblocking: true})
			if err == nil { // nobody holds it: the owner is dead
				removeErr := os.Remove(path)
				_ = probe.Release()
				if removeErr != nil {
					return nil, removeErr
				}
				continue
			}
			if !errors.Is(err, filelock.ErrBusy) {
				return nil, err
			}
		}
		entries = append(entries, queueEntry{seq: seq, name: f.Name(), job: readJob(path)})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].seq < entries[j].seq })
	return entries, nil
}

// readJob is the job in the file at path, or nil when it cannot be read.
func readJob(path string) *jobFile {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var job jobFile
	if json.Unmarshal(b, &job) != nil || (job.State != jobWaiting && job.State != jobRunning) || ValidJobKind(job.Kind) != nil {
		return nil
	}
	if _, err := time.Parse(time.RFC3339, job.QueuedAt); err != nil {
		return nil
	}
	if job.StartedAt != nil {
		if _, err := time.Parse(time.RFC3339, *job.StartedAt); err != nil {
			return nil
		}
	}
	if (job.State == jobRunning) != (job.StartedAt != nil) {
		return nil
	}
	return &job
}

// queueSupported refuses Windows, where a locked file cannot be read or
// written in place by others.
func queueSupported() error {
	if runtime.GOOS == "windows" {
		return errors.New("unsupported_os: the machine queue needs Unix file locks")
	}
	return nil
}

func underQueueLock(dir string, do func() error) error {
	lock, err := filelock.Acquire(filepath.Join(dir, queueLock), filelock.Options{})
	if err != nil {
		return err
	}
	err = do()
	if releaseErr := lock.Release(); releaseErr != nil && err == nil {
		err = releaseErr
	}
	return err
}

func queueOf(entries []queueEntry, now time.Time) Queue {
	q := Queue{Kind: QueueKind, SchemaVersion: 1, ObservedAt: queueStamp(now), MaxRunning: RegularJobSlots + 1,
		Running: []QueueJob{}, Waiting: []QueueJob{}, Unreadable: []string{}}
	for _, e := range entries {
		if e.job == nil {
			q.Unreadable = append(q.Unreadable, e.name)
			continue
		}
		job := QueueJob{Kind: e.job.Kind, Agent: e.job.Agent, Cwd: e.job.Cwd, Repo: e.job.Repo, PID: e.job.PID, EstimateSeconds: e.job.EstimateSeconds,
			QueuedAt: e.job.QueuedAt, StartedAt: e.job.StartedAt, ShortSlot: e.job.ShortSlot}
		until := now
		if job.StartedAt != nil {
			until, _ = time.Parse(time.RFC3339, *job.StartedAt)
		}
		queued, _ := time.Parse(time.RFC3339, job.QueuedAt)
		job.WaitedSeconds = max(0, int64(until.Sub(queued)/time.Second))
		if job.StartedAt != nil {
			q.Running = append(q.Running, job)
		} else {
			q.Waiting = append(q.Waiting, job)
		}
	}
	return q
}

func queueStamp(t time.Time) string { return t.UTC().Truncate(time.Second).Format(time.RFC3339) }

// Text is the queue as lines: the jobs that run, then those that wait in order.
func (q Queue) Text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Heavy jobs: %d of %d running, %d waiting", len(q.Running)+len(q.Unreadable), q.MaxRunning, len(q.Waiting))
	line := func(state string, j QueueJob, since string) {
		fmt.Fprintf(&b, "\n  %s  %s", state, j.who())
		if j.EstimateSeconds != nil {
			fmt.Fprintf(&b, "  estimate %s", time.Duration(*j.EstimateSeconds)*time.Second)
		}
		fmt.Fprintf(&b, "  since %s  waited %s", since, time.Duration(j.WaitedSeconds)*time.Second)
		if j.ShortSlot {
			fmt.Fprintf(&b, "  %s", shortSlotLabel)
		}
	}
	for _, j := range q.Running {
		line(jobRunning, j, *j.StartedAt)
	}
	for _, name := range q.Unreadable {
		fmt.Fprintf(&b, "\n  %s  unreadable job file %s", jobRunning, name)
	}
	for _, j := range q.Waiting {
		line(jobWaiting, j, j.QueuedAt)
	}
	return b.String()
}

func (j QueueJob) who() string {
	who := fmt.Sprintf("%s  pid %d", j.Kind, j.PID)
	if j.Agent != nil {
		who = fmt.Sprintf("%s  agent %s  pid %d", j.Kind, *j.Agent, j.PID)
	}
	if j.Repo != nil {
		who += "  repo " + *j.Repo
	}
	return who
}
