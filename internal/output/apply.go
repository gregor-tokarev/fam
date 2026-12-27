package output

import (
	"fmt"
	"io"
	"strings"
)

// Colors of the short result.
const (
	red    = "31"
	green  = "32"
	yellow = "33"
	bold   = "1"
	dim    = "2"
)

type painter bool

func (p painter) paint(color, s string) string {
	if !p {
		return s
	}
	return "\x1b[" + color + "m" + s + "\x1b[0m"
}

// WriteShort writes the short result of a run for a person: only what changed or will change,
// what failed, and what needs attention. Machines with the same result share one entry.
// WriteText writes all tasks.
func WriteShort(w io.Writer, r *Run, color bool) {
	p := painter(color)
	type entry struct{ mark, names, result, body string }
	var entries []*entry
	seen := map[string]*entry{}
	for i := range r.Machines {
		m := &r.Machines[i]
		mark, result := p.headline(r.Command, m)
		body := p.machine(m)
		key := mark + result + "\n" + body
		if e := seen[key]; e != nil {
			e.names += ", " + m.Name
			continue
		}
		e := &entry{mark, m.Name, result, body}
		seen[key] = e
		entries = append(entries, e)
	}
	for _, e := range entries {
		fmt.Fprintf(w, "%s %s  %s\n%s", e.mark, p.paint(bold, e.names), e.result, e.body)
		if e.body != "" {
			fmt.Fprintln(w)
		}
	}
	if r.Error != "" {
		fmt.Fprintf(w, "%s %s\n", p.paint(red, "✗"), r.Error)
	}
	if n := len(r.Machines); n > 0 {
		c := r.Summary
		bad := 0
		for _, m := range r.Machines {
			if m.Status != "ok" && m.Status != "changed" && m.Status != "changes" {
				bad++
			}
		}
		parts := []string{count(n, "machine")}
		if bad > 0 {
			parts = append(parts, p.paint(red, fmt.Sprintf("%d with problems", bad)))
		}
		switch r.Command {
		case "plan":
			remove := 0
			for i := range r.Machines {
				remove += removals(&r.Machines[i])
			}
			parts = append(parts, planned(c, remove)...)
			parts = append(parts, fmt.Sprintf("%d satisfied", c.Satisfied))
		case "apply":
			parts = append(parts, fmt.Sprintf("%d changed", c.Changed), fmt.Sprintf("%d unchanged", c.Unchanged))
		}
		parts = append(parts, problems(c)...)
		if r.Command != "plan" {
			parts = append(parts, count(c.VerifyOK, "check")+" passed")
		}
		parts = append(parts, r.Duration)
		fmt.Fprintln(w, strings.Join(parts, " · "))
	}
	if r.LogFile != "" {
		fmt.Fprintln(w, p.paint(dim, "Run log: "+r.LogFile))
	}
}

// headline is the mark and the result of a machine in a few words.
func (p painter) headline(command string, m *MachineResult) (mark, result string) {
	parts := planned(m.Counts, removals(m))
	if m.Counts.Changed > 0 {
		parts = append(parts, fmt.Sprintf("%d changed", m.Counts.Changed))
	}
	bad := problems(m.Counts)
	parts = append(parts, bad...)
	switch m.Status {
	case "changes":
		return p.paint(green, "~"), strings.Join(parts, ", ")
	case "ok", "changed":
		if m.Counts.Changed == 0 {
			none := "no changes"
			switch {
			case command == "plan":
				none = "nothing to do"
			case command == "verify" && m.Counts.VerifyOK == 0:
				none = "no checks"
			case command == "verify":
				none = "all checks passed"
			}
			parts = append([]string{none}, parts...)
		}
		return p.paint(green, "✓"), strings.Join(parts, ", ")
	case "conflict":
		return p.paint(yellow, "!"), strings.Join(parts, ", ")
	}
	if len(bad) == 0 {
		parts = append(parts, m.ErrorKind+" error")
	}
	return p.paint(red, "✗"), strings.Join(parts, ", ")
}

// planned names the changes that a plan found. remove is how many of them are removals.
func planned(c Counts, remove int) []string {
	var out []string
	if n := c.Change - remove; n > 0 {
		out = append(out, fmt.Sprintf("%d to change", n))
	}
	if remove > 0 {
		out = append(out, fmt.Sprintf("%d to remove", remove))
	}
	return out
}

// removals is the number of planned changes that remove something.
func removals(m *MachineResult) int {
	n := 0
	for _, t := range m.Tasks {
		if t.Status == "change" && t.Remove {
			n++
		}
	}
	return n
}

// problems names the counts that are not zero and that a person must see.
func problems(c Counts) []string {
	var out []string
	if n := c.Failed + c.Error; n > 0 {
		out = append(out, fmt.Sprintf("%d failed", n))
	}
	if c.Conflict > 0 {
		out = append(out, count(c.Conflict, "conflict"))
	}
	if c.Skipped > 0 {
		out = append(out, fmt.Sprintf("%d skipped", c.Skipped))
	}
	if c.VerifyBad > 0 {
		out = append(out, count(c.VerifyBad, "check")+" failed")
	}
	return out
}

