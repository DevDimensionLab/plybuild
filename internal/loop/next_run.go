package loop

import (
	"strconv"
	"strings"
	"time"
)

const searchDays = 146097

// NextRun is when plyloop runs job next after now: the next whole minute
// while a run is requested, otherwise the first whole minute after now that
// its schedule matches in the location of now. As in plyloop, a wall time
// skipped by a clock jump forward becomes the first instant after the jump,
// and a wall time repeated by a jump back matches only the first time. It is
// unknown for a schedule that cannot be read or never matches.
func NextRun(job Job, now time.Time) (time.Time, bool) {
	if job.RequestedRunAt != nil {
		return now.Truncate(time.Minute).Add(time.Minute), true
	}
	s, ok := parseSchedule(job.Schedule)
	if !ok {
		return time.Time{}, false
	}
	loc := now.Location()
	y, m, d := now.Date()
	for i := 0; i <= searchDays; i++ {
		dy, dm, dd := time.Date(y, m, d+i, 12, 0, 0, 0, time.UTC).Date()
		if !s.day(dy, dm, dd) {
			continue
		}
		for h := range 24 {
			if !s.fields[1][h] {
				continue
			}
			for mi := range 60 {
				if !s.fields[0][mi] {
					continue
				}
				if t := wallTime(loc, dy, dm, dd, h, mi); t.After(now) {
					return t, true
				}
			}
		}
	}
	return time.Time{}, false
}

// wallTime is the earliest instant in loc that shows the wall time, or, when
// no instant shows it, the start of the zone period that skipped it.
func wallTime(loc *time.Location, y int, m time.Month, d, h, mi int) time.Time {
	naive := time.Date(y, m, d, h, mi, 0, 0, time.UTC).Unix()
	var best time.Time
	for _, probe := range []int64{naive - 86400, naive, naive + 86400} {
		_, offset := time.Unix(probe, 0).In(loc).Zone()
		t := time.Unix(naive-int64(offset), 0).In(loc)
		if _, shown := t.Zone(); shown != offset {
			continue
		}
		if best.IsZero() || t.Before(best) {
			best = t
		}
	}
	if !best.IsZero() {
		return best
	}
	_, before := time.Unix(naive-86400, 0).In(loc).Zone()
	start, _ := time.Unix(naive-int64(before), 0).In(loc).ZoneBounds()
	return start
}

type schedule struct {
	fields         [5]map[int]bool
	anyDay, anyDow bool
}

func (s schedule) day(y int, m time.Month, d int) bool {
	if !s.fields[3][int(m)] {
		return false
	}
	dom, dow := s.fields[2][d], s.fields[4][int(time.Date(y, m, d, 12, 0, 0, 0, time.UTC).Weekday())]
	if s.anyDay || s.anyDow {
		return dom && dow
	}
	return dom || dow
}

func parseSchedule(text string) (schedule, bool) {
	if !validSchedule(text) {
		return schedule{}, false
	}
	bounds := [...][2]int{{0, 59}, {0, 23}, {1, 31}, {1, 12}, {0, 7}}
	var s schedule
	for i, field := range strings.Fields(text) {
		s.fields[i] = map[int]bool{}
		for element := range strings.SplitSeq(field, ",") {
			base, stepText, _ := strings.Cut(element, "/")
			step := 1
			if stepText != "" {
				step, _ = strconv.Atoi(stepText)
			}
			start, end := bounds[i][0], bounds[i][1]
			if base != "*" {
				left, right, isRange := strings.Cut(base, "-")
				start, _ = strconv.Atoi(left)
				end = start
				if isRange {
					end, _ = strconv.Atoi(right)
				} else if stepText != "" {
					end = bounds[i][1]
				}
			}
			for n := start; n <= end; n += step {
				s.fields[i][n] = true
			}
		}
	}
	if s.fields[4][7] {
		s.fields[4][0] = true
	}
	fields := strings.Fields(text)
	s.anyDay, s.anyDow = strings.HasPrefix(fields[2], "*"), strings.HasPrefix(fields[4], "*")
	return s, true
}
