package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agents/quota"
	"github.com/spf13/cobra"
)

func readQuotaPreference(stderr io.Writer, now time.Time) *quota.Preference {
	p, err := quota.ReadPreference(now)
	if err != nil {
		fmt.Fprintf(stderr, "warning: quota preference could not be read; none is applied: %v\n", err)
	}
	return p
}

// readAgentPolicyOrDefault keeps quota display and explicit Goal starts usable
// when a local policy file is broken. Selection still reads policy strictly.
func readAgentPolicyOrDefault(stderr io.Writer) quota.Policy {
	policy, _, err := quota.ReadPolicy()
	if err != nil {
		fmt.Fprintf(stderr, "warning: agent policy could not be read; using default policy: %v\n", err)
		return quota.DefaultPolicy()
	}
	return policy
}

func readAgentAssessment(ctx context.Context, stderr io.Writer, readers agentQuotaReaders, policy quota.Policy) quota.Assessment {
	codex, codexErr := readers.codex(ctx)
	claude, claudeErr := readers.claude()
	now := readers.now()
	return quota.Assess(map[quota.Source]quota.Reading{
		quota.SourceCodex: {Snapshot: codex, Err: codexErr}, quota.SourceClaude: {Snapshot: claude, Err: claudeErr},
	}, readQuotaReports(stderr, now), readQuotaPreference(stderr, now), readQuotaReserves(stderr, now), policy, now)
}

func newAgentChooseCommand(readers agentQuotaReaders) *cobra.Command {
	var work, author, model, format string
	c := &cobra.Command{
		Use: "choose", Short: "Choose an agent provider, model and effort from quota and policy", Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			if work != "develop" && work != "review" && work != "expert" {
				return fmt.Errorf("--work must be develop, review or expert")
			}
			if format != "text" && format != "json" {
				return fmt.Errorf("--format must be text or json")
			}
			if work == "review" && (strings.TrimSpace(author) == "" || strings.TrimSpace(model) == "") {
				return fmt.Errorf("review requires --author-provider and --author-model")
			}
			if c.Flags().Changed("author-provider") && author != string(quota.SourceClaude) && author != string(quota.SourceCodex) {
				return fmt.Errorf("--author-provider must be claude or codex")
			}
			policy, _, err := quota.ReadPolicy()
			if err != nil {
				return err
			}
			a := readAgentAssessment(c.Context(), c.ErrOrStderr(), readers, policy)
			choice, choiceErr := quota.Choose(a, work, quota.Source(author), model)
			if format == "json" {
				if err := writeAssignmentJSON(c.OutOrStdout(), choice); err != nil {
					return err
				}
			} else {
				if choiceErr == nil {
					fmt.Fprintf(c.OutOrStdout(), "%s %s %s — %s\n", choice.Provider, choice.Model, choice.Effort, choice.Reason)
				}
				for _, p := range a.Providers {
					fmt.Fprintln(c.OutOrStdout(), goalQuotaProviderText(p.GuardProvider))
					for _, m := range p.Models {
						if !m.Selectable {
							fmt.Fprintf(c.OutOrStdout(), "  %s: %s\n", m.Model, m.Code)
						}
					}
				}
			}
			return choiceErr
		},
	}
	c.Flags().StringVar(&work, "work", "", "work type: develop, review or expert")
	c.Flags().StringVar(&author, "author-provider", "", "author's provider: claude or codex (required for review)")
	c.Flags().StringVar(&model, "author-model", "", "author's model (required for review)")
	c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	return c
}

func newAgentPolicyCommand() *cobra.Command {
	c := &cobra.Command{Use: "policy", Short: "Show or replace the agent selection policy", Args: cobra.NoArgs}
	var format, file string
	show := &cobra.Command{Use: "show", Short: "Show the effective policy and whether it replaces the default", Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		if format != "text" && format != "json" {
			return fmt.Errorf("--format must be text or json")
		}
		p, source, err := quota.ReadPolicy()
		if err != nil {
			return err
		}
		if format == "json" {
			return writeAssignmentJSON(c.OutOrStdout(), struct {
				Source          string       `json:"source"`
				ReplacesDefault bool         `json:"replaces_default"`
				Policy          quota.Policy `json:"policy"`
			}{source, source == "file", p})
		}
		if source == "file" {
			fmt.Fprintln(c.OutOrStdout(), "source: file (replaces the entire default policy)")
		} else {
			fmt.Fprintln(c.OutOrStdout(), "source: default")
		}
		return writeAssignmentJSON(c.OutOrStdout(), p)
	}}
	show.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	set := &cobra.Command{Use: "set", Short: "Validate and save a complete replacement policy", Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		if file == "" {
			return fmt.Errorf("--file is required")
		}
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		if err := quota.WritePolicy(data); err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		fmt.Fprintln(c.OutOrStdout(), "Agent policy saved; replaces the entire default policy")
		return nil
	}}
	set.Flags().StringVar(&file, "file", "", "complete PlyAgentPolicy@1 JSON file")
	reset := &cobra.Command{Use: "reset", Short: "Remove the policy file and use the bundled default", Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
		if err := quota.ResetPolicy(); err != nil {
			return err
		}
		fmt.Fprintln(c.OutOrStdout(), "Agent policy reset to default")
		return nil
	}}
	c.AddCommand(show, set, reset)
	return c
}