// machine is the part of the result below the headline: one line for each bundle with changes,
// and each problem with its full error.
func (p painter) machine(m *MachineResult) string {
	var b strings.Builder
	line := func(color, mark, s string) { fmt.Fprintf(&b, "    %s %s\n", p.paint(color, mark), s) }
	text := func(s string) {
		for _, l := range strings.Split(s, "\n") {
			if strings.TrimSpace(l) != "" {
				fmt.Fprintf(&b, "        %s\n", l)
			}
		}
	}
	for _, s := range m.Warnings {
		line(yellow, "!", s)
	}
	width := 0
	for _, t := range m.Tasks {
		if t.Status == "changed" || t.Status == "change" {
			width = max(width, len([]rune(groupName(t.Group))))
		}
	}
	for i := 0; i < len(m.Tasks); {
		group := m.Tasks[i].Group
		var changed, change, remove, rest []TaskResult
		for ; i < len(m.Tasks) && m.Tasks[i].Group == group; i++ {
			switch t := m.Tasks[i]; {
			case t.Status == "changed":
				changed = append(changed, t)
			case t.Status == "change" && t.Remove:
				remove = append(remove, t)
			case t.Status == "change":
				change = append(change, t)
			default:
				rest = append(rest, t)
			}
		}
		bundle := func(color, mark string, ts []TaskResult) {
			if len(ts) > 0 {
				line(color, mark, fmt.Sprintf("%-*s  %s", width, groupName(group), changes(ts)))
			}
			for _, t := range ts {
				if t.Diff != nil {
					fmt.Fprintf(&b, "        %s: %s\n", t.Name, t.Detail)
					p.diff(&b, t.Diff, "          ", false)
				}
			}
		}
		bundle(green, "+", changed)
		bundle(green, "~", change)
		bundle(red, "-", remove)
		for _, t := range rest {
			switch {
			case t.Status == "failed" || t.Status == "error" || t.Status == "conflict":
				color, mark := red, "✗"
				if t.Status == "conflict" {
					color, mark = yellow, "!"
				}
				s := groupName(group) + ": " + t.Kind + " " + t.Name
				if t.Detail != "" {
					s += ": " + t.Detail
				}
				line(color, mark, s)
				text(t.Error)
			case t.Status == "skipped" && t.Kind == "bundle":
				line(dim, "-", groupName(group)+": "+t.Detail)
			}
		}
	}
	for _, rs := range m.Restarts {
		if rs.Status == "failed" {
			line(red, "✗", fmt.Sprintf("restart %s (%s)", rs.Unit, rs.Scope))
			text(rs.Error)
		} else {
			line(green, "+", fmt.Sprintf("%s %s (%s)", rs.Status, rs.Unit, rs.Scope))
		}
	}
	for _, v := range m.Verify {
		switch v.Status {
		case "failed":
			line(red, "✗", fmt.Sprintf("%s: check %q: exit code %d (%s, %s)", groupName(v.Bundle), v.Name, v.Code, v.Event, v.Shell))
			text(v.Output)
		case "skipped":
			line(dim, "-", fmt.Sprintf("%s: check %q: %s", groupName(v.Bundle), v.Name, v.Output))
		}
	}
	// The lines above already show each failed check.
	shown := m.ErrorKind == "verify" || m.ErrorKind == "task" && m.Counts.Error > 0
	if m.Error != "" && !shown {
		line(red, "✗", strings.ReplaceAll(m.Error, "\n", "\n      "))
	}
	return b.String()
}

// changes describes the changed or planned tasks of one bundle on one line. Tasks where the detail matters
// keep it. The others become a count when there are two or more of a kind.
func changes(ts []TaskResult) string {
	var out, kinds []string
	byKind := map[string][]TaskResult{}
	verb := "removed "
	if ts[0].Status == "change" {
		verb = "remove "
	}
	for _, t := range ts {
		removes := strings.HasPrefix(t.Detail, "remove")
		if t.Status == "change" {
			removes = t.Remove && t.Kind != "script" // The name of a script tells what it does.
		}
		detailed := strings.Contains(t.Detail, "saves a copy") // Of a file of the user.
		switch t.Kind {
		case "package", "github-release", "service", "linger", "skills":
			detailed = true
		case "merge":
			detailed = detailed || removes // FAM removes keys, not the file.
		}
		if detailed {
			out = append(out, t.Name+": "+t.Detail)
			continue
		}
		kind := t.Kind
		if removes {
			kind = verb + kind
		}
		if byKind[kind] == nil {
			kinds = append(kinds, kind)
		}
		byKind[kind] = append(byKind[kind], t)
	}
	for _, k := range kinds {
		l := byKind[k]
		if len(l) == 1 {
			name, _, _ := strings.Cut(l[0].Name, " (bundle ")
			out = append(out, k+" "+name)
			continue
		}
		if noun, ok := strings.CutPrefix(k, verb); ok {
			out = append(out, verb+count(len(l), noun))
		} else {
			out = append(out, count(len(l), k))
		}
	}
	return strings.Join(out, ", ")
}

func groupName(g string) string { return strings.TrimPrefix(g, "bundle ") }

func count(n int, noun string) string {
	if n != 1 {
		noun += "s"
	}
	return fmt.Sprintf("%d %s", n, noun)
}
