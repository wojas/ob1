package probe

import (
	"fmt"
	"strings"
	"time"
)

// Report has the observations of a run, without conclusions.
type Report struct {
	RunID   string    `json:"run_id"`
	Started time.Time `json:"started"`
	Idle    string    `json:"idle,omitempty"` // the silence of step 13
	// Stopped is why the run ended early, empty for a complete run.
	Stopped string `json:"stopped,omitempty"`
	// Remaining are the paths of the probe that probably still exist.
	Remaining  []string      `json:"remaining,omitempty"`
	Unexpected []string      `json:"unexpected_frames,omitempty"`
	Steps      []*StepReport `json:"steps"`
	Totals     totals        `json:"totals"`
}

type StepReport struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	Status string `json:"status"` // not run, incomplete or done
	Facts  []Fact `json:"facts,omitempty"`
}

// Fact is one observation. Value is text, a number, a yes or no, a literal message,
// or a list of these.
type Fact struct {
	What string `json:"what"`
	// Question is the item in spec/open-questions.md, as section and number.
	Question string `json:"question,omitempty"`
	Value    any    `json:"value"`
}

func newReport(id string, started time.Time, idle time.Duration, steps []step) *Report {
	r := &Report{RunID: id, Started: started.UTC().Truncate(time.Second)}
	if idle > 0 {
		r.Idle = idle.String()
	}
	for i, step := range steps {
		r.Steps = append(r.Steps, &StepReport{Number: i + 1, Title: step.title, Status: "not run"})
	}
	return r
}

func (r *Report) begin(i int) { r.Steps[i].Status = "incomplete" }

func (r *Report) current() *StepReport {
	for _, step := range r.Steps {
		if step.Status == "incomplete" {
			return step
		}
	}
	return nil
}

func (r *Report) end() { r.current().Status = "done" }

// fact records an observation of the current step.
func (p *prober) fact(question string, what string, value any) {
	switch v := value.(type) {
	case *frame:
		value = nil
		if v != nil {
			value = v.shown
		}
	case []*frame:
		list := make([]string, len(v))
		for i, f := range v {
			list[i] = f.String()
		}
		value = list
	}
	step := p.report.current()
	step.Facts = append(step.Facts, Fact{What: what, Question: question, Value: value})
}

func (r *Report) json() ([]byte, error) {
	return encodeJSON(r)
}

func (r *Report) markdown() string {
	var out strings.Builder
	fmt.Fprintf(&out, "# Probe run %s\n\nStarted %s", r.RunID, r.Started.Format(time.RFC3339))
	if r.Idle != "" {
		fmt.Fprintf(&out, ", silence in step 13: %s", r.Idle)
	}
	out.WriteString(".\n")
	if r.Stopped == "" {
		out.WriteString("The run went through all steps.\n")
	} else {
		fmt.Fprintf(&out, "\n**The run stopped early:** %s\n", inline(r.Stopped))
	}
	if len(r.Remaining) != 0 {
		out.WriteString("\n## Paths that probably still exist\n\nRemove them with `ob1-probe cleanup`.\n\n")
		for _, path := range r.Remaining {
			fmt.Fprintf(&out, "- %s\n", inline(path))
		}
	}
	for _, step := range r.Steps {
		fmt.Fprintf(&out, "\n## Step %d: %s\n\n", step.Number, step.Title)
		if step.Status != "done" {
			fmt.Fprintf(&out, "Status: %s\n\n", step.Status)
		}
		for _, fact := range step.Facts {
			out.WriteString("- " + fact.What)
			if fact.Question != "" {
				fmt.Fprintf(&out, " (question %s)", fact.Question)
			}
			list, ok := fact.Value.([]string)
			switch {
			case ok && len(list) == 0:
				out.WriteString(": none\n")
			case ok:
				out.WriteString(":\n")
				for i, item := range list {
					fmt.Fprintf(&out, "  %d. %s\n", i+1, inline(item))
				}
			default:
				out.WriteString(": " + show(fact.Value) + "\n")
			}
		}
	}
	if len(r.Unexpected) != 0 {
		out.WriteString("\n## Frames that no request asked for\n\n")
		for _, text := range r.Unexpected {
			fmt.Fprintf(&out, "- %s\n", inline(text))
		}
	}
	t := r.Totals
	fmt.Fprintf(&out, "\n## Totals\n\n- connections: %d\n- messages sent: %d\n- messages received: %d\n- bytes of file bodies sent: %d\n- bytes of file bodies received: %d\n- duration: %.1f s\n",
		t.Connections, t.MessagesSent, t.MessagesReceived, t.BytesSent, t.BytesReceived, t.Seconds)
	return out.String()
}

func show(value any) string {
	switch value := value.(type) {
	case nil:
		return "nothing received"
	case bool:
		if value {
			return "yes"
		}
		return "no"
	case string:
		return value
	}
	body, err := encodeJSON(value)
	if err != nil {
		return err.Error()
	}
	return inline(string(body))
}

// inline formats text as Markdown code, whatever is in it.
func inline(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	fence := "`"
	for strings.Contains(text, fence) {
		fence += "`"
	}
	if len(fence) > 1 {
		return fence + " " + text + " " + fence
	}
	return fence + text + fence
}
