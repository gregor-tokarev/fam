package output

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
)

// Diff is what a plan changes in one file. It holds file content, so it goes only to the text
// output, and never to JSON, TOON, or the run log.
type Diff struct {
	Lines []DiffLine
	// Note replaces the lines when FAM cannot show them, for example for binary content.
	Note string
}

// DiffLine is one line of a diff. Op is '-', '+', '~', ' ', '@' (a position), or '\' (no new line
// at the end of the file).
type DiffLine struct {
	Op   byte
	Text string
}

// diffCap and diffWidth limit the diff of one file. `fam plan --verbose` shows all.
const (
	diffCap   = 20
	diffWidth = 200
)

// RedactDiffs hides the secret values in the diffs. As in a detail, a value that is only a part of a
// known path of rd stays readable, for example the user name in the home directory.
func RedactDiffs(run *Run, values []string, rd *Redactor) {
	diffs := false
	for _, m := range run.Machines {
		diffs = diffs || slices.ContainsFunc(m.Tasks, func(t TaskResult) bool { return t.Diff != nil })
	}
	if !diffs {
		return
	}
	m := &masker{paths: rd.known.Paths}
	seen := map[string]bool{}
	for _, v := range values {
		if strings.TrimSpace(v) == "" {
			continue
		}
		for _, f := range secretForms(v) {
			if !seen[f] && strings.TrimSpace(f) != "" {
				seen[f] = true
				m.texts.add(f)
			}
		}
		for _, u := range []string{v, strings.TrimSpace(v)} {
			if len(u) >= minEncoded {
				m.urls.add(u)
			}
		}
	}
	if len(seen) == 0 {
		return
	}
	for i := range run.Machines {
		for _, t := range run.Machines[i].Tasks {
			if t.Diff == nil {
				continue
			}
			for k, l := range t.Diff.Lines {
				if l.Op != '@' && l.Op != '\\' { // FAM wrote these lines.
					t.Diff.Lines[k].Text = m.mask(l.Text)
				}
			}
		}
	}
}

// masker finds many texts at the same time.
type masker struct {
	texts pairIndex
	urls  pairIndex // values to find in URL-encoded text
	paths []string  // known paths
}

// pairIndex finds texts by their first two bytes.
type pairIndex struct {
	index [1 << 16]int32 // the number of the list in lists, from 1; 0 is no text
	lists [][]string
}

func (m *pairIndex) get(pair int) []string {
	if n := m.index[pair]; n > 0 {
		return m.lists[n-1]
	}
	return nil
}

func (m *pairIndex) add(f string) {
	first, last := pair(f, 0), pair(f, 0)
	if len(f) == 1 {
		last |= 0xff // any second byte
	}
	for p := first; p <= last; p++ {
		if m.index[p] == 0 {
			m.lists = append(m.lists, nil)
			m.index[p] = int32(len(m.lists))
		}
		m.lists[m.index[p]-1] = append(m.lists[m.index[p]-1], f)
	}
}

// pair returns the two bytes of s at i as a number.
func pair(s string, i int) int {
	if i+1 < len(s) {
		return int(s[i])<<8 | int(s[i+1])
	}
	return int(s[i]) << 8
}

// mask hides each byte that is a part of a match. Matches that overlap become one mask: two
// secrets can share text, and then hiding only the first leaves a part of the second.
func (m *masker) mask(s string) string {
	encoded := strings.ContainsAny(s, "%+")
	var b strings.Builder
	done, from, to := 0, 0, 0 // s[from:to] is the open match
	var keep []span
	found := false
	hide := func(i, n int) {
		if n == 0 {
			return
		}
		if !found {
			found = true
			keep = spans(s, m.paths, partEnd)
		}
		if slices.ContainsFunc(keep, func(k span) bool { return i >= k.from && i+n <= k.to && n < k.to-k.from }) {
			return
		}
		if i >= to {
			if to > from {
				b.WriteString(s[done:from] + Mask)
				done = to
			}
			from = i
		}
		to = max(to, i+n)
	}
	for i := 0; i < len(s); i++ {
		for _, f := range m.texts.get(pair(s, i)) {
			if strings.HasPrefix(s[i:], f) {
				hide(i, len(f))
			}
		}
		if !encoded {
			continue
		}
		first, n := urlByte(s[i:])
		if i+n >= len(s) {
			continue
		}
		second, _ := urlByte(s[i+n:])
		for _, a := range spaceToo(first, s[i]) {
			for _, b := range spaceToo(second, s[i+n]) {
				for _, v := range m.urls.get(int(a)<<8 | int(b)) {
					hide(i, urlMatch(s[i:], v))
				}
			}
		}
	}
	if to > from {
		b.WriteString(s[done:from] + Mask)
		done = to
	}
	return b.String() + s[done:]
}

