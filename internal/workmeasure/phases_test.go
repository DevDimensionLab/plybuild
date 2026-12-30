package workmeasure

import (
	"reflect"
	"testing"
	"time"

	"github.com/devdimensionlab/plybuild/internal/backlog"
)

var machineZone = time.FixedZone("machine", 3600)

func at(seconds int) time.Time {
	return time.Date(2026, 12, 30, 0, 0, 0, 0, machineZone).Add(time.Duration(seconds) * time.Second)
}

func observed(start, count int, phase backlog.PipelinePhase, runs []PhaseRun) []PhaseRun {
	for i := range count {
		runs = ObservePhase(runs, phase, at(start+30*i), time.Time{})
	}
	return runs
}

func changes(pairs ...any) []backlog.PhaseChange {
	var out []backlog.PhaseChange
	for i := 0; i < len(pairs); i += 2 {
		change := backlog.PhaseChange{Phase: pairs[i+1].(backlog.Phase)}
		if seconds, known := pairs[i].(int); known {
			change.At = at(seconds).UTC().Format(time.RFC3339Nano)
		}
		out = append(out, change)
	}
	return out
}

func run(phase backlog.PipelinePhase, from, to int) PhaseRun {
	return PhaseRun{Phase: phase, From: at(from).UTC(), To: at(to).UTC()}
}

func TestObservationsEvery30SecondsBecomeRunsThatMeetAtEachPhaseChange(t *testing.T) {
	runs := observed(-90, 4, backlog.PipelineDevelopment, nil)
	runs = observed(30, 2, backlog.PipelineReview, runs)
	runs = observed(90, 1, backlog.PipelineTest, runs)
	runs = observed(120, 3, backlog.PipelineDevelopment, runs)
	want := []PhaseRun{run(backlog.PipelineDevelopment, -90, 30), run(backlog.PipelineReview, 30, 90), run(backlog.PipelineTest, 90, 120), run(backlog.PipelineDevelopment, 120, 180)}
	if !reflect.DeepEqual(runs, want) {
		t.Fatalf("runs across local midnight:\n got %v\nwant %v", runs, want)
	}
}

func TestAGapLongerThanThreeIntervalsEndsTheRunAtItsLastObservation(t *testing.T) {
	bridged := ObservePhase(observed(0, 3, backlog.PipelineDevelopment, nil), backlog.PipelineDevelopment, at(60+90), time.Time{})
	if want := []PhaseRun{run(backlog.PipelineDevelopment, 0, 150)}; !reflect.DeepEqual(bridged, want) {
		t.Fatalf("a gap of 90 s: got %v, want %v", bridged, want)
	}
	split := ObservePhase(observed(0, 3, backlog.PipelineDevelopment, nil), backlog.PipelineDevelopment, at(60+91), time.Time{})
	if want := []PhaseRun{run(backlog.PipelineDevelopment, 0, 60), run(backlog.PipelineDevelopment, 151, 151)}; !reflect.DeepEqual(split, want) {
		t.Fatalf("a gap of 91 s: got %v, want %v", split, want)
	}
}

func TestARepeatedOrOlderObservationChangesNothing(t *testing.T) {
	runs := observed(0, 3, backlog.PipelineDevelopment, nil)
	for _, again := range []struct {
		phase backlog.PipelinePhase
		at    int
	}{{backlog.PipelineDevelopment, 60}, {backlog.PipelineReview, 60}, {backlog.PipelineReview, 30}, {backlog.PipelineDevelopment, 0}} {
		runs = ObservePhase(runs, again.phase, at(again.at), time.Time{})
	}
	if want := []PhaseRun{run(backlog.PipelineDevelopment, 0, 60)}; !reflect.DeepEqual(runs, want) {
		t.Fatalf("after repeated rounds: got %v, want %v", runs, want)
	}
}

