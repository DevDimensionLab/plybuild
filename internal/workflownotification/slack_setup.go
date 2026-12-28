package workflownotification

import (
	"errors"
	"os"
	"path/filepath"
)

const (
	dispatchFile          = "dispatch"
	dispatchEnabled       = "enabled"
	dispatchDisabled      = "disabled"
	dispatchMisconfigured = "misconfigured"
)

type Setup struct {
	Kind          string  `json:"kind"`
	SchemaVersion int     `json:"schema_version"`
	State         string  `json:"state"`
	Reason        *Reason `json:"reason,omitempty"`
}

func SetupSlack(d Dependencies, enable, disable bool) (Setup, error) {
	home, err := notificationHome()
	if err != nil {
		return Setup{}, err
	}
	config := notificationConfigDir(home)
	out := Setup{Kind: "ply.workflow.notification-setup", SchemaVersion: 1, State: dispatchDisabled}
	if !enable && !disable {
		secret, err := configuredWebhook(config)
		switch {
		case err != nil:
			out.State = dispatchMisconfigured
			out.Reason = &ErrorOutput(err).Reasons[0]
		case secret != "":
			out.State = dispatchEnabled
		}
		return out, nil
	}
	var secret string
	if enable {
		secret, err = setupWebhook(d, config)
		if err != nil {
			return Setup{}, err
		}
		out.State = dispatchEnabled
	}
	state, err := privateDirectory(notificationStateRoot(home))
	if err != nil {
		return Setup{}, err
	}
	defer func() { _ = state.Close() }()
	unlock, err := lockState(state)
	if err != nil {
		return Setup{}, localError(err)
	}
	defer unlock()
	dir, err := privateDirectory(config)
	if err != nil {
		return Setup{}, err
	}
	defer func() { _ = dir.Close() }()
	if enable {
		if err := createPrivateFile(dir, "webhook", []byte(secret), setupConflict("webhook")); err != nil {
			return Setup{}, localError(err)
		}
	}
	if err := writePrivateStateFile(dir, dispatchFile, []byte(out.State+"\n")); err != nil {
		return Setup{}, localError(err)
	}
	return out, nil
}

func configuredWebhook(config string) (string, error) {
	raw, err := readCredentialFile(filepath.Join(config, dispatchFile), 32)
	if errors.Is(err, os.ErrNotExist) || err == nil && string(raw) == dispatchDisabled+"\n" {
		return "", nil
	}
	if err != nil || string(raw) != dispatchEnabled+"\n" {
		return "", fail(2, "invalid_dispatch_setting", "The Slack dispatch setting could not be read. Use setup --disable or --enable to set it again.")
	}
	webhook, err := readCredentialFile(filepath.Join(config, "webhook"), 4096)
	if err != nil || !credential(string(webhook)) {
		return "", fail(2, "invalid_credential", "Slack dispatch needs a valid private webhook. Check ~/.config/ply/notifications/ply-log/webhook.")
	}
	return string(webhook), nil
}

func readWebhook(d Dependencies, config string) (string, error) {
	if d.LookupEnv != nil {
		if secret, present := d.LookupEnv(quotaAlertWebhook); present {
			return secret, nil
		}
	}
	raw, err := readCredentialFile(filepath.Join(config, "webhook"), 4096)
	return string(raw), err
}

func setupWebhook(d Dependencies, config string) (string, error) {
	secret, err := readWebhook(d, config)
	switch {
	case errors.Is(err, os.ErrNotExist):
		if d.HiddenInput == nil {
			return "", terminalRequired()
		}
		secret, err = d.HiddenInput("Slack webhook (hidden): ")
		if err != nil {
			return "", terminalRequired()
		}
	case err != nil:
		return "", setupConflict("webhook")
	}
	if !credential(secret) {
		return "", fail(2, "invalid_credential", "The webhook is not a Slack incoming webhook URL.")
	}
	raw, err := readCredentialFile(filepath.Join(config, "webhook"), 4096)
	if err != nil && !errors.Is(err, os.ErrNotExist) || err == nil && string(raw) != secret {
		return "", setupConflict("webhook")
	}
	return secret, nil
}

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
