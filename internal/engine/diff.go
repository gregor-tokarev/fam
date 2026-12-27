package engine

import (
	"bytes"
	"context"
	"encoding"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/gregor-tokarev/fam/internal/output"
	"github.com/gregor-tokarev/fam/internal/secrets"
	"github.com/gregor-tokarev/fam/internal/transport"
)

// diffContext is the number of unchanged lines around a change.
const diffContext = 3

// removed is the wanted digest of a file that FAM removes: no file has it.
const removed = "removed"

// stat returns the state of a file whose content must have the digest want. A plan also gets the
// content of a file with another digest, in the same round trip.
func (e *Env) stat(ctx context.Context, p string, sudo bool, want string) (transport.FileInfo, error) {
	if e.Diff {
		return e.T.StatContent(ctx, p, sudo, want)
	}
	return e.T.Stat(ctx, p, sudo)
}

// specStat is the request of stat for the first connection.
func (e *Env) specStat(sudo bool, p, want string) transport.SpecReq {
	r := specStat(sudo, p)
	if e.Diff {
		r.Want, r.Limit = want, transport.MaxContent
	}
	return r
}

// statDiff compares the file that stat found with the new content. nil means no file.
func (e *Env) statDiff(p string, fi transport.FileInfo, content []byte) *output.Diff {
	switch {
	case !e.Diff:
		return nil
	case fi.Type == "file" && fi.SHA256 == sha(content) && content != nil:
		return &output.Diff{} // Only the mode is different.
	case fi.Size > transport.MaxContent || len(content) > transport.MaxContent:
		return &output.Diff{Note: fmt.Sprintf("too large to show (%s)", sizes(fi.Exists, fi.Size, content))}
	case p == e.Home(secretsFile):
		return secretsDiff(fi.Data, content)
	}
	return e.contentDiff(fi.Data, content)
}

// contentDiff compares the content of a file with the new content. nil means no file.
func (e *Env) contentDiff(old, content []byte) *output.Diff {
	if !e.Diff {
		return nil
	}
	if binary(old) || binary(content) {
		return &output.Diff{Note: fmt.Sprintf("not text (%s)", sizes(old != nil, int64(len(old)), content))}
	}
	return linesDiff(splitLines(old), splitLines(content), diffContext)
}

// linesDiff is diffLines with a note when the comparison is not complete.
func linesDiff(a, b []string, around int) *output.Diff {
	// Each comparison can need some MB, and the checks run at the same time.
	comparing.Lock()
	defer comparing.Unlock()
	lines, full := diffLines(a, b, around)
	d := &output.Diff{Lines: lines}
	if !full {
		d.Note = "too many changes to compare line by line: unchanged lines can also show as removed and added"
	}
	return d
}

var comparing sync.Mutex

func binary(b []byte) bool { return bytes.IndexByte(b, 0) >= 0 || !utf8.Valid(b) }

func sizes(exists bool, size int64, content []byte) string {
	switch {
	case !exists:
		return fmt.Sprintf("%d bytes", len(content))
	case content == nil:
		return fmt.Sprintf("%d bytes", size)
	}
	return fmt.Sprintf("%d -> %d bytes", size, len(content))
}

// secretsDiff compares secrets files by name. It never holds a value.
func secretsDiff(old, content []byte) *output.Diff {
	before, err := secrets.Parse(old)
	if err != nil {
		return &output.Diff{Note: "the file on the machine is not a valid secrets file, so FAM cannot compare the names"}
	}
	after, err := secrets.Parse(content)
	if err != nil {
		return &output.Diff{Note: "not shown: it can hold secrets"}
	}
	was, is := map[string]string{}, map[string]string{}
	for _, s := range before {
		was[s.Name] = s.Value
	}
	names := before
	for _, s := range after {
		is[s.Name] = s.Value
		if _, ok := was[s.Name]; !ok {
			names = append(names, s)
		}
	}
	d := &output.Diff{}
	add := func(op byte, text string) { d.Lines = append(d.Lines, output.DiffLine{Op: op, Text: text}) }
	for _, name := range secrets.Names(names) {
		o, had := was[name]
		n, has := is[name]
		switch {
		case !has:
			add('-', name)
		case !had:
			add('+', name)
		case o != n:
			add('~', name+" (new value)")
		}
	}
	if len(d.Lines) == 0 && old != nil && content != nil {
		d.Note = "same names and values, only the form of the file is different"
	}
	return d
}

// keyLines writes a line for each key of doc that is also in keys.
func keyLines(doc, keys *omap, prefix string, out *[]string) {
	for _, k := range keys.keys {
		v, ok := doc.get(k)
		if !ok {
			continue
		}
		sub, isMap := keys.vals[k].(*omap)
		if m, ok := v.(*omap); ok && isMap && len(sub.keys) > 0 {
			keyLines(m, sub, prefix+k+".", out)
			continue
		}
		*out = append(*out, prefix+k+" = "+valueText(v)+"\n")
	}
}

