package publication

import "fmt"

func (s Store) ReviewDeliveryKeys(project string) (map[string]string, error) {
	result, err := s.list(Filter{All: true, Modules: true, Category: ReviewCategory}, true)
	if err != nil {
		return nil, err
	}
	keys := make(map[string]string)
	for _, v := range result.Items {
		if v.Project != project {
			continue
		}
		key := ReviewKey(v.Run)
		for _, id := range v.Deliveries {
			if previous, found := keys[id]; found && previous != key {
				return nil, &Error{Class: ClassIOError, Detail: fmt.Sprintf("delivery %s belongs to both %s and %s", id, previous, key)}
			}
			keys[id] = key
		}
	}
	return keys, nil
}
