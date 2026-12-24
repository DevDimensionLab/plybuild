package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	notification "github.com/devdimensionlab/plybuild/internal/workflownotification"
	"github.com/spf13/cobra"
)

// NewWorkflowNotificationCommand is the production command graph with an internal
// effect boundary for native tests and the separate, network-free fixture driver.
func NewWorkflowNotificationCommand(d notification.Dependencies) *cobra.Command {
	parent := &cobra.Command{Use: "notification", Short: "Preview and deliver agent events", Long: "Store an agent_finished, agent_stopped, or feedback_required event in the local notification queue. Without --route, use ~/.config/ply/notifications/ply-log/route.json when present. Without that file, keep events locally under ~/.local/state/ply/agent-notifications/ply-log. A configured route forwards to its Slack channel. A v4 request binds an explicit codex/claude provider, physical origin/context root, IANA timezone and frozen local event time, without source documents. A native quota reserve alert uses ply as its origin. Public status is ready_for_review, ready_for_your_check, done, stopped or needs_answer, matched to the event; before_start is only valid for agent_stopped. Title/summary/action limits are 60/100/140 Unicode characters; the plain-text message has three lines and at most 480 characters. When present, the request's sender name starts the first line followed by HH:MM; otherwise the line uses local HH:MM:SS and provider, with v5 Herdr workspace and tab labels appended. A v5 request is v4 plus the proven Herdr workspace and tab display labels, at most 32 characters each. A v6 request is v4, optionally with the v5 Herdr labels, plus one owner-selected https app link; Slack blocks show the text as plain text with a separate Ply-built Åpne plyapp link. v4, v5 and v6 share the event identity. Requests v1-v3 of the removed delivery process are refused; their stored records are read as history and never sent again. Source, sender, event and channel are claims; transport acknowledgement does not attest product correctness or human QA. No automatic detection or retry occurs.", Example: "  ply workflow notification send --file ./agent-event.json --check\n  ply workflow notification show NOTIFICATION_ID", PersistentPreRunE: func(*cobra.Command, []string) error { return nil }}
	parent.Args = func(c *cobra.Command, a []string) error {
		if len(a) != 0 {
			return notificationUsage(c, "Expected a notification subcommand.")
		}
		return nil
	}
	parent.RunE = func(c *cobra.Command, a []string) error {
		if len(a) != 0 {
			return notificationUsage(c, "Expected a notification subcommand.")
		}
		return c.Help()
	}
	parent.SetFlagErrorFunc(func(c *cobra.Command, e error) error { return notificationUsage(c, "Invalid notification flags.") })
	var listRoute, since, listFormat string
	list := &cobra.Command{
		Use:   "list [--route FILE] [--since <RFC3339>]",
		Short: "List stored notifications newest first",
		Long:  "Read the route's notification store without credentials. Each item includes state and forwarding_state. Time is the first attempt's reserved_at, status is public.status, title is public.task_title, and summary is public.summary. --since selects times strictly after the given instant.",
		Args: func(c *cobra.Command, args []string) error {
			if len(args) != 0 || c.Flags().Changed("route") && listRoute == "" || (listFormat != "json" && listFormat != "text") {
				return notificationUsage(c, "Use text or json output and supply a file when specifying --route.")
			}
			return nil
		},
		RunE: func(c *cobra.Command, args []string) error {
			in := notification.Input{Operation: "list", Route: listRoute}
			if c.Flags().Changed("since") {
				var err error
				in.Since, err = time.Parse(time.RFC3339, since)
				if err != nil {
					return notificationUsage(c, "--since must be an RFC3339 timestamp.")
				}
			}
			out, err := notification.Execute(d, in)
			if renderErr := renderNotification(c, listFormat, out); renderErr != nil {
				return renderErr
			}
			return err
		},
	}
	list.Flags().StringVar(&listRoute, "route", "", "Explicit non-secret route JSON file")
	list.Flags().StringVar(&listFormat, "format", "text", "Output format: text or json")
	list.Flags().StringVar(&since, "since", "", "Only notifications first reserved after this RFC3339 timestamp")
	parent.AddCommand(list)
	for _, operation := range []string{"send", "show", "retry"} {
		operation := operation
		var file, route, format, confirm string
		var check, apply bool
		use := operation
		if operation != "send" {
			use += " ID"
		}
		short := map[string]string{"send": "Preview or send one agent-event notification", "show": "Read a preserved notification without credentials or writes", "retry": "Preview or explicitly retry proven non-delivery"}[operation]
		long := short + ". "
		switch operation {
		case "send":
			long += "Send records the registered session sender (name and actor), or null outside an agent session. Read-only preview is the default. --apply requires the exact --confirm digest from preview and stores the notification. If forwarding is configured, it performs at most one Slack POST after durable reservation. A stored notification succeeds even when Slack does not acknowledge it. Exact duplicate sends read the preserved result without another POST. Recheck that the event is current and the route is authorized before apply. Feedback requires a necessary answer; optional questions and internal corrections do not trigger notifications."
		case "show":
			long += "Show includes the stored sender and separates transport state from source freshness. Unknown is a successful readback, never permission to resend. No locks, credentials, recovery writes or Slack calls are used."
		case "retry":
			long += "A fresh preview and its new --confirm digest are required for a new attempt. Only rejected, not_sent, or rate_limited after its deadline can retry. Acknowledged or unknown delivery cannot retry. No automatic retries, sleeping or force exist. A request retains the original local event timestamp and offset even if timezone data changes. Records older than v4 are history and cannot retry. Recheck the event before apply; never change event identity or route to bypass unknown."
		}
		example := "  ply workflow notification " + operation + " ID --format json"
		if operation == "send" {
			example = "  ply workflow notification send --file ./agent-event.json --check --format json\n  ply workflow notification send --file ./agent-event.json --apply --confirm 'sha256:<confirmation-from-preview>' --format json"
		}
		if operation == "retry" {
			example = "  ply workflow notification retry ID --check --format json\n  ply workflow notification retry ID --apply --confirm 'sha256:<new-retry-confirmation>' --format json"
		}
		c := &cobra.Command{Use: use, Short: short, Long: long, Example: example}
		c.Args = func(c *cobra.Command, args []string) error {
			count := 1
			if operation == "send" {
				count = 0
			}
			if len(args) != count || operation == "send" && file == "" {
				return notificationUsage(c, "Provide the required request file or notification ID.")
			}
			if c.Flags().Changed("route") && route == "" {
				return notificationUsage(c, "--route requires a file.")
			}
			if format != "text" && format != "json" {
				return notificationUsage(c, "--format must be text or json.")
			}
			if operation != "show" && (c.Flags().Changed("check") && c.Flags().Changed("apply") || apply && confirm == "" || !apply && c.Flags().Changed("confirm")) {
				return notificationUsage(c, "--check and --apply are exclusive; --confirm is required only with --apply.")
			}
			if c.Flags().Changed("force") {
				return notificationUsage(c, "Force is not supported for notifications.")
			}
			return nil
		}
		c.RunE = func(c *cobra.Command, args []string) error {
			in := notification.Input{Operation: operation, File: file, Route: route, Confirm: confirm, Apply: apply}
			if len(args) > 0 {
				in.ID = args[0]
			}
			out, err := notification.Execute(d, in)
			if renderErr := renderNotification(c, format, out); renderErr != nil {
				return renderErr
			}
			return err
		}
		c.Flags().StringVar(&route, "route", "", "Explicit non-secret route JSON file")
		c.Flags().StringVar(&format, "format", "text", "Output format: text or json")
		if operation == "send" {
			c.Flags().StringVar(&file, "file", "", "Strict v4-v6 agent-event request JSON file")
		}
		if operation != "show" {
			c.Flags().BoolVar(&check, "check", false, "Read-only preview (the default)")
			c.Flags().BoolVar(&apply, "apply", false, "Apply one confirmed attempt or read an exact duplicate")
			c.Flags().StringVar(&confirm, "confirm", "", "Exact confirmation digest from the corresponding preview")
		}
		c.SetFlagErrorFunc(func(c *cobra.Command, e error) error { return notificationUsage(c, "Invalid notification flags.") })
		parent.AddCommand(c)
	}
	return parent
}
func notificationUsage(c *cobra.Command, message string) error {
	e := &notification.Error{Exit: 2, Code: "invalid_arguments", Message: message}
	format, _ := c.Flags().GetString("format")
	if format == "json" || notificationJSONRequested(os.Args[1:]) {
		_ = renderNotification(c, "json", notification.ErrorOutput(e))
	}
	return e
}
func renderNotification(c *cobra.Command, format string, value any) error {
	if format == "json" {
		enc := json.NewEncoder(c.OutOrStdout())
		enc.SetEscapeHTML(false)
		return enc.Encode(value)
	}
	switch v := value.(type) {
	case notification.Preview:
		channel := v.Route.ChannelVerification
		if v.Route.ChannelLabel != "" {
			channel = v.Route.ChannelLabel + "; channel identity " + channel
		}
		fmt.Fprintf(c.OutOrStdout(), "Route: %s (%s)\nSource: %s\nAllowed: %t\nState root: %s\nPayload: mrkdwn=false parse=none unfurl_links=false unfurl_media=false\n%s\n", v.Route.Name, channel, v.SourceKind, v.Allowed, v.StateRoot, v.Payload.Text)
		for _, effect := range v.Effects {
			fmt.Fprintln(c.OutOrStdout(), "Effect:", effect)
		}
		if len(v.Effects) == 0 {
			fmt.Fprintln(c.OutOrStdout(), "Effects: none (read-only)")
		}
		if v.ExistingState != nil {
			fmt.Fprintln(c.OutOrStdout(), "Existing transport state:", *v.ExistingState)
		}
		if v.Confirmation != nil {
			fmt.Fprintln(c.OutOrStdout(), "Confirmation:", *v.Confirmation)
		}
		for _, reason := range v.Reasons {
			fmt.Fprintln(c.OutOrStdout(), reason.Message)
		}
	case notification.ListResult:
		for _, item := range v.Items {
			sender := "-"
			if item.Sender != nil {
				sender = item.Sender.Name
			}
			summary := "-"
			if item.Summary != nil {
				summary = *item.Summary
			}
			if _, err := fmt.Fprintln(c.OutOrStdout(), item.ID, item.Time.Format(time.RFC3339Nano), sender, item.Status, item.Title, summary, item.State, item.ForwardingState); err != nil {
				return err
			}
		}
	case notification.Result:
		if v.Sender != nil {
			fmt.Fprintln(c.OutOrStdout(), "Sender:", v.Sender.Name, v.Sender.Actor)
		} else {
			fmt.Fprintln(c.OutOrStdout(), "Sender: -")
		}
		summary := "-"
		if v.Summary != nil {
			summary = *v.Summary
		}
		fmt.Fprintf(c.OutOrStdout(), "Notification: %s\nState: %s\nForwarding: %s\nSource freshness: %s\nPersistence: %s\nKnowledge: reported; not controlled; human QA is not attested.\nSummary: %s\nNext: %s\n", v.ID, v.State, v.Forwarding.State, v.Freshness, v.Persistence, summary, v.NextAction)
		for _, reason := range v.Reasons {
			fmt.Fprintln(c.OutOrStdout(), reason.Message)
		}
	case notification.ErrorResult:
		for _, reason := range v.Reasons {
			fmt.Fprintln(c.OutOrStdout(), reason.Message)
		}
	}
	return nil
}

// Cobra stops flag parsing at the first invalid flag. At the executable boundary
// retain the caller's JSON error choice even when --format follows that flag.
func notificationJSONRequested(args []string) bool {
	format := ""
	for i, a := range args {
		if a == "--" {
			break
		}
		if a == "--format" && i+1 < len(args) {
			format = args[i+1]
		}
		if strings.HasPrefix(a, "--format=") {
			format = strings.TrimPrefix(a, "--format=")
		}
	}
	return format == "json"
}

func notificationSender() (*notification.Sender, error) {
	provider, session, err := optionalAgentSession()
	if err != nil || session == "" {
		return nil, err
	}
	records, err := systemAgentMessageDependencies().records()
	if err != nil {
		return nil, err
	}
	sender, err := requesterForSession(records, provider+":"+session)
	if err != nil {
		return nil, err
	}
	return &notification.Sender{Name: sender.name, Actor: sender.actor}, nil
}
