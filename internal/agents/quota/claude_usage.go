package quota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/quotahistory"
)

// ClaudeMeasure says when ClaudeModelReports may start Claude Code.
type ClaudeMeasure int

const (
	// ClaudeMeasureNever uses only a stored read (ply agent list, ply agent
	// choose preview).
	ClaudeMeasureNever ClaudeMeasure = iota
	// ClaudeMeasurePaced measures when the stored read is too old, but not
	// within ClaudeModelLimitsMaxAge of the last attempt (ply agent, which
	// runs every minute: the owner's choice D1 in PLAN-395).
	ClaudeMeasurePaced
	// ClaudeMeasureUnpaced measures when the stored read is too old,
	// whatever the last attempt (the commands that choose or start an agent).
	ClaudeMeasureUnpaced
)

const (
	// ClaudeModelLimitsMaxAge is how long one get_usage read is used by
	// ply agent and the commands that choose or start an agent: the owner's
	// choice D3 in PLAN-383.
	ClaudeModelLimitsMaxAge = 10 * time.Minute
	// ClaudeModelLimitsAnyAge uses the stored read whatever its age, for
	// ply agent choose preview (PLAN-394).
	ClaudeModelLimitsAnyAge = time.Duration(math.MaxInt64)
	// DefaultClaudeUsageTimeout bounds the get_usage exchange (measured 0.5–1.6 s).
	DefaultClaudeUsageTimeout = 5 * time.Second
	claudeUsageRequestID      = "ply-get-usage"
	claudeUsageReporter       = "claude get_usage"
	claudeModelLimitsFile     = "claude-model-limits.json"
)

// ClaudeUsageOptions configures ClaudeModelReports. An explicit Executable is
// never replaced by another installation. Home "" uses $HOME for the default
// search dirs.
type ClaudeUsageOptions struct {
	Executable string
	Timeout    time.Duration
	Home       string
	Warnings   io.Writer
}

// claudeModelLimit is one model-scoped limit as Claude Code names it.
type claudeModelLimit struct {
	Label       string    `json:"label"`
	UsedPercent float64   `json:"used_percent"`
	ResetsAt    time.Time `json:"resets_at"`
}

// claudeModelLimits is the last successful get_usage read (ReadAt and
// Limits; none when ReadAt is zero) and the time of the last attempt to
// read, successful or not. The file is internal to Ply and has no
// compatibility.
type claudeModelLimits struct {
	AttemptedAt time.Time          `json:"attempted_at,omitzero"`
	ReadAt      time.Time          `json:"read_at,omitzero"`
	Limits      []claudeModelLimit `json:"limits,omitempty"`
}

// acquireClaudeModelLimitsLock takes the lock of the measurement; tests
// replace it to know when a call waits for the lock.
var acquireClaudeModelLimitsLock = func(path string) (*filelock.Lock, error) {
	return filelock.Acquire(path, filelock.Options{})
}

// ClaudeModelReports gives a measured Report for each Claude model of the
// policy that Claude Code's get_usage names in a model-scoped limit. A stored
// read younger than maxAge is used until each limit's reset; otherwise one
// read runs when measure allows it, under the lock file next to the store, so
// only one call measures at a time: a call that waited for the lock uses what
// was stored meanwhile. The attempt is stored before Claude Code starts, with
// the last read unchanged. Each limit of a new read is given to record (nil
// records nothing) as a point of the series quotahistory.ClaudeModelSeries
// plus its label in lower case; a label that gives no valid series gives no
// point.
//
// Without Claude Code there are no reports, no error and no stored attempt. A
// failed read is not stored and gives no reports and an error. A read that
// cannot be stored gives its reports with an error that is
// ErrClaudeModelLimitsNotStored. With ClaudeMeasurePaced an attempt that
// cannot be stored is an error and nothing is measured.
func (state State) ClaudeModelReports(ctx context.Context, opts ClaudeUsageOptions, policy Policy, now time.Time, measure ClaudeMeasure, maxAge time.Duration, record func(series string, p quotahistory.Point)) ([]Report, error) {
	path := state.claudeModelLimitsPath()
	seen := readClaudeModelLimits(path)
	if seen.readWithin(maxAge, now) {
		return seen.reports(policy, now), nil
	}
	if measure == ClaudeMeasureNever || measure == ClaudeMeasurePaced && seen.attemptedRecently(now) {
		return nil, nil
	}
	executable, err := claudeUsageExecutable(opts)
	if errors.Is(err, ErrCLINotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	lock, err := acquireClaudeModelLimitsLock(path + ".lock")
	if err != nil {
		return nil, err
	}
	defer func() {
		if releaseErr := lock.Release(); releaseErr != nil {
			warnings := opts.Warnings
			if warnings == nil {
				warnings = os.Stderr
			}
			fmt.Fprintf(warnings, "warning: could not release the Claude model limits lock: %s\n", releaseErr)
		}
	}()
	read, err := measureClaudeModelLimitsLocked(ctx, executable, opts.Timeout, path, seen, now, measure, maxAge, record)
	return read.reports(policy, now), err
}

// measureClaudeModelLimitsLocked is the part of ClaudeModelReports that runs
// under the lock, for a call that saw seen in the store before it had the
// lock. It gives the read to report: the stored one when another call stored
// it meanwhile, else a new one, and none when the call must not measure or
// the read failed.
func measureClaudeModelLimitsLocked(ctx context.Context, executable string, timeout time.Duration, path string, seen claudeModelLimits, now time.Time, measure ClaudeMeasure, maxAge time.Duration, record func(series string, p quotahistory.Point)) (claudeModelLimits, error) {
	// A call that held the lock meanwhile read its clock after this one, so
	// its times can be later than now: a time later than the one seen before
	// the lock is a recent one.
	stored := readClaudeModelLimits(path)
	if stored.readWithin(maxAge, now) || stored.ReadAt.After(seen.ReadAt) {
		return stored, nil
	}
	if measure == ClaudeMeasurePaced && (stored.attemptedRecently(now) || stored.AttemptedAt.After(seen.AttemptedAt)) {
		return claudeModelLimits{}, nil
	}
	if err := ctx.Err(); err != nil {
		return claudeModelLimits{}, fmt.Errorf("claude get_usage: %w", err)
	}
	stored.AttemptedAt = now
	if err := stored.write(path); err != nil && measure == ClaudeMeasurePaced {
		return claudeModelLimits{}, fmt.Errorf("claude get_usage attempt could not be stored: %w", err)
	}
	limits, err := readClaudeUsage(ctx, executable, timeout, filepath.Dir(path), now)
	if err != nil {
		return claudeModelLimits{}, err
	}
	read := claudeModelLimits{AttemptedAt: now, ReadAt: now, Limits: limits}
	err = read.write(path)
	if record != nil {
		for _, limit := range limits {
			if series := quotahistory.ClaudeModelSeries + strings.ToLower(limit.Label); quotahistory.ValidSeries(series) {
				record(series, quotahistory.Point{At: now, Used: limit.UsedPercent, ResetsAt: &limit.ResetsAt})
			}
		}
	}
	if err != nil {
		return read, fmt.Errorf("%w: %v", ErrClaudeModelLimitsNotStored, err)
	}
	return read, nil
}

func (state State) claudeModelLimitsPath() string {
	return state.path(claudeModelLimitsFile)
}

// readClaudeModelLimits treats a file that cannot be read as empty.
func readClaudeModelLimits(path string) claudeModelLimits {
	var stored claudeModelLimits
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &stored) != nil {
		return claudeModelLimits{}
	}
	return stored
}

