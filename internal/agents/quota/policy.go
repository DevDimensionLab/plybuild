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

const PolicyKind = "PlyAgentPolicy@1"

// ModelChoice is one native model and effort, in the owner's priority order.
type ModelChoice struct {
	Model  string `json:"model"`
	Effort string `json:"effort"`
}

type Policy struct {
	Kind                string                              `json:"kind"`
	SchemaVersion       int                                 `json:"schema_version"`
	MinRemainingPercent float64                             `json:"min_remaining_percent"`
	Providers           map[Source]map[string][]ModelChoice `json:"providers"`
	// ProviderOrder preserves the order of the policy object's provider keys.
	ProviderOrder []Source `json:"-"`
}

func DefaultPolicy() Policy {
	p, err := parsePolicy([]byte(`{"kind":"PlyAgentPolicy@1","schema_version":1,"min_remaining_percent":1,"providers":{
 "claude":{"develop":[{"model":"claude-fable-5-2","effort":"medium"},{"model":"claude-opus-5-5","effort":"high"}],"expert":[{"model":"claude-fable-5-2","effort":"high"},{"model":"claude-opus-5-5","effort":"high"}],"review":[{"model":"claude-opus-5-5","effort":"high"},{"model":"claude-fable-5-2","effort":"high"}]},
 "codex":{"develop":[{"model":"gpt-6-astra","effort":"medium"}],"expert":[{"model":"gpt-6-astra","effort":"high"}],"review":[{"model":"gpt-6-astra","effort":"high"}]}}}`))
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
	if p.Kind != PolicyKind || p.SchemaVersion != 1 {
		return p, fmt.Errorf("expected %s schema_version 1", PolicyKind)
	}
	var threshold *float64
	if err := json.Unmarshal(fields["min_remaining_percent"], &threshold); err != nil || threshold == nil || !validPercent(*threshold) {
		return p, fmt.Errorf("min_remaining_percent must be between 0 and 100")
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
	for source, work := range p.Providers {
		if strings.TrimSpace(string(source)) == "" || work == nil {
			return p, fmt.Errorf("provider must name an object of work types")
		}
		for name, models := range work {
			if strings.TrimSpace(name) == "" || models == nil {
				return p, fmt.Errorf("work type must name a model list")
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
		Kind                string          `json:"kind"`
		SchemaVersion       int             `json:"schema_version"`
		MinRemainingPercent float64         `json:"min_remaining_percent"`
		Providers           json.RawMessage `json:"providers"`
	}{p.Kind, p.SchemaVersion, p.MinRemainingPercent, providers.Bytes()})
}

func validPercent(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && value >= 0 && value <= 100
}

func policyPath() string {
	root := os.Getenv("XDG_CONFIG_HOME")
	if root == "" {
		root = filepath.Join(homeDir(), ".config")
	}
	return filepath.Join(root, "ply", "agent-policy.json")
}

func ReadPolicy() (Policy, string, error) {
	path := policyPath()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return DefaultPolicy(), "default", nil
	}
	if err != nil {
		return Policy{}, "file", err
	}
	p, err := parsePolicy(data)
	if err != nil {
		return Policy{}, "file", fmt.Errorf("%s: %w", path, err)
	}
	return p, "file", nil
}

func WritePolicy(data []byte) error {
	if _, err := parsePolicy(data); err != nil {
		return err
	}
	path := policyPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return atomicfile.Replace(path, data, 0600)
}

func ResetPolicy() error {
	err := os.Remove(policyPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
