package workspacedef

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// AgentNamePattern is the shared syntax for agent names and profile IDs.
var AgentNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

type Profile struct {
	extensions
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Agents []string `json:"agents"`
}

func (a Agent) SpaceLabel() string {
	if a.Space == "" {
		return a.Name
	}
	return a.Space
}

func (d *Definitions) Profile(id string) (*Profile, error) {
	for i := range d.Profiles {
		if d.Profiles[i].ID == id {
			return &d.Profiles[i], nil
		}
	}
	return nil, fmt.Errorf("profile %q not found", id)
}

func (d *Definitions) SaveProfile(profile Profile) (bool, error) {
	if strings.TrimSpace(profile.ID) == "" || strings.TrimSpace(profile.Name) == "" || profile.Agents == nil {
		return false, fmt.Errorf("profile requires id, name and an agents array")
	}
	if !AgentNamePattern.MatchString(profile.ID) {
		return false, fmt.Errorf("profile id must match %s", AgentNamePattern)
	}
	names := map[string]int{}
	for _, p := range d.Projects {
		for _, a := range p.Agents {
			names[a.Name]++
		}
	}
	seen := map[string]bool{}
	members := []string{}
	for _, name := range profile.Agents {
		switch names[name] {
		case 0:
			return false, fmt.Errorf("unknown agent %q", name)
		case 1:
		default:
			return false, fmt.Errorf("ambiguous agent %q", name)
		}
		if !seen[name] {
			members = append(members, name)
			seen[name] = true
		}
	}
	profile.Agents = members
	if p, err := d.Profile(profile.ID); err == nil {
		if p.Name == profile.Name && slices.Equal(p.Agents, members) {
			return false, nil
		}
		p.Name, p.Agents = profile.Name, members
	} else {
		d.Profiles = append(d.Profiles, profile)
	}
	return true, nil
}

func (d *Definitions) RemoveProfile(id string) (bool, error) {
	i := slices.IndexFunc(d.Profiles, func(p Profile) bool { return p.ID == id })
	if i < 0 {
		return false, fmt.Errorf("profile %q not found", id)
	}
	d.Profiles = slices.Delete(d.Profiles, i, i+1)
	return true, nil
}

func (d *Definitions) renameProfileMember(name, newName string) {
	for _, p := range d.Profiles {
		for i, n := range p.Agents {
			if n == name {
				p.Agents[i] = newName
			}
		}
	}
}

func (d *Definitions) RemoveProfileMember(name string) {
	for i := range d.Profiles {
		p := &d.Profiles[i]
		p.Agents = slices.DeleteFunc(p.Agents, func(n string) bool { return n == name })
	}
}
