package output

import (
	"path"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Mask replaces a secret value.
const Mask = "[secret]"

// Known is text that FAM shows by design, so it stays readable also when a secret has the
// same value.
type Known struct {
	// Paths are the home directories and the project base.
	Paths []string
	// Names identify the machines, for example the user name and the hostname.
	Names []string
}

// Redactor replaces secret values in text. The method depends on where the text comes from:
// String for text that a machine or a script can write, Detail for a detail or a label, and
// Name for the name of a task.
type Redactor struct {
	r      *strings.Replacer
	values []string // The longest first.
	known  Known
}

// NewRedactor returns a redactor for the values. Longer values go first,
// so that a value inside another value does not leave a part of the longer one.
func NewRedactor(values []string, known Known) *Redactor {
	// Also hide the forms in which a value can appear: without its outer spaces (FAM trims
	// output), and with single quotes escaped for a shell ('\'').
	var vs []string
	for _, v := range values {
		vs = append(vs, v)
		if t := strings.TrimSpace(v); t != v && t != "" {
			vs = append(vs, t)
		}
		// Each shell quoting layer replaces ' with '\''; FAM nests up to three layers.
		q := v
		for i := 0; i < 3 && strings.Contains(q, "'"); i++ {
			q = strings.ReplaceAll(q, "'", `'\''`)
			vs = append(vs, q)
		}
	}
	sort.Slice(vs, func(i, j int) bool { return len(vs[i]) > len(vs[j]) })
	r := &Redactor{known: Known{Names: known.Names}}
	for _, p := range known.Paths {
		if p != "" {
			r.known.Paths = append(r.known.Paths, path.Clean(p)) // $HOME can end with a slash.
		}
	}
	var pairs []string
	for _, v := range vs {
		if strings.TrimSpace(v) == "" {
			continue
		}
		r.values = append(r.values, v)
		pairs = append(pairs, v, Mask)
	}
	if len(pairs) > 0 {
		r.r = strings.NewReplacer(pairs...)
	}
	return r
}

// String hides every secret value in s. Use it for text that a machine or a script can write:
// output, errors, and commands.
func (r *Redactor) String(s string) string {
	if r == nil || r.r == nil {
		return s
	}
	return r.r.Replace(s)
}

// Detail hides the secret values in text that can hold a line of a script or of its output: the
// detail of a task, the name of a check, and labels. A known path stays readable when a secret
// is only a part of it, for example the user name in the home directory. A secret that is the
// full path is hidden.
func (r *Redactor) Detail(s string) string {
	if r == nil || r.r == nil {
		return s
	}
	return r.replace(s, spans(s, r.known.Paths, partEnd), false)
}

// Name hides the secret values in the name of a task or a unit: the config can read a secret
// from a file or the environment. The known paths and names stay.
func (r *Redactor) Name(s string) string {
	if r == nil || r.r == nil {
		return s
	}
	return r.replace(s, append(spans(s, r.known.Paths, partEnd), spans(s, r.known.Names, wordEnd)...), true)
}

// span is the part s[from:to] of a text.
type span struct{ from, to int }

// replace is String, but it keeps a value that is inside one of the spans. A value that goes
// over the end of a span is not known text, so it is hidden. full also keeps a value that is
// the full span.
func (r *Redactor) replace(s string, keep []span, full bool) string {
	if len(keep) == 0 {
		return r.r.Replace(s)
	}
	kept := func(from, to int) bool {
		for _, k := range keep {
			if from >= k.from && to <= k.to && (full || to-from < k.to-k.from) {
				return true
			}
		}
		return false
	}
	var b strings.Builder
next:
	for i := 0; i < len(s); {
		for _, v := range r.values {
			if strings.HasPrefix(s[i:], v) && !kept(i, i+len(v)) {
				b.WriteString(Mask)
				i += len(v)
				continue next
			}
		}
		b.WriteByte(s[i])
		i++
	}
	return b.String()
}

// spans finds the texts in s: no letter or digit comes before them, and end accepts the rest of s
// after them.
func spans(s string, texts []string, end func(rest string) bool) []span {
	var out []span
	for _, t := range texts {
		if t == "" {
			continue
		}
		for i := 0; ; {
			j := strings.Index(s[i:], t)
			if j < 0 {
				break
			}
			from, to := i+j, i+j+len(t)
			before, _ := utf8.DecodeLastRuneInString(s[:from])
			if !word(before) && end(s[to:]) {
				out = append(out, span{from, to})
			}
			i = from + 1
		}
	}
	return out
}

// wordEnd is true when rest does not continue a word.
func wordEnd(rest string) bool {
	r, _ := utf8.DecodeRuneInString(rest)
	return !word(r)
}

// partEnd is true when rest does not continue the last part of a path: /home/me is not a part of
// /home/me_old.
func partEnd(rest string) bool {
	return rest == "" || strings.ContainsRune("/ \t\r\n:;,\"'`)]}<>|&", rune(rest[0]))
}

func word(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// Redact hides the secret values in the result. Fields with only facts that FAM shows by design
// (machine names, SSH targets, facts, bundle names) and enumerated fields (status, kind,
// command) do not change, so a secret value such as "error" or the user name cannot change the
// meaning of the result.
func Redact(run *Run, rd *Redactor) {
	run.Error = rd.String(run.Error)
	for i := range run.Machines {
		m := &run.Machines[i]
		m.Error = rd.String(m.Error)
		for j := range m.Warnings {
			m.Warnings[j] = rd.Detail(m.Warnings[j])
		}
		for j := range m.Tasks {
			t := &m.Tasks[j]
			detail := rd.Detail
			if t.Kind == "linger" {
				detail = rd.Name // It names the user, and has no script output.
			}
			if t.Kind != "bundle" { // The name of a skipped bundle.
				t.Name = rd.Name(t.Name)
			}
			t.Detail, t.Error = detail(t.Detail), rd.String(t.Error)
		}
		for j := range m.Restarts {
			m.Restarts[j].Unit, m.Restarts[j].Error = rd.Name(m.Restarts[j].Unit), rd.String(m.Restarts[j].Error)
		}
		for j := range m.Verify {
			v := &m.Verify[j]
			// A check without a name has a line of its script as the name.
			v.Name, v.Output = rd.Detail(v.Name), rd.String(v.Output)
		}
	}
}