func TestAFailedRoundIsNeverCoveredByTheObservationsAroundIt(t *testing.T) {
	failed := func(second int) *time.Time { return new(at(second).UTC()) }
	runs := observed(0, 2, backlog.PipelineDevelopment, nil)
	interrupted := InterruptPhase(append([]PhaseRun{}, runs...), at(60))
	for name, before := range map[string][]PhaseRun{"marked at the failed round": interrupted, "seen at the next round": runs} {
		got := ObservePhase(before, backlog.PipelineDevelopment, at(90), at(60))
		got = ObservePhase(got, backlog.PipelineDevelopment, at(120), at(60))
		first, second := run(backlog.PipelineDevelopment, 0, 30), run(backlog.PipelineDevelopment, 90, 120)
		first.FailedRoundAfter, second.FailedRoundBefore = failed(60), failed(60)
		if want := []PhaseRun{first, second}; !reflect.DeepEqual(got, want) {
			t.Fatalf("%s:\n got %+v\nwant %+v", name, got, want)
		}
		work, _ := SplitWork(changes(0, backlog.PhaseInWork, 150, backlog.PhaseDone), got, at(9000))
		if want := (Work{InWorkSeconds: 150, DevelopmentSeconds: 90, UndividedSeconds: 60}); *work != want {
			t.Fatalf("%s: work %+v, want %+v", name, work, want)
		}
	}
	for _, c := range []struct {
		name            string
		failedAt, first int
		last, failedEnd int
		want            Work
	}{
		{"a failed round between the start of in_work and the first observation", 10, 30, 570, 9000, Work{InWorkSeconds: 600, DevelopmentSeconds: 570, UndividedSeconds: 30}},
		{"a failed round before in_work started", -10, 30, 570, 9000, Work{InWorkSeconds: 600, DevelopmentSeconds: 600}},
		{"a failed round between the last observation and the end of in_work", -10, 30, 540, 570, Work{InWorkSeconds: 600, DevelopmentSeconds: 540, UndividedSeconds: 60}},
		{"a failed round after in_work ended", -10, 30, 570, 630, Work{InWorkSeconds: 600, DevelopmentSeconds: 600}},
	} {
		var runs []PhaseRun
		for second := c.first; second <= c.last; second += 30 {
			runs = ObservePhase(runs, backlog.PipelineDevelopment, at(second), at(c.failedAt))
		}
		runs = InterruptPhase(runs, at(c.failedEnd))
		if work, _ := SplitWork(changes(0, backlog.PhaseInWork, 600, backlog.PhaseDone), runs, at(9000)); *work != c.want {
			t.Errorf("%s: work %+v, want %+v", c.name, work, c.want)
		}
	}
}

func TestWorkIsDividedOnlyInsideInWorkAndSumsToIt(t *testing.T) {
	phases := changes(-3600, backlog.PhaseNew, 0, backlog.PhaseInWork, 600, backlog.PhaseWaitingOnOwner, 900, backlog.PhaseInWork, 1500, backlog.PhaseDone)
	runs := observed(20, 34, backlog.PipelineDevelopment, nil)
	runs = observed(1040, 6, backlog.PipelineReview, runs)
	runs = observed(1220, 4, backlog.PipelineTest, runs)
	runs = observed(1340, 7, backlog.PipelineDevelopment, runs)
	if last := runs[len(runs)-1]; len(runs) != 4 || !runs[0].To.Equal(at(1040)) || !last.To.Equal(at(1520)) {
		t.Fatalf("fixture: %v", runs)
	}
	work, unknown := SplitWork(phases, runs, at(9000))
	want := Work{InWorkSeconds: 1200, DevelopmentSeconds: 600 + 140 + 160, ReviewSeconds: 180, TestSeconds: 120}
	if unknown || work == nil || *work != want {
		t.Fatalf("got %+v (unknown start %v), want %+v", work, unknown, want)
	}
}

