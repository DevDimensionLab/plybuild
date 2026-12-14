package quota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
)

const (
	// ClaudeModelLimitsMaxAge is how long one get_usage read is used by
	// the commands that choose or start an agent: the owner's choice D3 in
	// PLAN-383.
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
}

// claudeModelLimit is one model-scoped limit as Claude Code names it.
type claudeModelLimit struct {
	Label       string    `json:"label"`
	UsedPercent float64   `json:"used_percent"`
	ResetsAt    time.Time `json:"resets_at"`
}

// claudeModelLimits is one stored get_usage read. The file is internal to
// Ply and has no compatibility.
type claudeModelLimits struct {
	ReadAt time.Time          `json:"read_at"`
	Limits []claudeModelLimit `json:"limits"`
}

// ClaudeModelReports gives a measured Report for each Claude model of the
// policy that Claude Code's get_usage names in a model-scoped limit. A stored
// read younger than maxAge is used until each limit's reset; otherwise one
// read runs only when refresh is true. Without Claude Code there are no reports and no
// error. A failed read is not stored and gives no reports and an error. A
// read that cannot be stored gives its reports with an error that is
// ErrClaudeModelLimitsNotStored.
func ClaudeModelReports(ctx context.Context, opts ClaudeUsageOptions, policy Policy, now time.Time, refresh bool, maxAge time.Duration) ([]Report, error) {
	path := claudeModelLimitsPath()
	if stored, ok := readClaudeModelLimits(path); ok && !stored.ReadAt.After(now) && now.Sub(stored.ReadAt) < maxAge {
		return stored.reports(policy, now), nil
	}
	if !refresh {
		return nil, nil
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	limits, err := readClaudeUsage(ctx, opts, dir, now)
	if errors.Is(err, ErrCLINotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	read := claudeModelLimits{ReadAt: now, Limits: limits}
	data, err := json.Marshal(read)
	if err == nil {
		err = atomicfile.Replace(path, append(data, '\n'), 0o600)
	}
	if err != nil {
		return read.reports(policy, now), fmt.Errorf("%w: %v", ErrClaudeModelLimitsNotStored, err)
	}
	return read.reports(policy, now), nil
}

func claudeModelLimitsPath() string {
	return filepath.Join(filepath.Dir(reportsPath()), claudeModelLimitsFile)
}

// readClaudeModelLimits treats a file that cannot be read as missing.
func readClaudeModelLimits(path string) (claudeModelLimits, bool) {
	var stored claudeModelLimits
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &stored) != nil || stored.ReadAt.IsZero() {
		return claudeModelLimits{}, false
	}
	return stored, true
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
