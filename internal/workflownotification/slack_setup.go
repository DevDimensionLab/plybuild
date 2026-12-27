package workflownotification

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"

	"github.com/devdimensionlab/plybuild/internal/canonicaljson"
)

// Setup is what SetupSlack wrote or found already written.
type Setup struct {
	Kind          string `json:"kind"`
	SchemaVersion int    `json:"schema_version"`
	Route         string `json:"route"`
	StateRoot     string `json:"state_root"`
}

// SetupSlack makes the default route forward to Slack: it writes route.json
// and the private webhook file beside it and creates the route's state root.
// The webhook is PLY_SLACK_WEBHOOK_URL when set, otherwise an existing webhook
// file, otherwise hidden terminal input. Existing other content is refused
// before anything is written, and nothing is sent.
func SetupSlack(d Dependencies) (Setup, error) {
	home, err := notificationHome()
	if err != nil {
		return Setup{}, err
	}
	config, state := notificationConfigDir(home), notificationStateRoot(home)
	secret, present := d.LookupEnv(quotaAlertWebhook)
	if !present {
		raw, err := readCredentialFile(filepath.Join(config, "webhook"), 4096)
		switch {
		case err == nil:
			secret = string(raw)
		case !errors.Is(err, os.ErrNotExist):
			return Setup{}, setupConflict("webhook")
		case d.HiddenInput == nil:
			return Setup{}, terminalRequired()
		default:
			if secret, err = d.HiddenInput("Slack webhook (hidden): "); err != nil {
				return Setup{}, terminalRequired()
			}
		}
	}
	if !credential(secret) {
		return Setup{}, fail(2, "invalid_credential", "The webhook is not a Slack incoming webhook URL.")
	}
	// Sorted, compact JSON with one newline, as the retired bootstrap.py wrote
	// it: other bytes change the route's sha, and every stored notification
	// then gives route_changed.
	route, err := canonicaljson.Marshal(canonicaljson.Object{
		{Name: "channel_label", Value: defaultRouteName},
		{Name: "kind", Value: "ply.workflow.notification-route"},
		{Name: "name", Value: defaultRouteName},
		{Name: "schema_version", Value: int64(1)},
		{Name: "state_root", Value: state},
		{Name: "transport", Value: "slack_incoming_webhook"},
		{Name: "webhook_env", Value: quotaAlertWebhook},
	})
	if err != nil {
		return Setup{}, invalid()
	}
	route = append(route, '\n')
	if _, err := parseRoute(route, secret); err != nil {
		return Setup{}, err
	}
	files := []struct {
		leaf string
		data []byte
	}{{"webhook", []byte(secret)}, {"route.json", route}}
	for _, file := range files {
		// Both leaves are created 0600; an existing one must be exactly that.
		existing, err := readCredentialFile(filepath.Join(config, file.leaf), 16<<10)
		if err != nil && !errors.Is(err, os.ErrNotExist) || err == nil && !bytes.Equal(existing, file.data) {
			return Setup{}, setupConflict(file.leaf)
		}
	}
	stateDir, err := privateDirectory(state)
	if err != nil {
		return Setup{}, err
	}
	_ = stateDir.Close()
	configDir, err := privateDirectory(config)
	if err != nil {
		return Setup{}, err
	}
	defer func() { _ = configDir.Close() }() // The directory handle has no buffered writes.
	for _, file := range files {
		if err := createPrivateFile(configDir, file.leaf, file.data, setupConflict(file.leaf)); err != nil {
			return Setup{}, localError(err)
		}
	}
	return Setup{"ply.workflow.notification-setup", 1, filepath.Join(config, "route.json"), state}, nil
}

// privateDirectory opens path, creating it and its parents when missing.
func privateDirectory(path string) (*os.File, error) {
	parent, err := walkDirectory(filepath.Dir(path), true)
	if err != nil {
		return nil, localError(err)
	}
	_ = parent.Close()
	dir, err := stateDirectory(path, true)
	if err != nil {
		return nil, localError(err)
	}
	return dir, nil
}

func setupConflict(leaf string) error {
	return conflict("setup_conflict", "The existing "+leaf+" holds other content or is not a 0600 file of the current user without other links. Nothing was changed.")
}

func terminalRequired() error {
	return fail(2, "terminal_required", "Set PLY_SLACK_WEBHOOK_URL or run setup in a terminal. The webhook is never read from arguments or piped input.")
}