func TestUnobservedInWorkTimeIsUndivided(t *testing.T) {
	phases := changes(0, backlog.PhaseInWork, 3600, backlog.PhaseDone)
	for _, c := range []struct {
		name string
		runs []PhaseRun
		want Work
	}{
		{"an item worked on before any observation", nil, Work{InWorkSeconds: 3600, UndividedSeconds: 3600}},
		{"a hole of ten minutes", observed(1200, 80, backlog.PipelineDevelopment, observed(30, 20, backlog.PipelineDevelopment, nil)),
			Work{InWorkSeconds: 3600, DevelopmentSeconds: 600 + 2400, UndividedSeconds: 600}},
		{"observation starts later than 90 s into in_work", observed(120, 116, backlog.PipelineDevelopment, nil),
			Work{InWorkSeconds: 3600, DevelopmentSeconds: 3480, UndividedSeconds: 120}},
		{"observation stops earlier than 90 s before the end", observed(0, 117, backlog.PipelineReview, nil),
			Work{InWorkSeconds: 3600, ReviewSeconds: 3480, UndividedSeconds: 120}},
		{"a single observation between two holes", observed(1800, 1, backlog.PipelineTest, nil), Work{InWorkSeconds: 3600, UndividedSeconds: 3600}},
	} {
		t.Run(c.name, func(t *testing.T) {
			work, _ := SplitWork(phases, c.runs, at(9000))
			if work == nil || *work != c.want {
				t.Fatalf("got %+v, want %+v", work, c.want)
			}
		})
	}
}

func TestAnOpenInWorkPeriodIsDividedUntilTheRead(t *testing.T) {
	phases := changes(0, backlog.PhaseInWork)
	runs := observed(10, 10, backlog.PipelineDesign, nil)
	for _, c := range []struct {
		now  int
		want Work
	}{
		{300, Work{InWorkSeconds: 300, DesignSeconds: 300}},
		{1000, Work{InWorkSeconds: 1000, DesignSeconds: 280, UndividedSeconds: 720}},
	} {
		work, _ := SplitWork(phases, runs, at(c.now))
		if work == nil || *work != c.want {
			t.Fatalf("read at %d: got %+v, want %+v", c.now, work, c.want)
		}
	}
}

func TestAnItemNeverInWorkHasNoWorkAndAnUnknownStartIsReported(t *testing.T) {
	runs := observed(0, 10, backlog.PipelineDevelopment, nil)
	if work, unknown := SplitWork(changes(0, backlog.PhaseNew, 600, backlog.PhaseDone), runs, at(9000)); work != nil || unknown {
		t.Fatalf("never in work: %+v, unknown start %v", work, unknown)
	}
	if work, unknown := SplitWork(changes(0, backlog.PhaseNew, nil, backlog.PhaseInWork), runs, at(9000)); work != nil || !unknown {
		t.Fatalf("in work since an unknown time: %+v, unknown start %v", work, unknown)
	}
}

func TestAnObservationAfterAStoredBreakStartsANewRunInItsOwnPhase(t *testing.T) {
	for _, phase := range []backlog.PipelinePhase{backlog.PipelineDevelopment, backlog.PipelineReview} {
		runs := InterruptPhase(observed(30, 2, backlog.PipelineDevelopment, nil), at(90))
		runs = ObservePhase(runs, phase, at(150), time.Time{})
		failed := at(90).UTC()
		first, second := run(backlog.PipelineDevelopment, 30, 60), run(phase, 150, 150)
		first.FailedRoundAfter, second.FailedRoundBefore = &failed, &failed
		if want := []PhaseRun{first, second}; !reflect.DeepEqual(runs, want) {
			t.Fatalf("%s after the break:\n got %+v\nwant %+v", phase, runs, want)
		}
		work, _ := SplitWork(changes(10, backlog.PhaseInWork, 110, backlog.PhaseDone, 130, backlog.PhaseInWork, 180, backlog.PhaseDone), runs, at(9000))
		want := Work{InWorkSeconds: 150, DevelopmentSeconds: 50, UndividedSeconds: 50}
		if phase == backlog.PipelineDevelopment {
			want.DevelopmentSeconds += 50
		} else {
			want.ReviewSeconds = 50
		}
		if *work != want {
			t.Fatalf("%s: work %+v, want %+v", phase, *work, want)
		}
	}
}
