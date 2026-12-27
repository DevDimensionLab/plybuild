package quota

import "time"

// applyCapacity preserves the raw limiting rate and calculates the minimum
// capacity across shared windows. Only a weekly window can count a reserve.
func applyCapacity(p *GuardProvider, reading Reading, reserves []Reserve, now time.Time) {
	if p.Unknown != "" {
		return
	}
	found := false
	for _, w := range reading.Snapshot.Windows {
		if w.Pool != "" {
			continue
		}
		days := max(w.ResetsAt.Sub(now).Hours(), 1) / 24
		capacity := w.Remaining() / days
		if w.ID == Weekly {
			if r := weeklyReserve(p.Source, *w.ResetsAt, reserves, now); r != nil {
				capacity = (w.Remaining() + 100) / days
				if r.ExpiresAt.Before(*w.ResetsAt) {
					capacity = max(w.Remaining()/days, min(capacity, 100/(w.ResetsAt.Sub(r.ExpiresAt).Hours()/24)))
				}
				p.RefillPercent, p.CountedReserve = 100, r
			}
		}
		if !found || capacity < p.CapacityPerDay {
			p.CapacityPerDay = capacity
			p.CapacityRemainingPercent = w.Remaining()
			p.CapacityResetsAt = w.ResetsAt.UTC().Format(time.RFC3339Nano)
		}
		found = true
	}
}

// calculateModelCapacity is the lower of the provider's capacity and the model
// report's remaining percent per day until its reset, with the same one-hour
// floor. A part that is unknown is left out; without both there is no number.
func calculateModelCapacity(p AssessedProvider, model string, now time.Time) *float64 {
	var capacity *float64
	if p.Unknown == "" {
		c := p.CapacityPerDay
		capacity = &c
	}
	for _, r := range p.Reports {
		if r.Model != model {
			continue
		}
		remaining := 0.0 // a report without remaining is exhausted
		if r.RemainingPercent != nil {
			remaining = *r.RemainingPercent
		}
		if c := remaining / (max(r.ResetsAt.Sub(now).Hours(), 1) / 24); capacity == nil || c < *capacity {
			capacity = &c
		}
	}
	return capacity
}

func weeklyReserve(source Source, reset time.Time, reserves []Reserve, now time.Time) *Reserve {
	var earliest *Reserve
	for _, r := range reserves {
		if !r.valid(now) || r.Provider != source || r.Kind == ReserveModel || r.ExpiresAt.After(reset.Add(time.Duration(MinutesWeekly)*time.Minute)) {
			continue
		}
		if earliest == nil || r.ExpiresAt.Before(earliest.ExpiresAt) {
			copy := r
			earliest = &copy
		}
	}
	return earliest
}
