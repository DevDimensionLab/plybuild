// Package origin is the one rule for who writes in Ply: the registered agent
// and session, the ply loop run, and the Assignments the session holds.
package origin

import "errors"

// Origin is who wrote a record. Every field is optional and left out when
// it is unknown. Project is the Project of the agent's post, which the
// Assignments belong to. Owner says the owner wrote it and stands alone.
type Origin struct {
	Owner       bool     `json:"owner,omitempty"`
	Agent       string   `json:"agent,omitempty"`
	Actor       string   `json:"actor,omitempty"`
	Project     string   `json:"project,omitempty"`
	LoopJob     string   `json:"loop_job,omitempty"`
	LoopRun     string   `json:"loop_run,omitempty"`
	Assignments []string `json:"assignments,omitempty"`
}

// Known is the origin to store with a record, nil when nothing is known.
func (o Origin) Known() *Origin {
	if !o.Owner && o.Agent == "" && o.Actor == "" && o.Project == "" && o.LoopJob == "" && o.LoopRun == "" && len(o.Assignments) == 0 {
		return nil
	}
	return &o
}

// Agent is one post of the agent register.
type Agent struct{ Name, Actor, Project string }

// Surroundings are what Find reads. Actor is the provider:session of this
// process and LoopRun the value of PLY_LOOP_RUN_ID, both empty when unset.
type Surroundings struct {
	Actor   string
	LoopRun string
	// Post reads the post of actor in the agent register; found is false
	// when it has none.
	Post func(actor string) (post Agent, found bool, err error)
	// Run finds the job and Project of a running ply loop run by its ID.
	Run func(id string) (job, project string, found bool, err error)
	// Held lists the IDs of the Assignments actor holds in project; nil
	// leaves them out.
	Held func(project, actor string) ([]string, error)
}

// Found is the origin and the Project of its loop run.
type Found struct {
	Origin
	LoopProject string
}

// Find gives the origin of a write. A run that is not running gives no loop
// fields, a session without a post no agent, and a post without a Project
// no Project and no Assignments. It returns
// what it found together with every error from reading the surroundings.
func Find(s Surroundings) (Found, error) {
	var found Found
	var errs []error
	if s.LoopRun != "" {
		job, project, ok, err := s.Run(s.LoopRun)
		errs = append(errs, err)
		if err == nil && ok {
			found.LoopRun, found.LoopJob, found.LoopProject = s.LoopRun, job, project
		}
	}
	if s.Actor == "" {
		return found, errors.Join(errs...)
	}
	found.Actor = s.Actor
	post, ok, err := s.Post(s.Actor)
	errs = append(errs, err)
	if err != nil || !ok {
		return found, errors.Join(errs...)
	}
	found.Agent, found.Project = post.Name, post.Project
	if s.Held != nil && found.Project != "" {
		held, err := s.Held(found.Project, s.Actor)
		errs = append(errs, err)
		if err == nil && len(held) > 0 {
			found.Assignments = held
		}
	}
	return found, errors.Join(errs...)
}
