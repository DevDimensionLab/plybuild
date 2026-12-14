package cmd

import (
	"fmt"
	"io"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/agents/quota"
	"github.com/spf13/cobra"
)

// agentChoicePreviewKind is the kind of ply agent choose preview.
const agentChoicePreviewKind = "PlyAgentChoicePreview@1"

// agentChoicePreviewLevel is what ply agent choose would choose at one level.
type agentChoicePreviewLevel struct {
	Provider quota.Source `json:"provider,omitempty"`
	Model    string       `json:"model,omitempty"`
	Effort   string       `json:"effort,omitempty"`
	Reason   string       `json:"reason"`
	Code     string       `json:"code,omitempty"`
}

type agentChoicePreview struct {
	Kind                    string                  `json:"kind"`
	SchemaVersion           int                     `json:"schema_version"`
	Light                   agentChoicePreviewLevel `json:"light"`
	Standard                agentChoicePreviewLevel `json:"standard"`
	Expert                  agentChoicePreviewLevel `json:"expert"`
	Reserves                []quota.Reserve         `json:"reserves"`
	ClaudeModelLimitsReadAt *string                 `json:"claude_model_limits_read_at"`
	quota.Assessment
}

// claudeModelLimitsReadAt is the read time of the latest measured Claude
// model limit among the providers' reports, or nil when none is measured.
func claudeModelLimitsReadAt(providers []quota.AssessedProvider) *string {
	var latest *string
	for _, p := range providers {
		for _, r := range p.Reports {
			if at := agentTime(r.ReportedAt); r.Measured && (latest == nil || at > *latest) {
				latest = &at
			}
		}
	}
	return latest
}

func newAgentChoosePreviewCommand(readers agentQuotaReaders) *cobra.Command {
	var format string
	c := &cobra.Command{
		Use: "preview", Short: "Show what ply agent choose would choose at each level now, without logging or recording", Args: cobra.NoArgs,
		Long: "Assess the quota as ply agent choose does and choose a provider, model and effort for light, standard and expert in one call, as choose without an author.\n" +
			"It writes nothing: no choice log, no quota history point, no reserve use and no measurement of Claude's model limits. It never starts Claude Code; Codex is read as in ply agent. Claude's model limits come from the latest stored measurement whatever its age, until each limit's reset; choose uses one only for 10 minutes and then measures again.\n" +
			"So the preview can differ from choose: an old model measurement, and an early reset that would now use a reserve (used at the next ply agent, choose or start).\n" +
			"JSON is kind " + agentChoicePreviewKind + " with light, standard and expert (provider, model, effort and reason, or code and reason when no model can be chosen, as choose), providers and preference as choose gives them (counted_reserve is the reserve capacity_per_day counts, null when none; rate_per_day is the capacity without a reserve), reserves (every stored unexpired reserve, as ply agent --json) and claude_model_limits_read_at (the read time of the measurement used, null when none is).\n" +
			"Text output is one line per level: <level> <provider> <model> <effort> — <reason>, or <level> <code> — <reason>.",
		RunE: func(c *cobra.Command, _ []string) error {
			if format != "text" && format != "json" {
				return fmt.Errorf("--format must be text or json")
			}
			policy, _, err := quota.ReadPolicy()
			if err != nil {
				return err
			}
			readers.record, readers.claudeModelsMaxAge = nil, quota.ClaudeModelLimitsAnyAge
			a, err := readAgentAssessment(c.Context(), c.ErrOrStderr(), readers, policy, false)
			if err != nil {
				return err
			}
			preview := agentChoicePreview{Kind: agentChoicePreviewKind, SchemaVersion: 1, Reserves: readQuotaReserves(io.Discard, readers.now()), ClaudeModelLimitsReadAt: claudeModelLimitsReadAt(a.Providers), Assessment: a}
			levels := map[string]*agentChoicePreviewLevel{quota.LevelLight: &preview.Light, quota.LevelStandard: &preview.Standard, quota.LevelExpert: &preview.Expert}
			var text strings.Builder
			for _, level := range quota.Levels {
				choice, _ := quota.Choose(a, level, "", "")
				*levels[level] = agentChoicePreviewLevel{Provider: choice.Provider, Model: choice.Model, Effort: choice.Effort, Reason: choice.Reason, Code: choice.Code}
				if choice.Code != "" {
					fmt.Fprintf(&text, "%s %s — %s\n", level, choice.Code, choice.Reason)
				} else {
					fmt.Fprintf(&text, "%s %s %s %s — %s\n", level, choice.Provider, choice.Model, choice.Effort, choice.Reason)
				}
			}
			if format == "json" {
				return writeAssignmentJSON(c.OutOrStdout(), preview)
			}
			_, err = io.WriteString(c.OutOrStdout(), text.String())
			return err
		},
	}
	c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	return c
}