// urlMatch returns the length of the URL-encoded v at the start of s, or 0. Each encoder keeps other
// characters as they are, so each byte of v can be itself or its escape, and a space can also be +.
// Text without an escape is not URL-encoded.
func urlMatch(s, v string) int {
	n, escaped := 0, false
	for i := 0; i < len(v); i++ {
		if n == len(s) {
			return 0
		}
		c, size := urlByte(s[n:])
		space := v[i] == ' ' && s[n] == '+'
		if c != v[i] && !space {
			return 0
		}
		escaped = escaped || space || s[n] == '%' && size == 3
		n += size
	}
	if !escaped {
		return 0
	}
	return n
}

// urlByte returns the first byte of URL-encoded text, and its length in s.
func urlByte(s string) (c byte, size int) {
	switch s[0] {
	case '%':
		if len(s) >= 3 {
			if n, err := strconv.ParseUint(s[1:3], 16, 8); err == nil {
				return byte(n), 3
			}
		}
	case '\'':
		return '\'', quoteLen(s)
	}
	return s[0], 1
}

// spaceToo returns c, and also a space when the text is +.
func spaceToo(c, text byte) []byte {
	if text == '+' {
		return []byte{c, ' '}
	}
	return []byte{c}
}

// quoteLen is the length of the single quote at the start of s, in up to three layers of shell quotes.
func quoteLen(s string) int {
	for _, q := range shellQuotes {
		if strings.HasPrefix(s, q) {
			return len(q)
		}
	}
	return 1
}

// shellQuotes are the forms of ' in three, two, and one layers of single quotes of a shell.
var shellQuotes = func() (out []string) {
	q := "'"
	for range 3 {
		q = strings.ReplaceAll(q, "'", `'\''`)
		out = append([]string{q}, out...)
	}
	return out
}()

// minEncoded is the length of the shortest value that FAM also looks for in XML, systemd, URL, and
// base64 text. These forms of a shorter value are also normal text.
const minEncoded = 6

// replace replaces each first text of a pair with the second. Most values have none of them.
func replace(s string, pairs ...string) string {
	for i := 0; i < len(pairs); i += 2 {
		if strings.Contains(s, pairs[i]) {
			return strings.NewReplacer(pairs...).Replace(s)
		}
	}
	return s
}

