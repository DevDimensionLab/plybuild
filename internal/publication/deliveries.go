package publication

import "fmt"

func (s Store) ReviewLinks(project string) (keys, titles map[string]string, err error) {
	result, err := s.list(Filter{All: true, Modules: true, Category: ReviewCategory}, true)
	if err != nil {
		return nil, nil, err
	}
	keys = make(map[string]string)
	titles = make(map[string]string)
	for _, v := range result.Items {
		if v.Project != project {
			continue
		}
		key := ReviewKey(v.Run)
		titles[key] = v.Title
		for _, id := range v.Deliveries {
			if previous, found := keys[id]; found && previous != key {
				return nil, nil, &Error{Class: ClassIOError, Detail: fmt.Sprintf("delivery %s belongs to both %s and %s", id, previous, key)}
			}
			keys[id] = key
		}
	}
	return keys, titles, nil
}
