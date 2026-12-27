package output

import (
	"fmt"
	"io"
	"strings"
)

// Prototype layouts for the comparison in the pull request.

// WriteApplyList is layout B: each changed task on its own line, machine by machine.
func WriteApplyList(w io.Writer, r *Run, color bool) {
	p := painter(color)
	for i := range r.Machines {
		m := &r.Machines[i]
		mark, result := p.headline(m)
		fmt.Fprintf(w, "%s %s  %s, %d unchanged, %s passed\n", mark, p.paint(bold, m.Name), result, m.Counts.Unchanged, count(m.Counts.VerifyOK, "check"))
		only := *m
		only.Tasks = nil
		group := ""
		for _, t := range m.Tasks {
			if t.Status == "changed" {
				if t.Group != group {
					group = t.Group
					fmt.Fprintf(w, "    %s\n", groupName(group))
				}
				s := t.Kind + " " + t.Name
				if t.Detail != "" {
					s += ": " + t.Detail
				}
				fmt.Fprintf(w, "      %s %s\n", p.paint(green, "+"), s)
			} else {
				only.Tasks = append(only.Tasks, t)
			}
		}
		io.WriteString(w, p.machine(&only))
	}
	p.footer(w, r)
}

// WriteApplyTable is layout C: a table of the machines, then the changes and the problems.
func WriteApplyTable(w io.Writer, r *Run, color bool) {
	p := painter(color)
	width := len("MACHINE")
	for _, m := range r.Machines {
		width = max(width, len(m.Name))
	}
	fmt.Fprintln(w, p.paint(dim, fmt.Sprintf("  %-*s  %7s  %9s  %6s  %7s  %9s", width, "MACHINE", "CHANGED", "UNCHANGED", "FAILED", "SKIPPED", "CHECKS")))
	type row struct {
		text string
		on   []string
	}
	var ch, bad []*row
	add := func(rows *[]*row, text, machine string) {
		for _, x := range *rows {
			if x.text == text {
				x.on = append(x.on, machine)
				return
			}
		}
		*rows = append(*rows, &row{text, []string{machine}})
	}
	for i := range r.Machines {
		m := &r.Machines[i]
		mark, _ := p.headline(m)
		c := m.Counts
		fmt.Fprintf(w, "%s %-*s  %7d  %9d  %6d  %7d  %9s\n", mark, width, m.Name, c.Changed, c.Unchanged, c.Failed+c.Error+c.Conflict, c.Skipped, fmt.Sprintf("%d/%d", c.VerifyOK, c.VerifyOK+c.VerifyBad))
		only := *m
		only.Tasks = nil
		for _, t := range m.Tasks {
			if t.Status == "changed" {
				add(&ch, groupName(t.Group)+": "+changes([]TaskResult{t}), m.Name)
			} else {
				only.Tasks = append(only.Tasks, t)
			}
		}
		if s := p.machine(&only); s != "" {
			add(&bad, s, m.Name)
		}
	}
	on := func(l []string) string {
		if len(l) == len(r.Machines) && len(l) > 1 {
			return "all machines"
		}
		return strings.Join(l, ", ")
	}
	if len(ch) > 0 {
		fmt.Fprintln(w, "\n"+p.paint(bold, "Changes"))
		for _, x := range ch {
			fmt.Fprintf(w, "  %s %s  %s\n", p.paint(green, "+"), x.text, p.paint(dim, "["+on(x.on)+"]"))
		}
	}
	if len(bad) > 0 {
		fmt.Fprintln(w, "\n"+p.paint(bold, "Problems"))
		for _, x := range bad {
			fmt.Fprintf(w, "  %s\n%s", on(x.on), x.text)
		}
	}
	fmt.Fprintln(w)
	p.footer(w, r)
}

func (p painter) footer(w io.Writer, r *Run) {
	if r.Error != "" {
		fmt.Fprintf(w, "%s %s\n", p.paint(red, "✗"), r.Error)
	}
	c := r.Summary
	parts := append([]string{count(len(r.Machines), "machine"), fmt.Sprintf("%d changed", c.Changed), fmt.Sprintf("%d unchanged", c.Unchanged)}, problems(c)...)
	fmt.Fprintln(w, strings.Join(append(parts, count(c.VerifyOK, "check")+" passed", r.Duration), " · "))
	if r.LogFile != "" {
		fmt.Fprintln(w, p.paint(dim, "Run log: "+r.LogFile))
	}
}
