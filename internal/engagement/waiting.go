package engagement

import (
	"cmp"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentstatus"
	"github.com/devdimensionlab/plybuild/internal/loop"
)

type WaitKind string

const (
	WaitCard         WaitKind = "card"
	WaitDelegate     WaitKind = "delegate"
	WaitBackground   WaitKind = "background"
	WaitWorking      WaitKind = "working"
	WaitRound        WaitKind = "round"
	WaitRoundSkipped WaitKind = "round_skipped"
)

// Publication is a review package as ply publication list gives it; Agent is
// the publication's own field.
type Publication struct {
	Project string `json:"project"`
	Repo    string `json:"repo"`
	Agent   string `json:"agent"`
	Run     string `json:"run"`
}

// Card is a question of the Project that waits for an answer, asked by the
// agent named Agent or by the session Actor.
type Card struct {
	QuestionID, Agent, Actor, PublicationKey string
	Asked                                    time.Time
}

// WaitFacts are what Waiting reads: the agents of the Project as Merge gives
// them, the names of the planners with an item in work and the cards. The
// lookups are made only for the planners whose row needs them: the review
// package a card's publication key names (nil when none), whether Ply started
// a delegate for the Assignment a ref names, the title of a ref (nil when
// unknown), the wake jobs, and the latest run of one of them (nil without
// runs).
type WaitFacts struct {
	Now         time.Time
	Agents      []agentregister.Agent
	InWork      map[string]bool
	Cards       []Card
	Publication func(key string) (*Publication, error)
	Delegated   func(ref string) (bool, error)
	Title       func(ref string) (*string, error)
	Rounds      func() ([]loop.Job, error)
	LastRun     func(job string) (*loop.Run, error)
}

// Wait is what one planner without an item in work waits on, or works on.
type Wait struct {
	Agent       string
	Kind        WaitKind
	Since       *time.Time
	Ref         string
	Title       *string
	QuestionID  string
	Publication *Publication
	NextRunAt   *time.Time
	Reason      string
}

// Waiting gives one Wait per live planner, by name, that has no item in work
// and that Ply knows a status post or a wake job of. The first rule that
// holds decides: a card it asked waits (the oldest); an unexpired
// waiting_background post is delegate when Ply started a delegate for the
// Assignment its ref names and background otherwise; an unexpired working
// post is working; otherwise round_skipped when the latest run of its wake
// job was skipped and round when not. Of several wake jobs of a planner the
// enabled one with the earliest next run counts; a disabled one has no next
// run. A planner with several sessions is read from the one with the latest
// status post. A lookup that fails leaves out only what rests on it: a card
// then has no publication, a status post is background and working has no
// title, and a planner whose wake jobs or latest run cannot be read gets no
// row. The error joins the failures.
func Waiting(f WaitFacts) ([]Wait, error) {
	sessions := map[string]agentregister.Agent{}
	actors := map[string]string{}
	for _, agent := range f.Agents {
		if agent.Role != agentregister.RolePlanner {
			continue
		}
		actors[agent.Actor] = agent.Name
		if slices.Contains(agent.Deviations, agentregister.DeviationGone) || f.InWork[agent.Name] {
			continue
		}
		if previous, found := sessions[agent.Name]; !found || reportedAt(agent) > reportedAt(previous) {
			sessions[agent.Name] = agent
		}
	}
	cards := map[string]Card{}
	for _, card := range f.Cards {
		name := cmp.Or(card.Agent, actors[card.Actor])
		if previous, found := cards[name]; !found || card.Asked.Before(previous.Asked) {
			cards[name] = card
		}
	}
	r := &waitReading{facts: f}
	waits := []Wait{}
	for _, name := range slices.Sorted(maps.Keys(sessions)) {
		if wait, ok := r.waitOf(sessions[name], cards); ok {
			waits = append(waits, wait)
		}
	}
	return waits, errors.Join(r.failures...)
}

type waitReading struct {
	facts    WaitFacts
	jobs     []loop.Job
	jobsRead bool
	jobsOK   bool
	failures []error
}

func (r *waitReading) failed(err error) bool {
	if err != nil {
		r.failures = append(r.failures, err)
	}
	return err != nil
}