func (l claudeModelLimits) write(path string) error {
	data, err := json.Marshal(l)
	if err != nil {
		return err
	}
	return atomicfile.Replace(path, append(data, '\n'), 0o600)
}

// readWithin says whether there is a read younger than maxAge at now.
func (l claudeModelLimits) readWithin(maxAge time.Duration, now time.Time) bool {
	return !l.ReadAt.IsZero() && !l.ReadAt.After(now) && now.Sub(l.ReadAt) < maxAge
}

// attemptedRecently says whether a read was attempted less than
// ClaudeModelLimitsMaxAge before now.
func (l claudeModelLimits) attemptedRecently(now time.Time) bool {
	return !l.AttemptedAt.IsZero() && !l.AttemptedAt.After(now) && now.Sub(l.AttemptedAt) < ClaudeModelLimitsMaxAge
}

// reports gives one report per policy model whose ID has a hyphen-separated
// part equal to a limit's label, ignoring case, for the limits that reset
// after now.
func (l claudeModelLimits) reports(policy Policy, now time.Time) []Report {
	models := claudePolicyModels(policy)
	var out []Report
	for _, limit := range l.Limits {
		if !limit.ResetsAt.After(now) {
			continue
		}
		remaining := math.Min(100, math.Max(0, 100-limit.UsedPercent))
		for _, model := range models {
			if modelHasPart(model, limit.Label) {
				out = append(out, Report{RemainingPercent: &remaining, Provider: SourceClaude, Model: model, ReportedAt: l.ReadAt, ResetsAt: limit.ResetsAt, Reporter: claudeUsageReporter, Measured: true})
			}
		}
	}
	return out
}

func claudePolicyModels(policy Policy) []string {
	seen := map[string]bool{}
	var models []string
	for _, choices := range policy.Providers[SourceClaude] {
		for _, c := range choices {
			if !seen[c.Model] {
				seen[c.Model] = true
				models = append(models, c.Model)
			}
		}
	}
	sort.Strings(models)
	return models
}

func modelHasPart(model, label string) bool {
	for _, part := range strings.Split(model, "-") {
		if strings.EqualFold(part, label) {
			return true
		}
	}
	return false
}

// decodeClaudeUsage reads the model-scoped limits of a successful get_usage
// response. A response that is not a JSON object is invalid; missing or
// unavailable rate limits and elements it cannot use give no limits.
func decodeClaudeUsage(raw json.RawMessage, now time.Time) ([]claudeModelLimit, error) {
	var response map[string]json.RawMessage
	if json.Unmarshal(raw, &response) != nil || response == nil {
		return nil, fmt.Errorf("%w: claude get_usage response", ErrInvalidResponse)
	}
	var usage struct {
		Available  *bool `json:"rate_limits_available"`
		RateLimits *struct {
			ModelScoped []json.RawMessage `json:"model_scoped"`
		} `json:"rate_limits"`
	}
	if json.Unmarshal(raw, &usage) != nil || (usage.Available != nil && !*usage.Available) || usage.RateLimits == nil {
		return []claudeModelLimit{}, nil
	}
	limits := []claudeModelLimit{}
	for _, raw := range usage.RateLimits.ModelScoped {
		var element map[string]json.RawMessage
		if json.Unmarshal(raw, &element) != nil {
			continue
		}
		var label, reset *string
		var used *float64
		if json.Unmarshal(element["display_name"], &label) != nil || json.Unmarshal(element["utilization"], &used) != nil || json.Unmarshal(element["resets_at"], &reset) != nil ||
			label == nil || used == nil || reset == nil {
			continue
		}
		resetsAt, err := time.Parse(time.RFC3339Nano, *reset)
		if err != nil || !resetsAt.After(now) {
			continue
		}
		limits = append(limits, claudeModelLimit{Label: *label, UsedPercent: *used, ResetsAt: resetsAt.UTC()})
	}
	return limits, nil
}
