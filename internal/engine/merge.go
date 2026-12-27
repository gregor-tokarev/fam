package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/apple/pkl-go/pkl"
	"github.com/gregor-tokarev/fam/internal/output"
	"github.com/gregor-tokarev/fam/internal/transport"
	"github.com/pelletier/go-toml/v2"
)

// omap is a JSON or TOML table that keeps the order of its keys.
type omap struct {
	keys []string
	vals map[string]any
}

func newOmap() *omap { return &omap{vals: map[string]any{}} }

func (m *omap) get(k string) (any, bool) { v, ok := m.vals[k]; return v, ok }

func (m *omap) set(k string, v any) {
	if _, ok := m.vals[k]; !ok {
		m.keys = append(m.keys, k)
	}
	m.vals[k] = v
}

func (m *omap) del(k string) {
	if _, ok := m.vals[k]; !ok {
		return
	}
	delete(m.vals, k)
	for i, key := range m.keys {
		if key == k {
			m.keys = append(m.keys[:i], m.keys[i+1:]...)
			break
		}
	}
}

// --- conversion from Pkl ---

// fromPkl converts a value of a Pkl Dynamic object into omap, []any, and scalars.
func fromPkl(v any) (any, error) {
	switch x := v.(type) {
	case pkl.Object:
		return objectFromPkl(&x)
	case *pkl.Object:
		return objectFromPkl(x)
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			c, err := fromPkl(e)
			if err != nil {
				return nil, err
			}
			out[i] = c
		}
		return out, nil
	case map[any]any:
		m := newOmap()
		keys := make([]string, 0, len(x))
		conv := map[string]any{}
		for k, e := range x {
			ks := fmt.Sprint(k)
			keys = append(keys, ks)
			conv[ks] = e
		}
		sort.Strings(keys)
		for _, k := range keys {
			c, err := fromPkl(conv[k])
			if err != nil {
				return nil, err
			}
			m.set(k, c)
		}
		return m, nil
	case map[string]any:
		m := newOmap()
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			c, err := fromPkl(x[k])
			if err != nil {
				return nil, err
			}
			m.set(k, c)
		}
		return m, nil
	case int:
		return int64(x), nil
	case int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64:
		var n int64
		fmt.Sscan(fmt.Sprint(x), &n)
		return n, nil
	case float32:
		return float64(x), nil
	case string, bool, float64, nil:
		return x, nil
	default:
		return nil, fmt.Errorf("Merge cannot write a value of type %T", v)
	}
}

func objectFromPkl(o *pkl.Object) (any, error) {
	if len(o.Properties) == 0 && len(o.Entries) == 0 && len(o.Elements) > 0 {
		return fromPkl(o.Elements)
	}
	if len(o.Elements) > 0 {
		return nil, fmt.Errorf("an object has both keys and list elements. A JSON, TOML, or YAML value is either an object or a list")
	}
	m := newOmap()
	pm, err := fromPkl(o.Properties)
	if err != nil {
		return nil, err
	}
	em, err := fromPkl(o.Entries)
	if err != nil {
		return nil, err
	}
	for _, src := range []*omap{pm.(*omap), em.(*omap)} {
		for _, k := range src.keys {
			m.set(k, src.vals[k])
		}
	}
	return m, nil
}

// --- JSON with key order ---

func parseJSON(data []byte) (*omap, error) {
	if len(bytes.TrimSpace(data)) == 0 {
		return newOmap(), nil
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	v, err := decodeJSON(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("extra data after the JSON value")
	}
	m, ok := v.(*omap)
	if !ok {
		return nil, fmt.Errorf("the JSON file is not an object")
	}
	return m, nil
}

// parseJSONC also accepts comments, and trailing commas when commas is true. lossy reports that the
// file has them, so a rewrite loses them.
func parseJSONC(data []byte, commas bool) (m *omap, lossy bool, err error) {
	if m, err = parseJSON(data); err == nil {
		return m, false, nil
	}
	m, err = parseJSON(stripJSONC(data, commas))
	return m, true, err
}

// stripJSONC blanks comments, and trailing commas when commas is true, outside strings.
func stripJSONC(data []byte, commas bool) []byte {
	out := bytes.Clone(data)
	comma := -1     // a comma with a value before it, and only space and comments after it
	prev := byte(0) // the last byte that is not space or a comment
	for i := 0; i < len(out); i++ {
		switch c := out[i]; {
		case c == '"':
			comma, prev = -1, c
			for i++; i < len(out) && out[i] != '"'; i++ {
				if out[i] == '\\' {
					i++
				}
			}
		case c == '/' && i+1 < len(out) && (out[i+1] == '/' || out[i+1] == '*'):
			end, n := []byte("\n"), 0
			if out[i+1] == '*' {
				end, n = []byte("*/"), 2
			}
			j := bytes.Index(out[i+2:], end)
			if j < 0 {
				if n > 0 {
					return out // an open comment: the parser reports it
				}
				j = len(out) - i - 2
			}
			stop := i + 2 + j + n
			for ; i < stop; i++ {
				out[i] = ' '
			}
			i--
		case c == ',':
			comma = i
			if prev == '{' || prev == '[' || prev == ',' {
				comma = -1
			}
			prev = c
		case c == '}' || c == ']':
			if commas && comma >= 0 {
				out[comma] = ' '
			}
			comma, prev = -1, c
		case c != ' ' && c != '\t' && c != '\n' && c != '\r':
			comma, prev = -1, c
		}
	}
	return out
}

func decodeJSON(dec *json.Decoder) (any, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			m := newOmap()
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				v, err := decodeJSON(dec)
				if err != nil {
					return nil, err
				}
				m.set(kt.(string), v)
			}
			_, err := dec.Token()
			return m, err
		case '[':
			var out []any
			for dec.More() {
				v, err := decodeJSON(dec)
				if err != nil {
					return nil, err
				}
				out = append(out, v)
			}
			_, err := dec.Token()
			if out == nil {
				out = []any{}
			}
			return out, err
		}
	case json.Number:
		if n, err := t.Int64(); err == nil {
			return n, nil
		}
		f, err := t.Float64()
		return f, err
	}
	return tok, nil
}

