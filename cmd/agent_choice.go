package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/devdimensionlab/plybuild/internal/agentchoice"
	"github.com/devdimensionlab/plybuild/internal/agents/quota"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

func readQuotaPreference(stderr io.Writer, now time.Time) *quota.Preference {
	p, err := quota.ReadPreference(now)
	if err != nil {
		fmt.Fprintf(stderr, "warning: quota preference could not be read; none is applied: %v\n", err)
	}
	return p
}

// readAgentPolicyOrDefault keeps quota display, explicit Goal starts and
// agent starts usable when a local policy file is broken. choose still reads
// the policy strictly.
func readAgentPolicyOrDefault(stderr io.Writer) quota.Policy {
	policy, _, err := quota.ReadPolicy()
	if err != nil {
		fmt.Fprintf(stderr, "warning: agent policy could not be read; using default policy: %v\n", err)
		return quota.DefaultPolicy()
	}
	return policy
}

// errQuotaReadInterrupted ends a command that was interrupted while it read
// the quota.
var errQuotaReadInterrupted = errors.New("interrupted while reading quota")

// notifyQuotaSignals and stopQuotaSignals start and stop the delivery of
// SIGINT and SIGTERM while the quota is read; tests replace them.
var (
	notifyQuotaSignals = func(c chan<- os.Signal) { signal.Notify(c, os.Interrupt, syscall.SIGTERM) }
	stopQuotaSignals   = func(c chan<- os.Signal) { signal.Stop(c) }
)

// watchQuotaSignals gives a context that SIGINT or SIGTERM cancels, so the
// quota readers that use it stop and wait for their process groups. The
// caller ends the watch by calling interrupted once, which says whether a
// signal came; after that the signals end Ply as usual.
func watchQuotaSignals(ctx context.Context) (watched context.Context, interrupted func() bool) {
	watched, cancel := context.WithCancel(ctx)
	signals, quit, exited := make(chan os.Signal, 1), make(chan struct{}), make(chan struct{})
	received := false
	notifyQuotaSignals(signals)
	go func() {
		defer close(exited)
		select {
		case <-signals:
			received = true
			cancel()
		case <-quit:
		}
	}()
	// A signal the goroutine did not take before it ended stays in the
	// buffer, also one that arrives until stopQuotaSignals returns; after
	// that no signal reaches the channel.
	return watched, func() bool {
		defer cancel()
		close(quit)
		<-exited
		stopQuotaSignals(signals)
		select {
		case <-signals:
			received = true
		default:
		}
		return received
	}
}

// readAgentAssessment reads the quota and adds it to the history as ply agent
// does, so a reserve that an early reset used is not counted in the same
// call; refresh lets it start Claude Code to measure Claude's model limits
// whatever the last attempt (see readQuotaReports). With refresh, SIGINT or
// SIGTERM during the reads cancels them (see watchQuotaSignals) and gives
// errQuotaReadInterrupted.
func readAgentAssessment(ctx context.Context, stderr io.Writer, readers agentQuotaReaders, policy quota.Policy, refresh bool) (quota.Assessment, error) {
	interrupted, measure := func() bool { return false }, quota.ClaudeMeasureNever
	if refresh {
		measure = quota.ClaudeMeasureUnpaced
		ctx, interrupted = watchQuotaSignals(ctx)
	}
	codex, codexErr := readers.codex(ctx)
	claude, claudeErr := readers.claude()
	now := readers.now()
	recordAgentHistory(stderr, readers.record, codex, codexErr, now)
	recordAgentHistory(stderr, readers.record, claude, claudeErr, now)
	reports := readQuotaReports(ctx, stderr, readers, policy, now, measure)
	preference, reserves := readQuotaPreference(stderr, now), readQuotaReserves(stderr, now)
	if interrupted() {
		return quota.Assessment{}, errQuotaReadInterrupted
	}
	return quota.Assess(map[quota.Source]quota.Reading{
		quota.SourceCodex: {Snapshot: codex, Err: codexErr}, quota.SourceClaude: {Snapshot: claude, Err: claudeErr},
	}, reports, preference, reserves, policy, now), nil
}

// maxChoiceReason bounds the agent's one-line reason for a level.
const maxChoiceReason = 256

func validChoiceReason(reason string) error {
	if strings.TrimSpace(reason) == "" || strings.ContainsFunc(reason, unicode.IsControl) || utf8.RuneCountInString(reason) > maxChoiceReason {
		return fmt.Errorf("--reason must be one nonempty line of at most %d characters", maxChoiceReason)
	}
	return nil
}

