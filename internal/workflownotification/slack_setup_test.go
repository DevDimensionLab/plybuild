package workflownotification

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

type setupFixture struct {
	config, state string
	deps          Dependencies
}

func newSetupFixture(t *testing.T) *setupFixture {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	f := &setupFixture{
		config: filepath.Join(home, ".config", "ply", "notifications", "ply-log"),
		state:  filepath.Join(home, ".local", "state", "ply", "agent-notifications", "ply-log"),
		deps:   Dependencies{LookupEnv: func(string) (string, bool) { return syntheticSecret, true }},
	}
	f.deps.HiddenInput = noPrompt(t)
	return f
}

func noPrompt(t *testing.T) func(string) (string, error) {
	return func(string) (string, error) {
		t.Error("setup asked for the webhook")
		return "", errors.New("no prompt")
	}
}

func (f *setupFixture) files(t *testing.T) map[string]string {
	t.Helper()
	found := map[string]string{}
	for _, leaf := range []string{"route.json", "webhook"} {
		raw, err := os.ReadFile(filepath.Join(f.config, leaf))
		if err == nil {
			found[leaf] = string(raw)
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	return found
}

func TestSlackSetupWritesTheRouteAndPrivateWebhook(t *testing.T) {
	f := newSetupFixture(t)
	out, err := SetupSlack(f.deps)
	route := filepath.Join(f.config, "route.json")
	if want := (Setup{"ply.workflow.notification-setup", 1, route, f.state}); err != nil || out != want {
		t.Fatalf("setup: %+v, %v", out, err)
	}
	// Recorded from bootstrap.py: sorted, compact JSON with one newline. Other
	// bytes change the route's sha, and stored notifications give route_changed.
	want := `{"channel_label":"ply-log","kind":"ply.workflow.notification-route","name":"ply-log","schema_version":1,"state_root":"` + f.state +
		`","transport":"slack_incoming_webhook","webhook_env":"PLY_SLACK_WEBHOOK_URL"}` + "\n"
	if files := f.files(t); files["route.json"] != want || files["webhook"] != syntheticSecret {
		t.Fatalf("files: %q", files)
	}
	for path, mode := range map[string]os.FileMode{route: 0600, filepath.Join(f.config, "webhook"): 0600, f.config: 0700, f.state: 0700} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != mode {
			t.Fatalf("%s: %v, %v", path, info, err)
		}
	}
	entries, err := os.ReadDir(f.state)
	if err != nil || len(entries) != 0 {
		t.Fatalf("setup stored or sent something: %v, %v", entries, err)
	}
	// The written route is the default route, and a second setup changes nothing.
	if resolved, err := resolveRoute(f.deps, ""); err != nil || resolved.sha != Digest([]byte(want)) || resolved.StateRoot != f.state {
		t.Fatalf("default route: %+v, %v", resolved, err)
	}
	if again, err := SetupSlack(f.deps); err != nil || again != out || f.files(t)["route.json"] != want {
		t.Fatalf("second setup: %+v, %v", again, err)
	}
}

func TestSlackSetupTakesTheWebhookFromEnvironmentThenFileThenHiddenInput(t *testing.T) {
	const fileSecret = "https://hooks.slack.com/services/TFILE/BFILE/fileOnly"
	const typedSecret = "https://hooks.slack.com/services/TTYPED/BTYPED/typedOnly"
	absent := func(string) (string, bool) { return "", false }
	typed := func(string) (string, error) { return typedSecret, nil }
	for name, c := range map[string]struct {
		env      func(string) (string, bool)
		existing string
		prompt   func(string) (string, error)
		want     string
		code     string
	}{
		"environment":          {func(string) (string, bool) { return syntheticSecret, true }, "", nil, syntheticSecret, ""},
		"existing file":        {absent, fileSecret, nil, fileSecret, ""},
		"hidden input":         {absent, "", typed, typedSecret, ""},
		"empty environment":    {func(string) (string, bool) { return "", true }, "", nil, "", "invalid_credential"},
		"invalid hidden input": {absent, "", func(string) (string, error) { return "https://example.com/hook", nil }, "", "invalid_credential"},
		"no terminal":          {absent, "", func(string) (string, error) { return "", errors.New("not a terminal") }, "", "terminal_required"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSetupFixture(t)
			f.deps.LookupEnv = c.env
			if c.existing != "" {
				if err := os.MkdirAll(f.config, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(f.config, "webhook"), []byte(c.existing), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if c.prompt != nil {
				f.deps.HiddenInput = c.prompt
			}
			_, err := SetupSlack(f.deps)
			if c.code != "" {
				if _, statErr := os.Stat(f.config); exitOf(err) != 2 || reasonCode(err) != c.code || !os.IsNotExist(statErr) {
					t.Fatalf("want %s and nothing written, got %v, %v", c.code, err, statErr)
				}
				return
			}
			if files := f.files(t); err != nil || files["webhook"] != c.want || files["route.json"] == "" {
				t.Fatalf("setup: %v, files %q", err, files)
			}
		})
	}
}

func TestSlackSetupRefusesOtherExistingContent(t *testing.T) {
	const otherSecret = "https://hooks.slack.com/services/TOTHER/BOTHER/otherOnly"
	for name, existing := range map[string]map[string]string{
		"another route":   {"route.json": `{"kind":"ply.workflow.notification-route"}`},
		"another webhook": {"webhook": otherSecret},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSetupFixture(t)
			if err := os.MkdirAll(f.config, 0700); err != nil {
				t.Fatal(err)
			}
			for leaf, content := range existing {
				if err := os.WriteFile(filepath.Join(f.config, leaf), []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := SetupSlack(f.deps)
			if exitOf(err) != 4 || reasonCode(err) != "setup_conflict" {
				t.Fatalf("want setup_conflict, got %v", err)
			}
			files := f.files(t)
			if _, statErr := os.Stat(f.state); len(files) != 1 || !os.IsNotExist(statErr) {
				t.Fatalf("a refused setup wrote something: files %q, state %v", files, statErr)
			}
			for leaf, content := range existing {
				if files[leaf] != content {
					t.Fatalf("%s was replaced: %q", leaf, files[leaf])
				}
			}
		})
	}
}

// A webhook file that is not exactly 0600 is refused, not kept silently.
func TestSlackSetupRefusesAWebhookFileThatIsNotExactlyPrivate(t *testing.T) {
	for name, env := range map[string]func(string) (string, bool){
		"webhook from the file":        func(string) (string, bool) { return "", false },
		"webhook from the environment": func(string) (string, bool) { return syntheticSecret, true },
	} {
		t.Run(name, func(t *testing.T) {
			f := newSetupFixture(t)
			f.deps.LookupEnv = env
			if err := os.MkdirAll(f.config, 0700); err != nil {
				t.Fatal(err)
			}
			webhook := filepath.Join(f.config, "webhook")
			if err := os.WriteFile(webhook, []byte(syntheticSecret), 0400); err != nil {
				t.Fatal(err)
			}
			_, err := SetupSlack(f.deps)
			info, statErr := os.Stat(webhook)
			if exitOf(err) != 4 || reasonCode(err) != "setup_conflict" || statErr != nil || info.Mode().Perm() != 0400 || len(f.files(t)) != 1 {
				t.Fatalf("want setup_conflict and an untouched file, got %v, %v, files %q", err, info, f.files(t))
			}
		})
	}
}