func writeJSON(buf *bytes.Buffer, v any, indent string) error {
	switch x := v.(type) {
	case *omap:
		if len(x.keys) == 0 {
			buf.WriteString("{}")
			return nil
		}
		buf.WriteString("{\n")
		for i, k := range x.keys {
			kb, _ := json.Marshal(k)
			buf.WriteString(indent + "  ")
			buf.Write(kb)
			buf.WriteString(": ")
			if err := writeJSON(buf, x.vals[k], indent+"  "); err != nil {
				return err
			}
			if i < len(x.keys)-1 {
				buf.WriteString(",")
			}
			buf.WriteString("\n")
		}
		buf.WriteString(indent + "}")
	case []any:
		if len(x) == 0 {
			buf.WriteString("[]")
			return nil
		}
		buf.WriteString("[\n")
		for i, e := range x {
			buf.WriteString(indent + "  ")
			if err := writeJSON(buf, e, indent+"  "); err != nil {
				return err
			}
			if i < len(x)-1 {
				buf.WriteString(",")
			}
			buf.WriteString("\n")
		}
		buf.WriteString(indent + "]")
	default:
		enc := json.NewEncoder(buf)
		enc.SetEscapeHTML(false)
		var tmp bytes.Buffer
		enc = json.NewEncoder(&tmp)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(x); err != nil {
			return err
		}
		buf.Write(bytes.TrimRight(tmp.Bytes(), "\n"))
	}
	return nil
}

// --- TOML ---

func parseTOML(data []byte) (*omap, error) {
	var m map[string]any
	if err := toml.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return fromTOML(m).(*omap), nil
}

// fromTOML converts a decoded TOML value. Dates and times stay as they are.
func fromTOML(v any) any {
	switch x := v.(type) {
	case map[string]any:
		m := newOmap()
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			m.set(k, fromTOML(x[k]))
		}
		return m
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = fromTOML(e)
		}
		return out
	case int:
		return int64(x)
	}
	return v
}

func toPlain(v any) any {
	switch x := v.(type) {
	case *omap:
		out := make(map[string]any, len(x.keys))
		for _, k := range x.keys {
			out[k] = toPlain(x.vals[k])
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = toPlain(e)
		}
		return out
	}
	return v
}

// --- merge ---

func mergeInto(dst *omap, src *omap, prefix string, changed *[]string) {
	for _, k := range src.keys {
		sv := src.vals[k]
		dv, ok := dst.get(k)
		key := prefix + k
		if sm, isMap := sv.(*omap); isMap {
			dm, dIsMap := dv.(*omap)
			if !ok || !dIsMap {
				dm = newOmap()
				dst.set(k, dm)
			}
			mergeInto(dm, sm, key+".", changed)
			if (!ok || !dIsMap) && len(sm.keys) == 0 {
				*changed = append(*changed, key)
			}
			continue
		}
		if !ok || !equalValues(dv, sv) {
			dst.set(k, sv)
			*changed = append(*changed, key)
		}
	}
}

func removeFrom(dst *omap, src *omap, prefix string, removed *[]string) {
	for _, k := range src.keys {
		dv, ok := dst.get(k)
		if !ok {
			continue
		}
		key := prefix + k
		if sm, isMap := src.vals[k].(*omap); isMap {
			if dm, dIsMap := dv.(*omap); dIsMap {
				removeFrom(dm, sm, key+".", removed)
				if len(dm.keys) == 0 {
					dst.del(k)
				}
				continue
			}
		}
		dst.del(k)
		*removed = append(*removed, key)
	}
}

