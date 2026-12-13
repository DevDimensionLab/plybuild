package foldertrust

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devdimensionlab/plybuild/internal/filelock"

	"github.com/pelletier/go-toml/v2"
)

type fixture struct{ cwd, state, dir string }

func setup(t *testing.T) fixture {
	t.Helper()
	home := t.TempDir()
	f := fixture{filepath.Join(t.TempDir(), `møte "x"`), filepath.Join(home, "ply"), t.TempDir()}
	if err := os.Mkdir(f.cwd, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", f.dir)
	t.Setenv("CODEX_HOME", f.dir)
	return f
}

func write(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0640); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestEnsurePreservesConfiguration(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		t.Run(provider, func(t *testing.T) {
			f := setup(t)
			file, initial := ".claude.json", `{"opaque":12345678901234567890,"projects":{`+strconv.Quote(f.cwd)+`:{"other":"<&>"}}}`
			if provider == "codex" {
				file, initial = "config.toml", "# keep this comment\nbig = 9007199254740993"
			}
			path := filepath.Join(f.dir, file)
			target := filepath.Join(f.dir, "target")
			write(t, target, initial)
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"written", "present"} {
				before, _ := os.Stat(target)
				previous := read(t, target)
				r, err := Ensure(t.Context(), provider, f.cwd, nil, f.state)
				if err != nil || r.Status != want || r.Path != f.cwd || r.File != target {
					t.Fatalf("%+v %v", r, err)
				}
				after, err := os.Stat(target)
				if err != nil || after.Mode().Perm() != before.Mode().Perm() {
					t.Fatalf("mode: %v %v", after, err)
				}
				info, err := os.Lstat(path)
				if err != nil || info.Mode()&os.ModeSymlink == 0 {
					t.Fatalf("link: %v %v", info, err)
				}
				data := read(t, target)
				if want == "present" && (!os.SameFile(before, after) || data != previous) {
					t.Fatal("present rewrote file")
				}
				if provider == "claude" {
					var got struct {
						Opaque   json.Number
						Projects map[string]struct {
							Other                  string
							HasTrustDialogAccepted bool
						}
					}
					if err := json.Unmarshal([]byte(data), &got); err != nil || got.Opaque != "12345678901234567890" || len(got.Projects) != 1 || got.Projects[f.cwd].Other != "<&>" || !got.Projects[f.cwd].HasTrustDialogAccepted {
						t.Fatalf("config %s: %v", data, err)
					}
				} else {
					var got struct {
						Projects map[string]struct {
							Level string `toml:"trust_level"`
						}
						Big int64
					}
					if err := toml.Unmarshal([]byte(data), &got); err != nil || !strings.HasPrefix(data, initial+"\n") || got.Big != 9007199254740993 || len(got.Projects) != 1 || got.Projects[f.cwd].Level != "trusted" {
						t.Fatalf("config %s: %v", data, err)
					}
				}
			}
		})
	}
}

func TestEnsureRejectsInvalidOrConflictingConfigurations(t *testing.T) {
	for _, tc := range []struct{ provider, data string }{
		{"claude", "missing"}, {"codex", "missing"}, {"claude", "null"}, {"claude", "{"}, {"claude", `{"projects":null}`}, {"claude", `{"projects":[]}`},
		{"claude", `{"projects":{PATH:42}}`}, {"codex", "projects = {}"}, {"codex", "[projects.PATH]\ntrust_level='untrusted'"}, {"codex", "[projects.PATH]\nx=1"}, {"codex", "["},
	} {
		t.Run(tc.provider+tc.data, func(t *testing.T) {
			f := setup(t)
			file := "config.toml"
			if tc.provider == "claude" {
				file = ".claude.json"
			}
			path := filepath.Join(f.dir, file)
			original := strings.ReplaceAll(tc.data, "PATH", strconv.Quote(f.cwd))
			if original != "missing" {
				write(t, path, original)
			}
			r, err := Ensure(t.Context(), tc.provider, f.cwd, nil, f.state)
			if err == nil || r.Status != "failed" {
				t.Fatalf("wanted failed, got %+v %v", r, err)
			}
			if original == "missing" {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("missing file: %v", err)
				}
			} else if got := read(t, path); got != original {
				t.Fatalf("file changed: %s", got)
			}
		})
	}
}

