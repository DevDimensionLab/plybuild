package plan

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// StepChange is what SetStep changes in one step. Nil and empty fields keep
// the step's value; at least one change is required.
type StepChange struct {
	Status         *string
	NextAction     *string
	ResultAppend   string     // added to result on a new line; creates result when empty
	Attention      *Attention // replaces the step's attention
	ClearAttention bool       // removes the step's attention
}

func (c StepChange) empty() bool {
	return c.Status == nil && c.NextAction == nil && c.ResultAppend == "" && c.Attention == nil && !c.ClearAttention
}

// SetStep changes one step of the latest plan and stores the result as the
// next revision with the same checks as Update. Reading, changing and writing
// happen under the plans lock, so a concurrent writer cannot be lost and no
// revision is needed.
func (s Store) SetStep(id, stepID string, change StepChange, actor, reason string) (View, error) {
	switch {
	case !idPattern.MatchString(id):
		return View{}, invalidArguments("invalid plan id")
	case !stepIDPattern.MatchString(stepID):
		return View{}, invalidArguments("step id must match [a-z][a-z0-9_-]{0,63}")
	case change.empty():
		return View{}, invalidArguments("at least one step change is required")
	case change.Attention != nil && change.ClearAttention:
		return View{}, invalidArguments("attention cannot be both set and cleared")
	case change.ResultAppend != "" && !validBlock(change.ResultAppend, true, 0):
		return View{}, invalidArguments("result to append must be non-blank text")
	}
	if err := s.checkWriter(actor, reason); err != nil {
		return View{}, err
	}
	return s.locked(false, func() (View, error) {
		d, err := s.read(id)
		if err != nil {
			return View{}, err
		}
		p := d.Plan
		p.Steps = append([]Step(nil), d.Plan.Steps...)
		i := stepIndex(p.Steps, stepID)
		if i < 0 {
			return View{}, &Error{Class: ClassNotFound, Detail: fmt.Sprintf("%s has no step %s", id, stepID)}
		}
		change.apply(&p.Steps[i])
		// The changed plan goes through the snapshot checks of Update, its size limit included.
		snapshot, err := encodeSnapshot(p)
		if err != nil {
			return View{}, ioError("encode "+id, err, nothingWritten)
		}
		checked, err := s.checkWrite(snapshot, actor, reason)
		if err != nil {
			return View{}, err
		}
		return s.write(d, checked, actor, reason)
	})
}

func (c StepChange) apply(step *Step) {
	if c.Status != nil {
		step.Status = *c.Status
	}
	if c.NextAction != nil {
		step.NextAction = *c.NextAction
	}
	if c.ResultAppend != "" {
		if step.Result != "" {
			step.Result += "\n"
		}
		step.Result += c.ResultAppend
	}
	if c.Attention != nil {
		attention := *c.Attention
		step.Attention = &attention
	}
	if c.ClearAttention {
		step.Attention = nil
	}
}

func stepIndex(steps []Step, id string) int {
	for i, step := range steps {
		if step.ID == id {
			return i
		}
	}
	return -1
}

func encodeSnapshot(p Plan) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(p); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}