func equalValues(a, b any) bool {
	switch x := a.(type) {
	case *omap:
		y, ok := b.(*omap)
		if !ok || len(x.keys) != len(y.keys) {
			return false
		}
		for _, k := range x.keys {
			yv, ok := y.vals[k]
			if !ok || !equalValues(x.vals[k], yv) {
				return false
			}
		}
		return true
	case []any:
		y, ok := b.([]any)
		if !ok || len(x) != len(y) {
			return false
		}
		for i := range x {
			if !equalValues(x[i], y[i]) {
				return false
			}
		}
		return true
	case int64:
		switch y := b.(type) {
		case int64:
			return x == y
		case float64:
			return float64(x) == y
		}
		return false
	case float64:
		switch y := b.(type) {
		case int64:
			return x == float64(y)
		case float64:
			return x == y
		}
		return false
	default:
		return fmt.Sprintf("%T:%v", a, a) == fmt.Sprintf("%T:%v", b, b)
	}
}

// MergeTask merges keys into a JSON or TOML file. The format "json-comments" is JSON of a tool that
// accepts comments, and "jsonc" also accepts trailing commas. FAM writes plain JSON, so it first
// saves a copy of a file with comments.
type MergeTask struct {
	base
	Path   string
	Format string
	Values *omap
	Mode   os.FileMode
	Absent bool
	Label  string
	units  []Unit
	// From the last check that found a difference: added holds the keys that the file did not have,
	// and same the keys that had the value of the config already.
	added, same [][]string
	// own holds the keys that a removal with orphan can remove.
	own []recordedKey
}

// Kind implements Task.
func (t *MergeTask) Kind() string { return "merge" }

// Name implements Task.
func (t *MergeTask) Name() string {
	if t.Label != "" {
		return t.Label
	}
	return t.Path
}

// Restarts implements Restarter.
func (t *MergeTask) Restarts() []Unit { return t.units }

func (t *MergeTask) compute(ctx context.Context, env *Env) (out []byte, keys []string, fi transport.FileInfo, mode os.FileMode, lossy bool, diff *output.Diff, err error) {
	p := env.Path(t.Path)
	if t.orphan != nil {
		if fi, err = env.T.Stat(ctx, p, t.sudo); err != nil {
			return nil, nil, fi, 0, false, nil, err
		}
		if fi.Exists && fi.Type != "file" && fi.Type != "link" {
			t.orphan.leave("it is not the file that FAM changed")
			return nil, nil, fi, 0, false, nil, nil
		}
	}
	data, fi, err := env.T.ReadFileInfo(ctx, p, t.sudo, env.linkOpts(p))
	if err == nil {
		err = deadLink(p, fi)
	}
	if err != nil {
		return nil, nil, transport.FileInfo{}, 0, false, nil, err
	}
	mode = t.Mode
	if fi.Exists && fi.Type == "file" {
		mode = fi.Mode.Perm()
	}
	doc, lossy, err := t.parse(p, data)
	if err != nil {
		if lerr := lockedLink(p, fi); lerr != nil {
			err = lerr // a conflict stops the apply before other tasks change the machine
		}
		return nil, nil, transport.FileInfo{}, 0, false, nil, err
	}
	var before, after []string
	shown := t.Values
	if t.orphan != nil {
		shown = keyTree(t.own)
	}
	if env.Diff {
		keyLines(doc, shown, "", &before)
	}
	if t.orphan != nil {
		var kept []recordedKey
		if keys, kept = removeOwn(t.Format, doc, t.own); len(kept) > 0 {
			t.orphan.leave("the value of " + keyNames(kept) + " is not the one that FAM wrote")
		}
	} else if t.Absent {
		removeFrom(doc, t.Values, "", &keys)
	} else {
		var added, same [][]string
		for _, k := range flatKeys(t.Format, t.Values, nil) {
			if !doc.has(k.Path) {
				added = append(added, k.Path)
			} else if valueDigest(t.Format, doc.parent(k.Path).vals[k.Path[len(k.Path)-1]]) == k.SHA256 {
				same = append(same, k.Path)
			}
		}
		if mergeInto(doc, t.Values, "", &keys); len(keys) > 0 {
			t.added, t.same = added, same
		}
	}
	if len(keys) == 0 {
		return nil, nil, fi, mode, false, nil, nil
	}
	if env.Diff {
		keyLines(doc, shown, "", &after)
		diff = linesDiff(before, after, -1)
	}
	if err := lockedLink(p, fi); err != nil {
		return nil, nil, transport.FileInfo{}, 0, false, nil, err
	}
	switch t.Format {
	case "json", "json-comments", "jsonc":
		var buf bytes.Buffer
		if err := writeJSON(&buf, doc, ""); err != nil {
			return nil, nil, transport.FileInfo{}, 0, false, nil, err
		}
		buf.WriteString("\n")
		out = buf.Bytes()
	case "toml":
		out, err = toml.Marshal(toPlain(doc))
		if err != nil {
			return nil, nil, transport.FileInfo{}, 0, false, nil, err
		}
	}
	return out, keys, fi, mode, lossy, diff, nil
}

