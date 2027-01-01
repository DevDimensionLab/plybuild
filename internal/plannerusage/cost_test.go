package plannerusage

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/workmeasure"
)

const (
	costSessions        = 6
	costSessionBytes    = 32 << 20
	costHelpers         = 20
	costHelperMessages  = 50
	costProviderFolders = 1000
	costLoggedStarts    = 4200
	costModel           = "claude-opus-5-5"
)

type costBindings []workmeasure.StartBinding

func (b costBindings) Since(time.Time, []string) ([]workmeasure.StartBinding, error) { return b, nil }

func costMessage(id string, at time.Time, padding string) string {
	return fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"id":%q,"model":%q,"content":%q,"usage":{"input_tokens":3,"cache_creation_input_tokens":200,"cache_read_input_tokens":90000,"output_tokens":400}}}`+"\n",
		at.Format(time.RFC3339), id, costModel, padding)
}

func costWrite(b *testing.B, path, content string) {
	b.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		b.Fatal(err)
	}
}

func costWorld(b *testing.B) (Store, Round) {
	b.Helper()
	zone, err := time.LoadLocation(TimeZone)
	if err != nil {
		b.Fatal(err)
	}
	sessions := workmeasure.Sessions{Claude: b.TempDir()}
	round := Round{At: time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC), Zone: zone, Sessions: sessions}
	for i := range costProviderFolders {
		if err := os.MkdirAll(filepath.Join(sessions.Claude, "projects", fmt.Sprintf("other-%d", i)), 0o700); err != nil {
			b.Fatal(err)
		}
	}
	var starts []Start
	for i := range costLoggedStarts - costSessions - 1 {
		starts = append(starts, Start{Provider: "claude", Model: costModel, At: round.At.AddDate(0, 0, -Dates+1).Add(time.Duration(i) * 4 * time.Minute)})
	}
	padding := strings.Repeat("x", 2000)
	began := round.At.Add(-costSessionBytes * time.Microsecond)
	for i := range costSessions {
		actor, name := fmt.Sprintf("claude:s%d", i), fmt.Sprintf("plan-%d", i)
		round.Names = append(round.Names, name)
		round.Planners = append(round.Planners, Post{Actor: actor, Name: name})
		round.Registered = append(round.Registered, actor)
		starts = append(starts, Start{Name: name, Provider: "claude", Model: costModel, At: began.Add(-3 * time.Second)})
		var file strings.Builder
		for n := 0; file.Len() < costSessionBytes; n++ {
			at := began.Add(time.Duration(file.Len()) * time.Microsecond)
			fmt.Fprintf(&file, `{"type":"user","timestamp":%q,"message":{"content":%q}}`+"\n", at.Format(time.RFC3339), padding)
			for range 2 {
				file.WriteString(costMessage(fmt.Sprintf("m%d", n), at, padding))
			}
		}
		costWrite(b, filepath.Join(sessions.Claude, "projects", "planrepo", fmt.Sprintf("s%d.jsonl", i)), file.String())
		for helper := range costHelpers {
			var file strings.Builder
			for n := range costHelperMessages {
				file.WriteString(costMessage(fmt.Sprintf("h%d-%d", helper, n), began.Add(time.Duration(n)*time.Second), padding))
			}
			costWrite(b, filepath.Join(sessions.Claude, "projects", "planrepo", fmt.Sprintf("s%d", i), "subagents", fmt.Sprintf("agent-%d.jsonl", helper)), file.String())
		}
	}
	inferred := round.At.Add(-time.Hour)
	round.Names = append(round.Names, "plan-inferred")
	starts = append(starts, Start{Name: "plan-inferred", Provider: "claude", Model: costModel, At: inferred})
	round.Bound = costBindings{{Start: "INFERRED", Actor: "claude:inferred", At: inferred.Add(-time.Second)}}
	costWrite(b, filepath.Join(sessions.Claude, "projects", "planrepo", "inferred.jsonl"),
		fmt.Sprintf(`{"type":"user","timestamp":%q,"message":{"content":"start"}}`+"\n", inferred.Add(2*time.Second).Format(time.RFC3339))+costMessage("i1", inferred.Add(time.Minute), padding))
	round.Logged = func(time.Time) ([]Start, *time.Time) { return starts, nil }
	store := Open(b.TempDir())
	if err := store.Record(round); err != nil {
		b.Fatal(err)
	}
	measured, err := store.Read()
	if err != nil {
		b.Fatal(err)
	}
	var direct, assumed, held int
	for _, session := range measured.Sessions {
		held += len(session.Held)
		switch session.Binding {
		case BindingDirect:
			direct++
		case BindingInferred:
			assumed++
		}
	}
	if direct != costSessions || assumed != 1 || held != costSessions*(1+costHelpers)+1 {
		b.Fatalf("%d direct and %d inferred sessions with %d files", direct, assumed, held)
	}
	return store, round
}

func BenchmarkRecordingWithUnchangedSessionFiles(b *testing.B) {
	store, round := costWorld(b)
	for b.Loop() {
		round.At = round.At.Add(30 * time.Second)
		if err := store.Record(round); err != nil {
			b.Fatal(err)
		}
	}
	stored, err := os.Stat(filepath.Join(store.dir, storeFile))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportMetric(float64(stored.Size()), "store-bytes")
}

func BenchmarkRecordingWithOneChangedSessionFile(b *testing.B) {
	store, round := costWorld(b)
	changed := filepath.Join(round.Sessions.Claude, "projects", "planrepo", "s0.jsonl")
	for b.Loop() {
		round.At = round.At.Add(ReadInterval)
		file, err := os.OpenFile(changed, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			b.Fatal(err)
		}
		_, err = file.WriteString(costMessage(fmt.Sprintf("n%d", round.At.Unix()), round.At, ""))
		if err != nil {
			b.Fatal(err)
		}
		if err := file.Close(); err != nil {
			b.Fatal(err)
		}
		if err := store.Record(round); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkReportOfRecordedSessions(b *testing.B) {
	store, round := costWorld(b)
	project := Project{ID: "example"}
	for _, name := range round.Names {
		project.Agents = append(project.Agents, Agent{Name: name, Repo: "planrepo"})
	}
	project.Starts, _ = round.Logged(time.Time{})
	for b.Loop() {
		measured, err := store.Read()
		if err != nil {
			b.Fatal(err)
		}
		project.Measured = measured
		if report := NewReport(round.At, round.Zone, []Project{project}, nil); len(report.Agents) != costSessions+1 {
			b.Fatal(report)
		}
	}
}