// valueText writes a value on one line as JSON. A TOML date or time has no quotes, so that it is
// different from a string.
func valueText(v any) string {
	var parts []string
	switch x := v.(type) {
	case *omap:
		for _, k := range x.keys {
			parts = append(parts, valueText(k)+": "+valueText(x.vals[k]))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case []any:
		for _, e := range x {
			parts = append(parts, valueText(e))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case encoding.TextMarshaler:
		if b, err := x.MarshalText(); err == nil {
			return string(b)
		}
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if enc.Encode(v) != nil {
		return fmt.Sprint(v)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// splitLines splits text into lines that keep their new line.
func splitLines(b []byte) []string {
	lines := strings.SplitAfter(string(b), "\n")
	return lines[:len(lines)-1+min(1, len(lines[len(lines)-1]))]
}

// diffLines returns the changed lines with `around` unchanged lines on each side, and a position
// line before each part. A negative `around` leaves out both. full is false when the texts have too
// many differences to find all equal lines.
func diffLines(a, b []string, around int) (out []output.DiffLine, full bool) {
	if len(a) == 0 || len(b) == 0 {
		around = -1 // The whole file.
	}
	type edit struct {
		op   byte
		text string
		i, j int // the lines of a and b before this edit
	}
	var edits []edit
	i, j := 0, 0
	add := func(op byte, text string) {
		edits = append(edits, edit{op, text, i, j})
		if op != '+' {
			i++
		}
		if op != '-' {
			j++
		}
	}
	equal, full := matches(a, b)
	for _, m := range append(equal, [2]int{len(a), len(b)}) {
		for i < m[0] {
			add('-', a[i])
		}
		for j < m[1] {
			add('+', b[j])
		}
		if i < len(a) {
			add(' ', a[i])
		}
	}
	for from := 0; from < len(edits); {
		if edits[from].op == ' ' {
			from++
			continue
		}
		// A part goes on while the next change is near enough to share its unchanged lines.
		end := from + 1
		for k := end; k < len(edits) && k-end <= 2*max(around, 0); k++ {
			if edits[k].op != ' ' {
				end = k + 1
			}
		}
		lo, hi := max(0, from-max(around, 0)), min(len(edits), end+max(around, 0))
		if around >= 0 {
			la, lb := 0, 0
			for _, e := range edits[lo:hi] {
				if e.op != '+' {
					la++
				}
				if e.op != '-' {
					lb++
				}
			}
			// An empty side has the number of the line before it.
			out = append(out, output.DiffLine{Op: '@', Text: fmt.Sprintf("@@ -%d,%d +%d,%d @@", edits[lo].i+min(la, 1), la, edits[lo].j+min(lb, 1), lb)})
		}
		for _, e := range edits[lo:hi] {
			text, ok := strings.CutSuffix(e.text, "\n")
			out = append(out, output.DiffLine{Op: e.op, Text: text})
			if !ok {
				out = append(out, output.DiffLine{Op: '\\', Text: "No newline at end of file"})
			}
		}
		from = end
	}
	return out, full
}

// maxEdits limits the work and the memory of matches (4 bytes * maxEdits² / 2).
const maxEdits = 2000

// matches returns the pairs of equal lines of a shortest edit script (Myers). After maxEdits it
// returns only the equal lines at the start and the end, and full is false.
func matches(a, b []string) (out [][2]int, full bool) {
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		out = append(out, [2]int{pre, pre})
		pre++
	}
	n, m := len(a), len(b)
	for n > pre && m > pre && a[n-1] == b[m-1] {
		n--
		m--
		out = append(out, [2]int{n, m})
	}
	x, y := a[pre:n], b[pre:m]
	// far[d][(k+d)/2] is the furthest line of x on the diagonal k after d edits.
	var far [][]int32
	get := func(d, k int) int {
		if d < 0 || k < -d || k > d {
			return -1
		}
		return int(far[d][(k+d)/2])
	}
	// start is the line of x where the edit d on the diagonal k ends.
	start := func(d, k int) (i, prev int) {
		if d == 0 {
			return 0, 0
		}
		i, prev = -1, k+1
		if ins := get(d-1, k+1); ins >= 0 && ins-k <= len(y) {
			i = ins
		}
		if del := get(d-1, k-1) + 1; del > i && del > 0 && del <= len(x) {
			i, prev = del, k-1
		}
		return i, prev
	}
	found := false
	for d := 0; len(x) > 0 && len(y) > 0 && d <= maxEdits && !found; d++ {
		row := make([]int32, d+1)
		for k := range row {
			row[k] = -1
		}
		far = append(far, row)
		for k := -d; k <= d; k += 2 {
			i, _ := start(d, k)
			if i < 0 {
				continue
			}
			for i < len(x) && i-k < len(y) && x[i] == y[i-k] {
				i++
			}
			row[(k+d)/2] = int32(i)
			if i == len(x) && i-k == len(y) {
				found = true
				break
			}
		}
	}
	if found {
		k := len(x) - len(y)
		for d := len(far) - 1; d >= 0; d-- {
			from, prev := start(d, k)
			for i := get(d, k) - 1; i >= from; i-- {
				out = append(out, [2]int{pre + i, pre + i - k})
			}
			k = prev
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] })
	return out, found || len(x) == 0 || len(y) == 0
}