// parse reads the file at p in the format of the task. lossy: see parseJSONC.
func (t *MergeTask) parse(p string, data []byte) (doc *omap, lossy bool, err error) {
	name := "JSON"
	switch t.Format {
	case "json":
		doc, err = parseJSON(data)
	case "json-comments", "jsonc":
		doc, lossy, err = parseJSONC(data, t.Format == "jsonc")
	case "toml":
		name = "TOML"
		doc, err = parseTOML(data)
	default:
		return nil, false, fmt.Errorf("unknown merge format %q", t.Format)
	}
	if err != nil {
		return nil, false, fmt.Errorf("%s is not valid %s: %v. FAM does not change it", p, name, err)
	}
	return doc, lossy, nil
}

func (t *MergeTask) specReqs(env *Env) []transport.SpecReq {
	return []transport.SpecReq{specRead(t.sudo, env.Path(t.Path), env.linkOpts(env.Path(t.Path)))}
}

// Check implements Task.
func (t *MergeTask) Check(ctx context.Context, env *Env) (Check, error) {
	out, keys, fi, mode, lossy, diff, err := t.compute(ctx, env)
	if err != nil {
		return Check{}, err
	}
	if len(keys) == 0 {
		c := Check{Status: Satisfied}
		if t.orphan != nil && t.orphan.stays != "" {
			c.Detail = "stays: " + t.orphan.stays
		}
		return c, nil
	}
	verb := "set "
	if t.Absent {
		verb = "remove "
	} else if !fi.Exists {
		verb = "create with "
	}
	if lossy {
		return Check{Status: Change, Detail: verb + strings.Join(keys, ", ") + inLink(fi) + " (removes the comments; FAM saves a copy)", Diff: diff}, nil
	}
	p := env.Path(t.Path)
	var plan *PrimPlan
	// Only attach a write primitive when the target is not a symlink and the rendered bytes
	// satisfy checkBytes (catches format-specific omissions such as TOML null drops).
	if t.orphan == nil && (!fi.Exists || fi.Type == "file") {
		if rem, cerr := t.checkBytes(p, out); cerr == nil && len(rem) == 0 {
			plan = writePrimPlan(p, out, mode, t.sudo, false, !fi.Exists, fi.SHA256, "merge")
			if fi.Exists {
				plan.ifMode(fi)
			}
		}
	}
	return Check{Status: Change, Detail: verb + strings.Join(keys, ", ") + inLink(fi), Plan: plan, Diff: diff}, nil
}

// Apply implements Task.
func (t *MergeTask) Apply(ctx context.Context, env *Env) (string, error) {
	out, keys, fi, mode, lossy, _, err := t.compute(ctx, env)
	if err != nil {
		return "", err
	}
	if len(keys) == 0 {
		return "no change", nil
	}
	p, detail := env.Path(t.Path), "merged"
	if lossy {
		r, err := env.ShOK(ctx, fmt.Sprintf(`p=%s; b="$p.fam-backup-$(date +%%Y%%m%%d%%H%%M%%S)"
while [ -e "$b" ] || [ -L "$b" ]; do b="$b-1"; done # keep an earlier copy
cp -p -- "$p" "$b" && echo "$b"`, transport.Quote(p)), t.sudo, "save a copy of "+p)
		if err != nil {
			return "", sudoHint(err, t.sudo, "merge")
		}
		detail = "merged without the comments (they are in " + r.Out() + ")"
	}
	if fi.Type == "link" {
		err = env.T.WriteLinked(ctx, p, fi, out, t.sudo)
	} else {
		err = env.T.WriteFile(ctx, p, out, mode, t.sudo)
	}
	if err != nil {
		return "", sudoHint(err, t.sudo, "merge")
	}
	return detail, nil
}

func (t *MergeTask) checkBytes(p string, data []byte) ([]string, error) {
	doc, _, err := t.parse(p, data)
	if err != nil {
		return nil, err
	}
	var keys []string
	if t.Absent {
		removeFrom(doc, t.Values, "", &keys)
	} else {
		mergeInto(doc, t.Values, "", &keys)
	}
	return keys, nil
}
