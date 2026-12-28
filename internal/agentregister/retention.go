package agentregister

import (
	"fmt"
	"time"
)

func (r Record) GoneBefore(cutoff time.Time) bool {
	return !r.goneSince.IsZero() && r.goneSince.Before(cutoff)
}

func (s Store) WithObservedAbsence(read func() Herdr, apply bool, clean func([]Record)) (map[string]bool, error) {
	changed := map[string]bool{}
	err := s.withLock(func() error {
		records, invalid, err := s.List()
		if err != nil {
			return err
		}
		if len(invalid) > 0 {
			return fmt.Errorf("cannot determine message recipients: %s: %s", invalid[0].File, invalid[0].Error)
		}
		if len(records) == 0 {
			clean(nil)
			return nil
		}
		herdr := read()
		if herdr.Error != "" {
			clean(nil)
			return nil
		}
		bound := Bind(records, herdr.Agents)
		known := map[int]bool{}
		for _, b := range bound {
			for _, index := range b.Indexes {
				known[index] = true
			}
		}
		unboundNames, unboundPanes := map[string]bool{}, map[string]bool{}
		for i, live := range herdr.Agents {
			if !known[i] {
				unboundNames[live.Name] = true
				if live.Pane != "" {
					unboundPanes[live.Pane] = true
				}
			}
		}
		now := s.now().UTC()
		for i, r := range records {
			_, live := bound[r.Actor]
			if r.Project == "" || live || unboundNames[r.Name] || unboundPanes[r.RegisteredPane] {
				records[i].goneSince = time.Time{}
			} else if r.goneSince.IsZero() {
				records[i].goneSince = now
			}
			if records[i].goneSince.Equal(r.goneSince) {
				continue
			}
			changed[r.Actor] = true
			if apply {
				if _, err := s.write(records[i]); err != nil {
					return err
				}
			}
		}
		clean(records)
		return nil
	})
	return changed, err
}
