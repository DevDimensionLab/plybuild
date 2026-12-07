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
			p.CapacityResetsAt = w.ResetsAt.UTC().Format(time.RFC3339)
		}
		found = true
	}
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
