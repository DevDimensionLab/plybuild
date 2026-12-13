package cmd

import (
	"encoding/json"
	"fmt"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/privatestore"
	"github.com/spf13/cobra"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"
)

type agentWorkFactory func(string) (*agentwork.Service, error)

// systemAgentWork is the follow-up service of the workspace at root; it
// resolves agent_ref with the agent register of this machine.
func systemAgentWork(root string) (*agentwork.Service, error) {
	s, err := agentwork.System(root)
	if err != nil {
		return nil, err
	}
	s.Records = func() ([]agentregister.Record, []agentregister.InvalidFile, error) {
		state, err := plyStateDir()
		if err != nil {
			return nil, nil, err
		}
		return agentregister.Open(filepath.Join(state, "agents"), time.Now).List()
	}
	return s, nil
}

func agentWorkOutput(cmd *cobra.Command, format string, v any) error {
	if format == "json" || workflowStatusJSON(cmd) {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(v)
	}
	switch x := v.(type) {
	case agentwork.List:
		fmt.Fprintf(cmd.OutOrStdout(), "Follow-ups · read %s\n", x.ObservedAtUTC)
		for _, f := range x.Items {
			printFollowup(cmd, f)
		}
	case agentwork.Followup:
		printFollowup(cmd, x)
	}
	return nil
}
func printFollowup(cmd *cobra.Command, f agentwork.Followup) {
	fmt.Fprintf(cmd.OutOrStdout(), "%s · revision %d · generation %d · cycle %d · %s\n  %s: %s · check %s · transport %s (%s)\n", f.ID, f.Revision, f.Generation, f.Cycle, f.State, f.WaitKind, f.WaitRef, f.NextCheckAtUTC, f.Transport.State, f.Transport.Reason)
	if f.Recheck != nil {
		r := f.Recheck
		fmt.Fprintf(cmd.OutOrStdout(), "  Self-report cycle %d %s at %s: summary=%s; done=%s; next=%s; blocker=%s\n", r.Cycle, r.Outcome, r.RecordedAtUTC, r.Summary, r.Done, r.Next, r.Blocker)
	}
}
func agentWorkFormat(cmd *cobra.Command, format string) error {
	if format != "text" && format != "json" {
		return fmt.Errorf("agent_work_invalid_format")
	}
	if workflowStatusJSON(cmd) && cmd.Flags().Changed("format") && format == "text" {
		return fmt.Errorf("agent_work_json_format_conflict")
	}
	return nil
}
func readAgentWorkInput(path string, out any) error {
	f, e := os.Open(path)
	if e != nil {
		return fmt.Errorf("agent_work_input_unavailable")
	}
	defer func() { _ = f.Close() }()
	b, e := io.ReadAll(io.LimitReader(f, (16<<10)+1))
	if e != nil || len(b) > 16<<10 || !json.Valid(b) {
		return fmt.Errorf("agent_work_input_invalid")
	}
	if e := privatestore.StrictDecode(b, 16<<10, out); e != nil {
		return fmt.Errorf("agent_work_input_invalid")
	}

	return nil
}
func newFollowupCommand(factory agentWorkFactory) *cobra.Command {
	var root, format string
	c := &cobra.Command{Use: "followup", SilenceUsage: true, Short: "Register and dispatch durable fixed status-only follow-ups", PersistentPreRunE: func(*cobra.Command, []string) error { return nil }}
	c.PersistentFlags().StringVar(&root, "workspace", "", "physical Ply workspace root (default: discover)")
	c.PersistentFlags().StringVar(&format, "format", "text", "text or json")
	for _, op := range []string{"register", "show", "list", "request", "dispatch", "recheck", "cancel", "request-status"} {
		op := op
		var path, requestID, project, target string
		var due bool
		verb := &cobra.Command{Use: op, Short: "Status follow-up " + op, Args: func(_ *cobra.Command, args []string) error {
			want := 1
			if op == "register" || op == "list" {
				want = 0
			}
			if len(args) != want {
				return fmt.Errorf("followup_expected_%d_arguments", want)
			}
			return nil
		}, RunE: func(cmd *cobra.Command, args []string) error {
			if e := agentWorkFormat(cmd, format); e != nil {
				return e
			}
			s, e := factory(root)
			if e != nil {
				return e
			}
			var result any
			switch op {
			case "register":
				var d agentwork.Draft
				if e = readAgentWorkInput(path, &d); e == nil {
					result, e = s.Register(project, d)
				}
			case "list":
				list, err := s.List(due)
				if err != nil {
					return fmt.Errorf("ply.followups: %w", err)
				}
				if cmd.Flags().Changed("target") {
					list.Items = slices.DeleteFunc(list.Items, func(f agentwork.Followup) bool {
						return f.TargetRef != target
					})
				}
				result = list
			case "show":
				result, e = s.Show(args[0])
			case "request-status":
				result, e = s.RequestStatus(args[0], requestID)
			case "dispatch":
				result, e = s.Dispatch(args[0])
			default:
				var m agentwork.Mutation
				if e = readAgentWorkInput(path, &m); e == nil {
					result, e = s.Mutate(args[0], op, m)
				}
			}
			if e != nil {
				return e
			}
			return agentWorkOutput(cmd, format, result)
		}}
		if op == "list" {
			verb.Flags().BoolVar(&due, "due", false, "only waiting, due, unconsumed cycles")
			verb.Flags().StringVar(&target, "target", "", "only follow-ups with this agent_ref")
		}
		if op == "register" || op == "request" || op == "recheck" || op == "cancel" {
			verb.Flags().StringVar(&path, "file", "", "bounded JSON request file")
			_ = verb.MarkFlagRequired("file")
		}
		if op == "register" {
			verb.Flags().StringVar(&project, "project", "", "Project the follow-up belongs to")
			_ = verb.MarkFlagRequired("project")
		}
		if op == "request-status" {
			verb.Flags().StringVar(&requestID, "request-id", "", "exact stable mutation request ID")
			_ = verb.MarkFlagRequired("request-id")
		}
		c.AddCommand(verb)
	}
	return c
}
