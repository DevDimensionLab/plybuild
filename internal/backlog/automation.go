package backlog

import (
	"errors"
	"io/fs"
	"os"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Outcome is what an assessment concluded about an item. Stored strings are readable even when they are unknown to this version.
type Outcome string

const (
	OutcomeReady        Outcome = "ready"
	OutcomeOwnerChoice  Outcome = "owner_choice"
	OutcomeUnknownCause Outcome = "unknown_cause"
	OutcomeOtherOwner   Outcome = "other_owner"
	OutcomeClose        Outcome = "close"
)

// OutcomeValues lists the outcomes a new assessment can have.
const OutcomeValues = "ready, owner_choice, unknown_cause, other_owner, close"

// Validate accepts an outcome that can be given in a new assessment.
func (o Outcome) Validate() error {
	switch o {
	case OutcomeReady, OutcomeOwnerChoice, OutcomeUnknownCause, OutcomeOtherOwner, OutcomeClose:
		return nil
	}
	return invalidArguments("outcome must be one of " + OutcomeValues)
}

// Automation is whether to automate an item. It is derived from the outcome
// of the item's latest assessment and never stored.
type Automation string

const (
	AutomationYes Automation = "yes"
	AutomationNo  Automation = "no"
)

// Assessment is one entry in an item's assessment log: what the assessment
// concluded, why, and who assessed it. Job, Checked and Next are optional;
// Next says what a later assessment needs and is not given with outcome ready.
type Assessment struct {
	At      string  `json:"at"`
	Outcome Outcome `json:"outcome"`
	Why     string  `json:"why"`
	Agent   string  `json:"agent"`
	Job     string  `json:"job,omitempty"`
	Checked string  `json:"checked,omitempty"`
	Next    string  `json:"next,omitempty"`
}

// Automation is yes for the outcome ready and no for every other outcome.
func (a Assessment) Automation() Automation {
	if a.Outcome == OutcomeReady {
		return AutomationYes
	}
	return AutomationNo
}

const (
	maxWhyRunes  = 240
	maxNextRunes = 1000
)

var checkedCommit = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,99}@[0-9a-f]{7,64}$`)

// LatestAssessment is the last entry of the item's assessment log; false when the log is empty.
func (i Item) LatestAssessment() (Assessment, bool) {
	if len(i.Assessments) == 0 {
		return Assessment{}, false
	}
	return i.Assessments[len(i.Assessments)-1], true
}

// Assess appends assessment to the item's assessment log with the current
// time and returns the whole item. The log only grows: no entry is changed or
// removed. Why, Job and Next are stored without surrounding whitespace.
func (s Store) Assess(id string, assessment Assessment) (Item, error) {
	if err := s.checkDirectory(); err != nil {
		return Item{}, err
	}
	if !itemID.MatchString(id) {
		return Item{}, invalidArguments("invalid item id")
	}
	assessment, err := checkAssessment(assessment)
	if err != nil {
		return Item{}, err
	}
	if _, err := os.Stat(s.dir); errors.Is(err, fs.ErrNotExist) {
		return Item{}, notFound(id)
	}
	unlock, err := s.lock()
	if err != nil {
		return Item{}, err
	}
	defer unlock()
	item, err := s.read(id)
	if err != nil {
		return Item{}, err
	}
	assessment.At = s.now().UTC().Format(timestampStyle)
	item.Assessments = append(item.Assessments, assessment)
	return item, s.write(item)
}

func checkAssessment(a Assessment) (Assessment, error) {
	if a.At != "" {
		return a, invalidArguments("the assessment time is set by the store")
	}
	if err := a.Outcome.Validate(); err != nil {
		return a, err
	}
	a.Why, a.Job, a.Next = strings.TrimSpace(a.Why), strings.TrimSpace(a.Job), strings.TrimSpace(a.Next)
	if a.Why == "" || !utf8.ValidString(a.Why) || utf8.RuneCountInString(a.Why) > maxWhyRunes || strings.IndexFunc(a.Why, unicode.IsControl) >= 0 {
		return a, invalidArguments("why must be one non-empty line of at most 240 characters")
	}
	if err := validateRequiredAgent(a.Agent); err != nil {
		return a, err
	}
	if a.Job != "" && !validLabel(a.Job) {
		return a, invalidArguments("job must be one line of at most 100 characters")
	}
	if a.Checked != "" && !checkedCommit.MatchString(a.Checked) {
		return a, invalidArguments("checked must be <repo>@<commit> with 7 to 64 hexadecimal digits")
	}
	if a.Next != "" && a.Outcome == OutcomeReady {
		return a, invalidArguments("next is not given with outcome ready")
	}
	if !utf8.ValidString(a.Next) || utf8.RuneCountInString(a.Next) > maxNextRunes {
		return a, invalidArguments("next must be UTF-8 of at most 1000 characters")
	}
	return a, nil
}
