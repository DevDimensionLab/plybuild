package quota

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
)

const (
	PolicyKind          = "PlyAgentPolicy@2"
	policySchemaVersion = 2
	// defaultConserveBelowPercent is the owner's choice of 2026-12-11
	// (PLAN-383 D1), also for a policy file without the field.
	defaultConserveBelowPercent = 25
)

// The levels of work an agent chooses for. The policy names models per
// provider under these keys; a policy file may also use other keys.
const (
	LevelLight    = "light"
	LevelStandard = "standard"
	LevelExpert   = "expert"
)

// Levels are the levels ply agent choose and an agent definition accept.
var Levels = []string{LevelLight, LevelStandard, LevelExpert}

// ModelChoice is one native model and effort. A level's list is ordered, but
// the order decides only between models of equal quota capacity.
type ModelChoice struct {
	Model  string `json:"model"`
	Effort string `json:"effort"`
}

type Policy struct {
	Kind                string  `json:"kind"`
	SchemaVersion       int     `json:"schema_version"`
	MinRemainingPercent float64 `json:"min_remaining_percent"`
	// ConserveBelowPercent: below this percent left in a provider's tightest
	// shared window, its last eligible model of the level is chosen.
	ConserveBelowPercent float64                             `json:"conserve_below_percent"`
	Providers            map[Source]map[string][]ModelChoice `json:"providers"`
	// ProviderOrder preserves the order of the policy object's provider keys.
	ProviderOrder []Source `json:"-"`
}

func DefaultPolicy() Policy {
	// The owner's table of 2026-12-10 (PLAN-372 D2), an untried estimate to
	// be corrected from the agent-choice log.
	p, err := parsePolicy([]byte(`{"kind":"PlyAgentPolicy@2","schema_version":2,"min_remaining_percent":1,"providers":{
 "claude":{"light":[{"model":"claude-sonnet-5-5","effort":"low"}],"standard":[{"model":"claude-opus-5-5","effort":"medium"}],"expert":[{"model":"claude-fable-5-2","effort":"high"},{"model":"claude-opus-5-5","effort":"high"}]},
 "codex":{"light":[{"model":"gpt-6.2-sol","effort":"low"}],"standard":[{"model":"gpt-6.2-sol","effort":"medium"}],"expert":[{"model":"gpt-6.2-astra","effort":"high"}]}}}`))
	if err != nil {
		panic(err)
	}
	return p
}

func parsePolicy(data []byte) (Policy, error) {
	var p Policy
	if err := json.Unmarshal(data, &p); err != nil {
		return p, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return p, err
	}
	if p.Kind != PolicyKind || p.SchemaVersion != policySchemaVersion {
		return p, fmt.Errorf("expected %s schema_version %d", PolicyKind, policySchemaVersion)
	}
	var threshold *float64
	if err := json.Unmarshal(fields["min_remaining_percent"], &threshold); err != nil || threshold == nil || !validPercent(*threshold) {
		return p, fmt.Errorf("min_remaining_percent must be between 0 and 100")
	}
	p.ConserveBelowPercent = defaultConserveBelowPercent
	if raw, ok := fields["conserve_below_percent"]; ok {
		var conserve *float64
		if err := json.Unmarshal(raw, &conserve); err != nil || conserve == nil || !validPercent(*conserve) {
			return p, fmt.Errorf("conserve_below_percent must be between 0 and 100")
		}
		p.ConserveBelowPercent = *conserve
	}
	if p.Providers == nil {
		return p, fmt.Errorf("providers must be an object")
	}
	decoder := json.NewDecoder(bytes.NewReader(fields["providers"]))
	if _, err := decoder.Token(); err != nil {
		return p, err
	}
	seen := map[Source]bool{}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return p, err
		}
		source := Source(token.(string))
		if seen[source] {
			return p, fmt.Errorf("duplicate provider %s", source)
		}
		seen[source] = true
		p.ProviderOrder = append(p.ProviderOrder, source)
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return p, err
		}
	}
	for source, levels := range p.Providers {
		if strings.TrimSpace(string(source)) == "" || levels == nil {
			return p, fmt.Errorf("provider must name an object of levels")
		}
		for name, models := range levels {
			if strings.TrimSpace(name) == "" || models == nil {
				return p, fmt.Errorf("level must name a model list")
			}
			for _, model := range models {
				if strings.TrimSpace(model.Model) == "" || strings.TrimSpace(model.Effort) == "" {
					return p, fmt.Errorf("each model needs model and effort")
				}
			}
		}
	}
	return p, nil
}

// MarshalJSON keeps provider priority intact when policy show is saved and set.
func (p Policy) MarshalJSON() ([]byte, error) {
	var providers bytes.Buffer
	providers.WriteByte('{')
	for i, source := range p.ProviderOrder {
		if i > 0 {
			providers.WriteByte(',')
		}
		key, _ := json.Marshal(source)
		value, err := json.Marshal(p.Providers[source])
		if err != nil {
			return nil, err
		}
		providers.Write(key)
		providers.WriteByte(':')
		providers.Write(value)
	}
	providers.WriteByte('}')
	return json.Marshal(struct {
		Kind                 string          `json:"kind"`
		SchemaVersion        int             `json:"schema_version"`
		MinRemainingPercent  float64         `json:"min_remaining_percent"`
		ConserveBelowPercent float64         `json:"conserve_below_percent"`
		Providers            json.RawMessage `json:"providers"`
	}{p.Kind, p.SchemaVersion, p.MinRemainingPercent, p.ConserveBelowPercent, providers.Bytes()})
}

func validPercent(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && value >= 0 && value <= 100
}

// PolicyStore keeps the selection policy below the supplied config root.
type PolicyStore string

func (store PolicyStore) path() string {
	return filepath.Join(string(store), "ply", "agent-policy.json")
}

func (store PolicyStore) Read() (Policy, string, error) {
	path := store.path()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return DefaultPolicy(), "default", nil
	}
	if err != nil {
		return Policy{}, "file", err
	}
	p, err := parsePolicy(data)
	if err != nil {
		return Policy{}, "file", fmt.Errorf("%s: %w; replace it with ply agent policy set or run ply agent policy reset", path, err)
	}
	return p, "file", nil
}

func (store PolicyStore) Write(data []byte) error {
	if _, err := parsePolicy(data); err != nil {
		return err
	}
	path := store.path()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return atomicfile.Replace(path, data, 0600)
}

func (store PolicyStore) Reset() error {
	err := os.Remove(store.path())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