// secretForms returns the forms in which a file can hold a value, without the URL-encoded ones. docs/how-fam-works.md lists them.
func secretForms(v string) []string {
	out := []string{v}
	add := func(s ...string) { out = append(out, s...) }
	if t := strings.TrimSpace(v); t != v {
		out = append(secretForms(t), v)
	}
	// A double-quoted shell string, and JSON and TOML.
	plain, htmlSafe := jsonText(v, false), jsonText(v, true)
	add(replace(v, `\`, `\\`, `"`, `\"`, `$`, `\$`, "`", "\\`"), plain, htmlSafe)
	if len(v) >= minEncoded {
		add(encodedForms(v, plain, htmlSafe)...)
	}
	// Each form can be without its outer spaces, and in single quotes of a shell, in up to three
	// layers: env.sh holds JSON so.
	for _, f := range out {
		add(strings.TrimSpace(f))
	}
	for _, q := range out {
		for i := 0; i < 3 && strings.Contains(q, "'"); i++ {
			q = strings.ReplaceAll(q, "'", `'\''`)
			add(q)
		}
	}
	return out
}

// encodedForms returns the forms of v that need minEncoded. plain and htmlSafe are v as in a JSON
// string.
func encodedForms(v, plain, htmlSafe string) (out []string) {
	add := func(s ...string) { out = append(out, s...) }
	// JSON with \u escapes and \/.
	for _, s := range []string{plain, htmlSafe, unicodeEscapes(plain, "%04x"), unicodeEscapes(plain, "%04X")} {
		add(s, strings.ReplaceAll(s, "/", `\/`))
	}
	// XML and HTML. Some programs keep >.
	some := replace(v, "&", "&amp;", "<", "&lt;")
	for _, x := range []string{some, strings.ReplaceAll(some, ">", "&gt;")} {
		xq := strings.ReplaceAll(x, `"`, "&quot;")
		add(x, xq, strings.ReplaceAll(xq, "'", "&apos;"), strings.ReplaceAll(xq, "'", "&#39;"), replace(x, `"`, "&#34;", "'", "&#39;"))
	}
	// systemd: %% for %, and $$ for $ in a command, with and without double quotes.
	for _, s := range []string{v, plain} {
		s = strings.ReplaceAll(s, "%", "%%")
		add(s, strings.ReplaceAll(s, "$", "$$"))
	}
	// Base64 of the value alone, and of a longer text with the value in it, for example user:value.
	// There, the first and the last character can also hold bits of the text around it.
	for _, e := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.RawURLEncoding} {
		add(e.EncodeToString([]byte(v)))
		for skip := 0; skip < 3; skip++ {
			s := e.WithPadding(base64.NoPadding).EncodeToString(append(make([]byte, skip), v...))
			add(s[(skip*8+5)/6 : (skip+len(v))*8/6])
		}
	}
	return out
}

// jsonText is v as in a JSON string, without the outer quotes.
func jsonText(v string, escapeHTML bool) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(escapeHTML)
	if enc.Encode(v) != nil {
		return v
	}
	s := strings.TrimSpace(b.String())
	return s[1 : len(s)-1]
}

// unicodeEscapes writes each character that is not ASCII as \u escapes.
func unicodeEscapes(s, hex string) string {
	var b strings.Builder
	for _, r := range s {
		if r < 0x80 {
			b.WriteRune(r)
			continue
		}
		for _, u := range utf16.Encode([]rune{r}) {
			fmt.Fprintf(&b, `\u`+hex, u)
		}
	}
	return b.String()
}

// diff writes d with indent before each line. full shows all lines.
func (p painter) diff(b *strings.Builder, d *Diff, indent string, full bool) {
	line := func(color, s string) { fmt.Fprintf(b, "%s%s\n", indent, p.paint(color, s)) }
	if d.Note != "" {
		line(dim, d.Note)
	}
	for i, l := range d.Lines {
		if !full && i == diffCap {
			line(dim, fmt.Sprintf("… %s more. In total: %s (fam plan --verbose shows all)", count(len(d.Lines)-i, "line"), d.total()))
			return
		}
		s := printable(l.Text)
		if r := []rune(s); !full && len(r) > diffWidth {
			s = string(r[:diffWidth]) + "…"
		}
		switch l.Op {
		case '-':
			line(red, "-"+s)
		case '+':
			line(green, "+"+s)
		case '~':
			line(green, "~"+s)
		case ' ':
			fmt.Fprintf(b, "%s%s\n", indent, strings.TrimRight(" "+s, " "))
		case '@':
			line(dim, s)
		case '\\':
			line(dim, "\\ "+s)
		}
	}
}

// total counts the changed lines.
func (d *Diff) total() string {
	n := map[byte]int{}
	for _, l := range d.Lines {
		n[l.Op]++
	}
	s := fmt.Sprintf("%d removed, %d added", n['-'], n['+'])
	if n['~'] > 0 {
		s += fmt.Sprintf(", %d with a new value", n['~'])
	}
	return s
}

// printable shows control characters as text, so that a file cannot control the terminal, or show
// its text in another order.
func printable(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\t':
			return r
		case r < 0x20:
			return '␀' + r
		case r == 0x7f:
			return '␡'
		case r > 0x7f && r < 0xa0, r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069,
			r == 0x200e, r == 0x200f, r == 0x061c:
			return '�'
		}
		return r
	}, s)
}