func TestEnsureUsesAgentEnvironmentAndHome(t *testing.T) {
	for _, tc := range []struct{ provider, key, file, defaultFile string }{{"claude", "CLAUDE_CONFIG_DIR", ".claude.json", ".claude.json"}, {"codex", "CODEX_HOME", "config.toml", ".codex/config.toml"}} {
		t.Run(tc.provider, func(t *testing.T) {
			f := setup(t)
			for _, override := range []bool{true, false} {
				var env []string
				path := filepath.Join(os.Getenv("HOME"), tc.defaultFile)
				if override {
					dir := t.TempDir()
					env = []string{tc.key + "=" + dir}
					path = filepath.Join(dir, tc.file)
				} else {
					t.Setenv(tc.key, "")
				}
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				data := ""
				if tc.provider == "claude" {
					data = "{}"
				}
				write(t, path, data)
				r, err := Ensure(t.Context(), tc.provider, f.cwd, env, f.state)
				if err != nil || r.Status != "written" || r.File != path {
					t.Fatalf("%+v %v", r, err)
				}
			}
		})
	}
}

func TestConcurrentStartsKeepBothProjects(t *testing.T) {
	for _, provider := range []string{"claude", "codex"} {
		t.Run(provider, func(t *testing.T) {
			f := setup(t)
			path := filepath.Join(f.dir, "config.toml")
			data := ""
			if provider == "claude" {
				path = filepath.Join(f.dir, ".claude.json")
				data = "{}"
			}
			write(t, path, data)
			dirs := []string{t.TempDir(), t.TempDir()}
			var wg sync.WaitGroup
			for _, cwd := range dirs {
				wg.Go(func() {
					if _, err := Ensure(t.Context(), provider, cwd, nil, f.state); err != nil {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			b := []byte(read(t, path))
			for _, cwd := range dirs {
				if !bytes.Contains(b, []byte(cwd)) {
					t.Fatalf("missing %s in %s", cwd, b)
				}
			}
		})
	}
}

func TestConcurrentEditIsRereadBeforeReplacement(t *testing.T) {
	for _, always := range []bool{false, true} {
		t.Run(strconv.FormatBool(always), func(t *testing.T) {
			f := setup(t)
			path := filepath.Join(f.dir, ".claude.json")
			write(t, path, "{}")
			edits := 0
			latest := ""
			r, err := ensure(t.Context(), "claude", f.cwd, nil, f.state, func() {
				if always || edits == 0 {
					edits++
					latest = `{"external":"` + strings.Repeat("x", edits) + `"}`
					write(t, path, latest)
				}
			})
			got := read(t, path)
			if always {
				if err == nil || edits != 4 || got != latest {
					t.Fatalf("edits=%d data=%s err=%v", edits, got, err)
				}
			} else if err != nil || r.Status != "written" || !strings.Contains(got, `"external"`) || !strings.Contains(got, "hasTrustDialogAccepted") {
				t.Fatalf("%s %v", got, err)
			}
		})
	}
}

func TestEnsureWaitsForBusyLockAndReturnsFailed(t *testing.T) {
	f := setup(t)
	path := filepath.Join(f.dir, ".claude.json")
	write(t, path, "{}")
	if err := os.MkdirAll(f.state, 0700); err != nil {
		t.Fatal(err)
	}
	lock, err := filelock.Acquire(filepath.Join(f.state, "folder-trust.lock"), filelock.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := lock.Release(); err != nil {
			t.Error(err)
		}
	}()
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		r, err := Ensure(t.Context(), "claude", f.cwd, nil, f.state)
		if !errors.Is(err, filelock.ErrBusy) || r.Status != Failed || r.File != path {
			t.Fatalf("held lock: %+v, %v", r, err)
		}
		if waited := time.Since(start); waited <= 0 || waited > 2*time.Second {
			t.Fatalf("waited %v for the held lock", waited)
		}
	})
	if got := read(t, path); got != "{}" {
		t.Fatalf("changed file under held lock: %s", got)
	}
}
