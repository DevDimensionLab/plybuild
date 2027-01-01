// Command claude-statusline-relay renders the Claude Code status line and
// records its context, its context history and subscription quota for Ply.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agents/quota"
	"github.com/devdimensionlab/plybuild/internal/plannerusage"
	"github.com/devdimensionlab/plybuild/internal/procenv"
)

type statusLine struct {
	Session    string `json:"session_id"`
	Cwd        string `json:"cwd"`
	Transcript string `json:"transcript_path"`
	Model      struct {
		DisplayName string `json:"display_name"`
		ID          string `json:"id"`
	}
	Workspace struct {
		CurrentDir string `json:"current_dir"`
	}
	Effort struct {
		Level string `json:"level"`
	}
	Context struct {
		Used *float64 `json:"used_percentage"`
		Size int64    `json:"context_window_size"`
	} `json:"context_window"`
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		_, _ = fmt.Fprintln(stderr, "usage: claude-statusline-relay (set statusLine.command to the relay path alone)")
		return 2
	}
	now := time.Now()
	input, _ := io.ReadAll(stdin)
	_, _ = quota.RecordClaudeStatusLine(input, quota.DefaultClaudeSnapshotPath(), now)

	var line statusLine
	if json.Unmarshal(input, &line) != nil {
		line = statusLine{}
	}
	used := line.contextPercent()
	if root, err := procenv.StateRoot(os.Getenv, os.UserHomeDir, true); err == nil && line.Session != "" {
		_ = agentregister.OpenState(root, time.Now).RecordClaudeContext(line.Session, used, now)
		if used != nil {
			_ = plannerusage.OpenContextHistory(root).Record(agentregister.Providers[0]+":"+line.Session, *used, now)
		}
	}

	model := line.Model.DisplayName
	if model == "" {
		model = line.Model.ID
	}
	if model == "" {
		model = "?"
	}
	cwd := line.Workspace.CurrentDir
	if cwd == "" {
		cwd = line.Cwd
	}
	if home, err := os.UserHomeDir(); err == nil {
		home = filepath.Clean(home)
		if cwd == home || strings.HasPrefix(cwd, home+string(filepath.Separator)) {
			cwd = "~" + strings.TrimPrefix(cwd, home)
		}
	}
	context := "ctx –"
	if used != nil {
		// Green below 20 %, yellow from 20 %, red from 30 %, with a dot
		// (owner 2026-12-25); the terminal theme gives the shades.
		colour := "32"
		switch {
		case *used >= 30:
			colour = "31"
		case *used >= 20:
			colour = "33"
		}
		context = fmt.Sprintf("\x1b[%sm● ctx %d%%\x1b[0m", colour, *used)
	}
	// Model, effort and context stand together, the folder apart (owner 2026-12-25).
	fields := []string{model}
	if line.Effort.Level != "" {
		fields = append(fields, line.Effort.Level)
	}
	text := strings.Join(append(fields, context), " · ")
	if cwd != "" {
		text += " │ " + cwd
	}
	_, _ = fmt.Fprint(stdout, text)
	return 0
}

func (line statusLine) contextPercent() *int {
	if line.Context.Used != nil {
		if used := *line.Context.Used; used >= 0 && used < 1<<31 {
			percent := int(used)
			return &percent
		}
		return nil
	}
	used, ok := transcriptUsage(line.Transcript)
	if !ok {
		return nil
	}
	size := line.Context.Size
	if size <= 0 {
		size = 200_000
		if strings.Contains(line.Model.ID, "1m") {
			size = 1_000_000
		}
	}
	if size <= 200_000 && used > 200_000 {
		size = 1_000_000
	}
	percent := int(used * 100 / float64(size))
	return &percent
}

// transcriptUsage reads the same last 400 lines as the previous status line.
// The latest assistant usage may precede user, tool or unfinished JSON lines.
func transcriptUsage(path string) (float64, bool) {
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return 0, false
	}
	file, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer func() { _ = file.Close() }() // The file was opened for reading.
	tail := exec.Command("tail", "-n", "400")
	tail.Stdin = file
	data, err := tail.Output()
	if err != nil {
		return 0, false
	}
	for end := len(data); end > 0; {
		start := bytes.LastIndexByte(data[:end], '\n')
		var row struct {
			Type    string
			Message struct {
				Usage *struct {
					Input    int64 `json:"input_tokens"`
					Read     int64 `json:"cache_read_input_tokens"`
					Creation int64 `json:"cache_creation_input_tokens"`
				}
			}
		}
		if json.Unmarshal(data[start+1:end], &row) == nil && row.Type == "assistant" && row.Message.Usage != nil {
			u := row.Message.Usage
			return float64(u.Input) + float64(u.Read) + float64(u.Creation), u.Input >= 0 && u.Read >= 0 && u.Creation >= 0
		}
		end = start
	}
	return 0, false
}