func newAgentChooseCommand(readers agentQuotaReaders, ws workspace.Dependencies) *cobra.Command {
	var level, reason, author, model, format, project string
	c := &cobra.Command{
		Use: "choose", Short: "Choose an agent provider, model and effort from quota and policy", Args: cobra.NoArgs,
		Long: "The agent judges the task and gives a level with a one-line reason; Ply chooses the provider from quota and the model and effort from the policy (ply agent policy show).\n" +
			"--level light|standard|expert: the policy lists models per provider and level. The list is not a strict order: Ply picks the model with the most quota capacity per day among those that can be chosen, and the order decides only between equal ones.\n" +
			"--author-provider and --author-model together make the choice a review: Ply first seeks another provider's model at the level, then another model of the author's provider, then the same at each higher level in turn (light, standard, expert); reason names the fallback used. no_reviewer means no such model can be chosen.\n" +
			"A provider that is quota_skewed is not chosen without an author, but can review another provider's work until it is at min_remaining_percent; reason says so. A model reported used up is never chosen.\n" +
			"Ply measures Claude's model limits (such as Fable) by asking Claude Code (get_usage) and reuses one read for 10 minutes; a measured model's report replaces a reported one (ply quota report) for the same model. A failed measurement gives a warning and the reported ones count.\n" +
			"A provider whose CLI is not found is not chosen (provider_not_installed) and its quota does not count as unknown; an explicit start of it is not refused.\n" +
			"When a provider has less than the policy's conserve_below_percent left in its tightest shared window, Ply chooses its last eligible model of the level in policy order instead; reason says conserving and names the window.\n" +
			"The choice is logged (ply agent choose log) and choice_id is its id in the log, left out when it could not be logged; the text output gives it as choice_id <id> after the choice. Pass it as --choice to ply workflow goal-start or ply agent assignment, and to ply agent choose outcome when the work is done. The log keeps each provider's counted_reserve.\n" +
			"ply agent choose preview shows the choice at every level without logging, recording or measuring.",
		RunE: func(c *cobra.Command, _ []string) error {
			if !slices.Contains(quota.Levels, level) {
				return fmt.Errorf("--level must be %s", levelList())
			}
			if err := validChoiceReason(reason); err != nil {
				return err
			}
			if format != "text" && format != "json" {
				return fmt.Errorf("--format must be text or json")
			}
			if c.Flags().Changed("author-provider") != c.Flags().Changed("author-model") {
				return fmt.Errorf("a review requires both --author-provider and --author-model")
			}
			review := c.Flags().Changed("author-provider")
			if review && author != string(quota.SourceClaude) && author != string(quota.SourceCodex) {
				return fmt.Errorf("--author-provider must be claude or codex")
			}
			if review && strings.TrimSpace(model) == "" {
				return fmt.Errorf("--author-model must name the author's model")
			}
			policy, _, err := quota.ReadPolicy()
			if err != nil {
				return err
			}
			a, err := readAgentAssessment(c.Context(), c.ErrOrStderr(), readers, policy, true)
			if err != nil {
				return err
			}
			choice, choiceErr := quota.Choose(a, level, quota.Source(author), model)
			// A choice without a model is logged with its code.
			id := logAgentChoice(ws, project, readers.now(), c.ErrOrStderr(), agentchoice.Entry{Event: agentchoice.EventChoose, By: agentChoiceBy(""), Level: level, Reason: reason,
				Provider: string(choice.Provider), Model: choice.Model, Effort: choice.Effort, ChoiceReason: choice.Reason, Code: choice.Code, Quota: agentChoiceQuota(a)})
			if format == "json" {
				if err := writeAssignmentJSON(c.OutOrStdout(), struct {
					quota.AgentChoice
					ChoiceID string `json:"choice_id,omitempty"`
				}{choice, id}); err != nil {
					return err
				}
			} else {
				if choiceErr == nil {
					fmt.Fprintf(c.OutOrStdout(), "%s %s %s — %s\n", choice.Provider, choice.Model, choice.Effort, choice.Reason)
				}
				if id != "" {
					fmt.Fprintf(c.OutOrStdout(), "choice_id %s\n", id)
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
	c.Flags().StringVar(&level, "level", "", "level of the work: "+strings.Join(quota.Levels, ", "))
	c.Flags().StringVar(&reason, "reason", "", "the agent's reason for the level, one line (required)")
	c.Flags().StringVar(&author, "author-provider", "", "author's provider for a review: claude or codex (with --author-model)")
	c.Flags().StringVar(&model, "author-model", "", "author's model for a review (with --author-provider)")
	c.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	c.Flags().StringVar(&project, "project", "", "Project whose log gets the choice (default: the Project whose wrapper contains the current directory)")
	c.AddCommand(newAgentChooseLogCommand(ws), newAgentChooseOutcomeCommand(readers, ws), newAgentChoosePreviewCommand(readers))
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
	set.Flags().StringVar(&file, "file", "", "complete "+quota.PolicyKind+" JSON file")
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