func (r *waitReading) waitOf(planner agentregister.Agent, cards map[string]Card) (Wait, bool) {
	f := r.facts
	wait := Wait{Agent: planner.Name}
	status := planner.Status
	active := status != nil && !status.Expired
	if card, found := cards[planner.Name]; found {
		wait.Kind, wait.Since, wait.QuestionID = WaitCard, &card.Asked, card.QuestionID
		if publication, err := f.Publication(card.PublicationKey); !r.failed(err) {
			wait.Publication = publication
		}
		return wait, true
	}
	if active && (status.State == agentstatus.StateWaitingBackground || status.State == agentstatus.StateWorking) {
		wait.Kind, wait.Since, wait.Ref = WaitBackground, parseTime(status.ReportedAt), status.Ref
		if status.State == agentstatus.StateWorking {
			wait.Kind = WaitWorking
			if title, err := f.Title(status.Ref); !r.failed(err) {
				wait.Title = title
			}
		} else if delegated, err := f.Delegated(status.Ref); !r.failed(err) && delegated {
			wait.Kind = WaitDelegate
		}
		return wait, true
	}
	if !r.readJobs() {
		return wait, false
	}
	job, hasRound := r.round(planner.Name)
	if status == nil && !hasRound {
		return wait, false
	}
	wait.Kind = WaitRound
	if status != nil {
		wait.Since = parseTime(status.ReportedAt)
		if status.Expired && (status.State == agentstatus.StateWorking || status.State == agentstatus.StateWaitingBackground) {
			wait.Since = parseTime(status.ExpiresAt)
		}
	}
	if !hasRound {
		return wait, true
	}
	last, err := f.LastRun(job.ID)
	if r.failed(err) {
		return wait, false
	}
	if next, ok := loop.NextRun(job, f.Now); ok && job.Enabled {
		wait.NextRunAt = &next
	}
	if last != nil && last.Status == loop.Skipped && last.Error != nil {
		wait.Kind, wait.Reason = WaitRoundSkipped, last.Error.Code
	}
	return wait, true
}

func (r *waitReading) readJobs() bool {
	if !r.jobsRead {
		r.jobsRead = true
		jobs, err := r.facts.Rounds()
		r.jobs, r.jobsOK = jobs, !r.failed(err)
	}
	return r.jobsOK
}

// round is the owner's enabled wake job with the earliest next run, or,
// without an enabled one, its first disabled wake job by ID.
func (r *waitReading) round(owner string) (loop.Job, bool) {
	type candidate struct {
		job  loop.Job
		next time.Time
	}
	var candidates []candidate
	for _, job := range r.jobs {
		if job.Type != loop.WakeJob || job.Owner != owner {
			continue
		}
		c := candidate{job: job}
		if next, ok := loop.NextRun(job, r.facts.Now); ok && job.Enabled {
			c.next = next
		}
		candidates = append(candidates, c)
	}
	if len(candidates) == 0 {
		return loop.Job{}, false
	}
	return slices.MinFunc(candidates, func(a, b candidate) int {
		return cmp.Or(
			cmp.Compare(rank(!a.job.Enabled), rank(!b.job.Enabled)),
			cmp.Compare(rank(a.next.IsZero()), rank(b.next.IsZero())),
			a.next.Compare(b.next),
			cmp.Compare(a.job.ID, b.job.ID),
		)
	}).job, true
}

func rank(last bool) int {
	if last {
		return 1
	}
	return 0
}

func reportedAt(agent agentregister.Agent) string {
	if agent.Status == nil {
		return ""
	}
	return agent.Status.ReportedAt
}

func parseTime(value string) *time.Time {
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return nil
	}
	return &t
}

func (w Wait) MarshalJSON() ([]byte, error) {
	type field struct {
		name  string
		value any
	}
	fields := []field{{"agent", w.Agent}, {"kind", w.Kind}, {"since", utc(w.Since)}}
	switch w.Kind {
	case WaitCard:
		fields = append(fields, field{"question_id", w.QuestionID}, field{"publication", w.Publication})
	case WaitDelegate, WaitBackground:
		fields = append(fields, field{"ref", w.Ref})
	case WaitWorking:
		fields = append(fields, field{"ref", w.Ref}, field{"title", w.Title})
	case WaitRound:
		fields = append(fields, field{"next_run_at", utc(w.NextRunAt)})
	case WaitRoundSkipped:
		fields = append(fields, field{"next_run_at", utc(w.NextRunAt)}, field{"reason", w.Reason})
	}
	out := []byte{'{'}
	for i, f := range fields {
		if i > 0 {
			out = append(out, ',')
		}
		name, _ := json.Marshal(f.name)
		value, err := json.Marshal(f.value)
		if err != nil {
			return nil, err
		}
		out = append(append(append(out, name...), ':'), value...)
	}
	return append(out, '}'), nil
}

func utc(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}
