package cmd

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspaceview"
	"github.com/spf13/cobra"
)

const (
	projectRefreshKind         = "PlyProjectRefresh@1"
	projectRefreshWishMaxRunes = 2000
	// projectRefreshSender is who a refresh request is from: Ply itself,
	// whoever runs the command.
	projectRefreshSender = "ply:project-refresh"
)

// projectRefreshRef marks the refresh requests of project among its messages.
func projectRefreshRef(project workspace.ProjectID) string {
	return "project-refresh:" + string(project)
}

type projectRefreshError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// projectRefreshDelivery is the delivery of a request as the message has it.
type projectRefreshDelivery struct {
	Outcome string  `json:"outcome"`
	Reason  *string `json:"reason"`
	Retry   bool    `json:"retry"`
}

type projectRefreshRequest struct {
	Assignment  string                 `json:"assignment"`
	Created     bool                   `json:"created"`
	State       string                 `json:"state"`
	RequestedAt string                 `json:"requested_at"`
	TakenAt     *string                `json:"taken_at"`
	DoneAt      *string                `json:"done_at"`
	Delivery    projectRefreshDelivery `json:"delivery"`
}

type projectRefreshResult struct {
	Kind          string                         `json:"kind"`
	SchemaVersion int                            `json:"schema_version"`
	Project       workspace.ProjectID            `json:"project"`
	Owner         *string                        `json:"owner"`
	Check         *workspaceview.RepoCheckResult `json:"check"`
	Request       *projectRefreshRequest         `json:"request"`
	WishStored    *bool                          `json:"wish_stored,omitempty"`
	LastDoneAt    *string                        `json:"last_done_at"`
	LastReply     *string                        `json:"last_reply"`
	Error         *projectRefreshError           `json:"error"`
	checkError    error
}

// newWorkspaceProjectRefreshCommand reads, and with --request asks for, the
// refresh of the registration of a Project by its owner. check is the repo
// check of a Project. A request is delivered once; the owner is a defined
// agent, which a delivery never starts.
func newWorkspaceProjectRefreshCommand(d agentMessageDependencies, check func(string) (workspaceview.RepoCheckResult, error)) *cobra.Command {
	var request bool
	var format string
	var wish string
	command := &cobra.Command{Use: "refresh <project-id>", Short: "Ask the owner of a Project to bring its registration up to date",
		Long: "Show the owner of a Project, the result of 'ply workspace repo check' for it, the open request to the owner to refresh the registration, when the last request was done and the owner's reply to it (last_reply, read it with ply assignment show). " +
			"With --request, when no request to the owner is open, Ply stores one message to the owner, from " + projectRefreshSender + " with the ref project-refresh:<project>, naming the Project and the skill ply-project-setup, and delivers it once as 'ply agent message send' does; the command answers at once and starts no agent or job. " +
			"Use --wish with --request to include a wish of at most " + fmt.Sprint(projectRefreshWishMaxRunes) + " Unicode code points in the message, including line feeds. Other control characters return workspace_project_invalid_arguments. For a non-blank wish, wish_stored reports whether it was stored with a new request. " +
			"Looking for an open request and storing a new one hold the assignments lock together, so overlapping calls store one message, and only the call that stored it delivers it. A request is open until its message is done; a new one is given as it is when the command answers. An open request to an earlier owner stays with that agent. " +
			"Without an owner, or with one that is no agent defined in the Project, error has the code owner_missing or owner_unknown, nothing is sent and the command exits 0 when the assignments can be read. check has status findings when it reports deviations and is null when the check itself fails. An unknown Project or an unreadable assignment file exits 1 with the error on stderr and nothing on stdout. " +
			"state, delivery.outcome and delivery.reason are those of the message; readers accept values they do not know.",
		Example: "  ply workspace project refresh ply --format json\n  ply workspace project refresh ply --request --wish='Flytt boksen' --format json",
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) != 1 {
				return workspace.ProjectInvalidArguments("expected exactly one Project ID")
			}
			if err := validateProjectFormat(format); err != nil {
				return err
			}
			if strings.ContainsFunc(wish, func(r rune) bool {
				return r != '\n' && unicode.IsControl(r)
			}) {
				return workspace.ProjectInvalidArguments("--wish must not contain control characters other than line feed (LF)")
			}
			if strings.TrimSpace(wish) != "" {
				if !request {
					return workspace.ProjectInvalidArguments("--wish requires --request")
				}
				if utf8.RuneCountInString(wish) > projectRefreshWishMaxRunes {
					return workspace.ProjectInvalidArguments(fmt.Sprintf("--wish must be at most %d characters", projectRefreshWishMaxRunes))
				}
			}
			_, err := workspace.ParseProjectID(args[0])
			return err
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(wish) == "" {
				wish = ""
			}
			result, err := d.refreshProject(cmd, workspace.ProjectID(args[0]), request, wish, check)
			if err != nil {
				return err
			}
			if wish != "" {
				result.WishStored = new(result.Request != nil && result.Request.Created)
			}
			if format == "json" {
				raw, err := json.Marshal(result)
				if err != nil {
					return err
				}
				_, err = cmd.OutOrStdout().Write(append(raw, '\n'))
				return err
			}
			return writeProjectRefresh(cmd, result)
		}}
	command.Flags().BoolVar(&request, "request", false, "ask the owner to refresh the registration, unless a request is open")
	command.Flags().StringVar(&wish, "wish", "", "include a wish in the message to the owner (requires --request)")
	command.Flags().StringVar(&format, "format", "text", "output format (text or json)")
	setProjectFlagErrors(command)
	return command
}

