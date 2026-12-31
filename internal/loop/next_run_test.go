package loop

import (
	"testing"
	"time"
)

func TestNextRunIsTheNextWholeMinuteWhileARunIsRequested(t *testing.T) {
	oslo, err := time.LoadLocation("Europe/Oslo")
	if err != nil {
		t.Fatal(err)
	}
	requested := time.Date(2026, 12, 31, 19, 0, 30, 0, time.UTC)
	job := Job{Type: WakeJob, Schedule: "0 * * * *", RequestedRunAt: &requested}
	for _, tc := range []struct{ now, want time.Time }{
		{time.Date(2026, 12, 31, 20, 0, 40, 0, oslo), time.Date(2026, 12, 31, 20, 1, 0, 0, oslo)},
		{time.Date(2026, 12, 31, 20, 7, 0, 0, oslo), time.Date(2026, 12, 31, 20, 8, 0, 0, oslo)},
	} {
		if got, ok := NextRun(job, tc.now); !ok || !got.Equal(tc.want) {
			t.Errorf("NextRun at %s = %s, %t; want %s", tc.now, got, ok, tc.want)
		}
	}
}

func TestNextRunFollowsTheScheduleInTheLocalTimeOfNow(t *testing.T) {
	oslo, err := time.LoadLocation("Europe/Oslo")
	if err != nil {
		t.Fatal(err)
	}
	at := func(month time.Month, day, hour, minute int) time.Time {
		return time.Date(2027, month, day, hour, minute, 0, 0, oslo)
	}
	for _, tc := range []struct {
		schedule  string
		now, want time.Time
	}{
		{"0 * * * *", at(1, 1, 19, 12), at(1, 1, 20, 0)},
		{"0 * * * *", at(1, 1, 20, 0), at(1, 1, 21, 0)},
		{"*/15 * * * *", at(1, 1, 19, 46), at(1, 1, 20, 0)},
		{"15 */4 * * *", at(1, 1, 19, 15), at(1, 1, 20, 15)},
		{"0 9,13,17,21 * * *", at(1, 1, 21, 30), at(1, 2, 9, 0)},
		{"0 4 1 * *", at(1, 15, 0, 0), at(2, 1, 4, 0)},
		{"0 4 * * 0", at(1, 1, 0, 0), at(1, 3, 4, 0)},
		{"0 4 * * 7", at(1, 1, 0, 0), at(1, 3, 4, 0)},
		{"0 4 15 * 0", at(1, 1, 0, 0), at(1, 3, 4, 0)},
		{"0 0 29 2 *", at(3, 1, 0, 0), time.Date(2028, 2, 29, 0, 0, 0, 0, oslo)},
	} {
		if got, ok := NextRun(Job{Schedule: tc.schedule}, tc.now); !ok || !got.Equal(tc.want) {
			t.Errorf("NextRun(%q) at %s = %s, %t; want %s", tc.schedule, tc.now, got, ok, tc.want)
		}
	}
}

func TestNextRunIsUnknownForAScheduleThatNeverComesOrCannotBeRead(t *testing.T) {
	now := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, schedule := range []string{"0 0 31 2 *", "0 0 * *", "61 * * * *"} {
		if got, ok := NextRun(Job{Schedule: schedule}, now); ok {
			t.Errorf("NextRun(%q) = %s; want unknown", schedule, got)
		}
	}
}

func TestNextRunTakesAWallTimeSkippedOrRepeatedByTheClockAsPlyloopDoes(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	oslo, err := time.LoadLocation("Europe/Oslo")
	if err != nil {
		t.Fatal(err)
	}
	est, edt := time.FixedZone("EST", -5*3600), time.FixedZone("EDT", -4*3600)
	for _, tc := range []struct {
		schedule  string
		now, want time.Time
	}{
		{"0 3 * * *", time.Date(2027, 3, 14, 1, 0, 0, 0, newYork), time.Date(2027, 3, 14, 3, 0, 0, 0, edt)},
		{"30 2 * * *", time.Date(2027, 3, 14, 1, 0, 0, 0, newYork), time.Date(2027, 3, 14, 3, 0, 0, 0, edt)},
		{"30 2-3 * * *", time.Date(2027, 3, 28, 1, 0, 0, 0, oslo), time.Date(2027, 3, 28, 3, 0, 0, 0, oslo)},
		{"30 1 * * *", time.Date(2027, 11, 7, 0, 0, 0, 0, edt), time.Date(2027, 11, 7, 1, 30, 0, 0, edt)},
		{"30 1 * * *", time.Date(2027, 11, 7, 1, 45, 0, 0, edt), time.Date(2027, 11, 8, 1, 30, 0, 0, est)},
		{"0 * * * *", time.Date(2027, 11, 7, 1, 45, 0, 0, edt), time.Date(2027, 11, 7, 2, 0, 0, 0, est)},
	} {
		now := tc.now.In(newYork)
		if tc.now.Location() == oslo {
			now = tc.now
		}
		if got, ok := NextRun(Job{Schedule: tc.schedule}, now); !ok || !got.Equal(tc.want) {
			t.Errorf("NextRun(%q) at %s = %s, %t; want %s", tc.schedule, now, got, ok, tc.want)
		}
	}
}
