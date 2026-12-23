package store

// StageAgent is one stage slot of a project: the model that does that stage ("": none, the
// stage isn't used) and its reasoning effort ("": the project's default effort when the model
// takes it, else the model's own).
type StageAgent struct {
	Model  string `json:"model"`
	Effort string `json:"effort"`
}

// Stages are a project's stage agents. Every slot is none until the user sets it: nothing
// stands in for an unset one.
type Stages struct {
	Planner  StageAgent `json:"planner"`
	Advisor  StageAgent `json:"advisor"`
	Tester   StageAgent `json:"tester"`
	Reviewer StageAgent `json:"reviewer"`
}

// StageNames are the slots' names, in the order the stages run and the apps show them.
var StageNames = []string{"planner", "advisor", "tester", "reviewer"}

// Slot is the slot of that name (nil: no such stage).
func (s *Stages) Slot(name string) *StageAgent {
	switch name {
	case "planner":
		return &s.Planner
	case "advisor":
		return &s.Advisor
	case "tester":
		return &s.Tester
	case "reviewer":
		return &s.Reviewer
	}
	return nil
}