func (d agentMessageDependencies) refreshProject(cmd *cobra.Command, id workspace.ProjectID, request bool, wish string, check func(string) (workspaceview.RepoCheckResult, error)) (projectRefreshResult, error) {
	out := projectRefreshResult{Kind: projectRefreshKind, SchemaVersion: 1, Project: id}
	project, err := resolveAssignmentProject(d.register.workspace, string(id))
	if err != nil {
		return out, err
	}
	_, defs, err := agentDefinitions(d.register.workspace)
	if err != nil {
		return out, err
	}
	defined, err := selectAgentProject(defs, string(id))
	if err != nil {
		return out, err
	}
	if checked, err := check(string(id)); err != nil {
		out.checkError = err
	} else {
		out.Check = &checked
	}
	var agents []string
	repo := ""
	for _, a := range defined.Agents {
		agents = append(agents, a.Name)
		if a.Name == defined.Owner {
			repo = a.Repo
		}
	}
	owner := defined.Owner
	switch {
	case owner == "":
		out.Error = &projectRefreshError{"owner_missing", fmt.Sprintf("Project %s has no owner; set one with %s", id, workspace.SetOwnerFix(id, agents))}
	case !slices.Contains(agents, owner):
		out.Error = &projectRefreshError{"owner_unknown", fmt.Sprintf("owner %s of Project %s is no agent defined in it; set another with %s", owner, id, workspace.SetOwnerFix(id, agents))}
	}
	if owner != "" {
		out.Owner = &owner
	}
	dir, err := project.Data().Assignments()
	if err != nil {
		return out, err
	}
	store := assignment.Open(dir)
	open, err := d.readRefreshRequests(store, dir, id, owner, &out)
	if err != nil || open || !request || out.Error != nil {
		return out, err
	}
	message := "Oppdater registreringen av Project " + string(id) + " etter skillen ply-project-setup, delen «Refresh the registration»."
	if wish != "" {
		message += "\n\nEierens ønske:\n" + wish
	}
	added, created, err := store.AddMessageUnlessOpen("Oppdater registreringen av Project "+string(id), message,
		[]string{repo}, owner, projectRefreshSender, projectRefreshRef(id))
	if err != nil {
		return out, err
	}
	if created {
		if _, err := d.deliverStoredMessage(cmd.ErrOrStderr(), project, added); err != nil {
			return out, err
		}
	}
	list, err := store.ListAll(assignment.Filter{Refs: []string{projectRefreshRef(id)}})
	if err != nil {
		return out, err
	}
	for _, item := range list.Items {
		if item.ID == added.ID {
			out.Request, err = refreshRequest(dir, item)
			if out.Request != nil {
				out.Request.Created = created
			}
			return out, err
		}
	}
	return out, fmt.Errorf("the request %s is stored in project %s but cannot be read", added.ID, id)
}

