package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/cmd"
	"github.com/devdimensionlab/plybuild/internal/privatestore"
	"github.com/spf13/cobra"
)

func TestMainDelegatesToCommand(t *testing.T) {
	original := execute
	t.Cleanup(func() {
		execute = original
	})

	calls := 0
	execute = func() error {
		calls++
		return nil
	}

	main()

	if calls != 1 {
		t.Fatalf("command entrypoint was called %d times, want 1", calls)
	}
}

func TestMainProcessExitCodes(t *testing.T) {
	for _, tc := range []struct {
		name string
		want int
	}{
		{"success", 0}, {"legacy", 1}, {"2", 2}, {"3", 3}, {"4", 4}, {"5", 5},
		{"wrapped", 3}, {"0", 1}, {"1", 1}, {"-1", 1}, {"6", 1}, {"256", 1}, {"typed-nil", 1},
		{"command", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			child := exec.Command(os.Args[0], "-test.run=^TestMainProcessHelper$")
			child.Env = append(os.Environ(), "PLY_ENTRYPOINT_TEST_CASE="+tc.name)
			var stdout, stderr bytes.Buffer
			child.Stdout, child.Stderr = &stdout, &stderr
			err := child.Run()
			got := 0
			if err != nil {
				var exit *exec.ExitError
				if !errors.As(err, &exit) {
					t.Fatal(err)
				}
				got = exit.ExitCode()
			}
			if got != tc.want {
				t.Fatalf("exit = %d, want %d; stdout=%q stderr=%q", got, tc.want, stdout.String(), stderr.String())
			}
			if tc.name == "command" {
				if want := "Error: Give the event as flags: --activity, --run, --event-id, --status, --title, --summary, --next-action and --provider.\n"; stderr.String() != want {
					t.Fatalf("diagnostic = %q, want exactly %q", stderr.String(), want)
				}
			} else if stderr.Len() != 0 {
				t.Fatalf("entrypoint unexpectedly printed %q", stderr.String())
			}
			if strings.Count(stdout.String(), "execute defer\n") != 1 {
				t.Fatalf("command defer did not run once: %q", stdout.String())
			}
		})
	}
}

// This child runs the real main boundary with synthetic command outcomes.
func TestMainProcessHelper(t *testing.T) {
	name := os.Getenv("PLY_ENTRYPOINT_TEST_CASE")
	if name == "" {
		return
	}
	execute = func() error {
		defer fmt.Fprintln(os.Stdout, "execute defer")
		switch name {
		case "success":
			return nil
		case "legacy":
			return errors.New("legacy command error")
		case "wrapped":
			return fmt.Errorf("wrapped: %w", &privatestore.Error{Code: "synthetic", Exit: 3})
		case "typed-nil":
			return (*privatestore.Error)(nil)
		case "command":
			cmd.RootCmd.SetArgs([]string{"workflow", "notification", "send"})
			return cmd.ExecuteE()
		case "loop-result":
			args := []string{"quota", "reserve", "alert", "--route", filepath.Join(t.TempDir(), "absent.json")}
			alert, _, err := cmd.RootCmd.Find(args)
			if err != nil {
				return err
			}
			cmd.RootCmd.SetArgs(args)
			alert.PreRunE = func(*cobra.Command, []string) error {
				if _, ok := os.LookupEnv("PLY_LOOP_RESULT"); ok {
					t.Error("PLY_LOOP_RESULT is still present when the command starts")
				}
				return nil
			}
			return cmd.ExecuteE()
		default:
			code, err := strconv.Atoi(name)
			if err != nil {
				t.Fatal(err)
			}
			return &privatestore.Error{Code: "synthetic", Exit: code}
		}
	}
	main()
}

// Ply takes PLY_LOOP_RESULT at start and removes it from its environment:
// the process ply loop started writes the receipt there, and a process it
// starts, also another ply command, never sees the variable.
func TestMainTakesTheLoopResultBeforeAnythingRuns(t *testing.T) {
	result := filepath.Join(t.TempDir(), "result.json")
	child := exec.Command(os.Args[0], "-test.run=^TestMainProcessHelper$")
	child.Env = append(os.Environ(), "PLY_ENTRYPOINT_TEST_CASE=loop-result", "PLY_LOOP_RESULT="+result)
	out, err := child.CombinedOutput()
	if err != nil {
		t.Fatalf("helper: %v\n%s", err, out)
	}
	raw, err := os.ReadFile(result)
	want := `{"kind":"PlyLoopResult@1","schema_version":1,"backlog_items":[],"since":null,"counts":[{"label":"Sendte varsler","value":0,"effect":"created"}]}` + "\n"
	if err != nil || string(raw) != want {
		t.Fatalf("receipt %q, %v", raw, err)
	}
}