// readRefreshRequests gives out the open request to owner, when the last
// request was done and the reply to it, and reports whether a request is
// open.
func (d agentMessageDependencies) readRefreshRequests(store assignment.Store, dir string, id workspace.ProjectID, owner string, out *projectRefreshResult) (bool, error) {
	list, err := store.ListAll(assignment.Filter{From: projectRefreshSender, Refs: []string{projectRefreshRef(id)}})
	if err != nil {
		return false, err
	}
	if len(list.Invalid) != 0 {
		return false, fmt.Errorf("read assignments in %s: %s", id, list.Invalid[0].Error)
	}
	var lastDone time.Time
	lastDoneID := ""
	for _, item := range list.Items {
		if item.State == assignment.StateDone {
			at, err := time.Parse(time.RFC3339Nano, item.DoneAt)
			if err != nil {
				return false, fmt.Errorf("read done time of %s in %s: %w", item.ID, id, err)
			}
			if out.LastDoneAt == nil || at.After(lastDone) {
				lastDone, out.LastDoneAt, lastDoneID = at, &item.DoneAt, item.ID
			}
			continue
		}
		if item.To != owner || owner == "" {
			continue
		}
		if out.Request, err = refreshRequest(dir, item); err != nil {
			return false, err
		}
	}
	if lastDoneID != "" {
		replies, err := store.ListAll(assignment.Filter{To: projectRefreshSender, Refs: []string{lastDoneID}})
		if err != nil {
			return false, err
		}
		for _, reply := range replies.Items {
			out.LastReply = &reply.ID
		}
	}
	return out.Request != nil, nil
}

// refreshRequest is the request item as refresh gives it, with the delivery
// of its message.
func refreshRequest(dir string, item assignment.ViewItem) (*projectRefreshRequest, error) {
	status, err := agentmessage.StatusOf(dir, item)
	if err != nil {
		return nil, err
	}
	return &projectRefreshRequest{Assignment: item.ID, State: string(item.State), RequestedAt: item.CreatedAt,
		TakenAt: optionalString(item.TakenAt), DoneAt: optionalString(item.DoneAt),
		Delivery: projectRefreshDelivery{Outcome: status.Outcome, Reason: optionalString(status.Reason), Retry: status.Retry}}, nil
}

func optionalString(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

// writeProjectRefresh writes the owner, the check status and the request,
// one line each, and the error when there is one.
func writeProjectRefresh(cmd *cobra.Command, r projectRefreshResult) error {
	owner := "not set"
	if r.Owner != nil {
		owner = *r.Owner
	}
	check := "failed: " + fmt.Sprint(r.checkError)
	if r.Check != nil {
		check = r.Check.Status
	}
	request := "none"
	if r.Request != nil {
		request = r.Request.Assignment + " " + r.Request.State + ", delivery " + r.Request.Delivery.Outcome
		if r.Request.Delivery.Reason != nil {
			request += " (" + *r.Request.Delivery.Reason + ")"
		}
	}
	text := fmt.Sprintf("Owner: %s\nCheck: %s\nRequest: %s\n", owner, check, request)
	if r.Error != nil {
		text += "Error: " + r.Error.Message + "\n"
	}
	if r.WishStored != nil {
		text += fmt.Sprintf("Wish stored: %t\n", *r.WishStored)
	}
	_, err := fmt.Fprint(cmd.OutOrStdout(), text)
	return err
}
