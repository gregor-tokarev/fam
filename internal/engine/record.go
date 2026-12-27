package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/gregor-tokarev/fam/internal/transport"
	"github.com/pelletier/go-toml/v2"
)

// bundlesRecord is the list of the bundles on a machine, with what FAM needs to undo them after
// their line is gone from the config. It holds names, paths, and digests, never values, file
// contents, or commands.
//
// An item without Stays is a right to remove it. FAM gives that right only after its own write or
// install succeeded. The record from before the changes gives no new right: it only names the items.
const bundlesRecord = ".local/state/fam/bundles.json"

type recordFile struct {
	Bundles []recordedBundle `json:"bundles"`
}

type recordedBundle struct {
	Name  string         `json:"name"`
	Tasks []recordedTask `json:"tasks"`
	// raw is the text of a damaged bundle entry. FAM keeps it as it is.
	raw json.RawMessage
}

func (b *recordedBundle) UnmarshalJSON(data []byte) error {
	type plain recordedBundle
	if err := json.Unmarshal(data, (*plain)(b)); err != nil || b.Name == "" || len(b.Tasks) == 0 {
		b.Tasks, b.raw = nil, bytes.Clone(data)
	}
	return nil
}

func (b recordedBundle) MarshalJSON() ([]byte, error) {
	if b.raw != nil {
		return b.raw, nil
	}
	type plain recordedBundle
	return json.Marshal(plain(b))
}

// recordedTask is one item of a bundle, without its content.
type recordedTask struct {
	Kind string `json:"kind"`
	// Name is the path, unit, user, package, program, or skill.
	Name string `json:"name"`
	Sudo bool   `json:"sudo,omitempty"`
	// Binary is the program of a package.
	Binary  string `json:"binary,omitempty"`
	Target  string `json:"target,omitempty"`
	Format  string `json:"format,omitempty"`
	Scope   string `json:"scope,omitempty"`
	Manager string `json:"manager,omitempty"`
	Repo    string `json:"repo,omitempty"`
	// SHA256 is the content that FAM wrote into a file or unit file.
	SHA256 string `json:"sha256,omitempty"`
	// Keys are the keys that FAM added to a merged file.
	Keys []recordedKey `json:"keys,omitempty"`
	// Stays tells why FAM does not remove this item.
	Stays string `json:"stays,omitempty"`

	// by tells who wants the item: "" for a present bundle, "skipped" for a skipped bundle, "fam"
	// for the rest of the config.
	by string
	// unit is the path of the unit file of a service with content.
	unit string
	// raw is the text of the entry in the record. damaged is true when it is not complete.
	raw     json.RawMessage
	damaged bool
}

func (r *recordedTask) UnmarshalJSON(data []byte) error {
	type plain recordedTask
	err := json.Unmarshal(data, (*plain)(r))
	if err != nil || !r.complete() {
		*r = recordedTask{Kind: r.Kind, Name: r.Name, damaged: true}
	}
	r.raw = bytes.Clone(data)
	return nil
}

func (r recordedTask) MarshalJSON() ([]byte, error) {
	if r.raw != nil && !r.known() {
		return r.raw, nil
	}
	type plain recordedTask
	return json.Marshal(plain(r))
}

// complete is the rule for each entry that FAM writes and reads: all fields that a removal needs,
// and the names that the config allows.
func (r recordedTask) complete() bool {
	digest := func(s string) bool { return releaseDigest.MatchString(s) }
	switch r.Kind {
	case "":
		return false
	case "file":
		return r.Name != "" && (r.Stays != "" || digest(r.SHA256))
	case "symlink":
		return r.Name != "" && r.Target != ""
	case "merge":
		badKey := func(k recordedKey) bool {
			return len(k.Path) == 0 || k.SHA256 != "" && r.Stays == "" && !digest(k.SHA256)
		}
		return r.Name != "" && (r.Format == "json" || r.Format == "toml") && len(r.Keys) > 0 && !slices.ContainsFunc(r.Keys, badKey)
	case "service":
		return r.Name != "" && !strings.Contains(r.Name, "/") && (r.Scope == "user" || r.Scope == "system") && (r.SHA256 == "" || digest(r.SHA256))
	case "package":
		return r.Name != "" && r.Binary != "" && (r.Stays != "" || r.Manager != "")
	case "github-release":
		return skillName.MatchString(r.Name) && r.Repo != ""
	case "skill":
		return skillName.MatchString(r.Name)
	case "script", "uninstall":
		return strings.TrimSpace(r.Name) != "" && r.Stays != ""
	}
	return r.Name != ""
}

// checkRecordable refuses a name that no task can work with, or that nobody can find in a report.
func checkRecordable(group string, t Task) error {
	bad := func(what string) error { return fmt.Errorf("%s: %s", group, what) }
	switch x := t.(type) {
	case *FileTask:
		if x.Path == "" {
			return bad("a File task has no path")
		}
	case *SymlinkTask:
		if x.Path == "" || x.Target == "" {
			return bad("a Symlink task needs a path and a target")
		}
	case *MergeTask:
		if x.Path == "" {
			return bad("a Merge task has no path")
		}
	case *ServiceTask:
		if x.Unit == "" || strings.Contains(x.Unit, "/") {
			return bad(fmt.Sprintf("the service name %q is not valid: use the name of the unit, without a folder", x.Unit))
		}
	case *ScriptTask:
		if strings.TrimSpace(x.Title) == "" {
			return bad("a Script task has no name. Set `name`")
		}
	case *PackageTask:
		if x.Manager != "" && x.PackageName == "" {
			return bad("a Package task has an empty package name")
		}
	}
	return nil
}

// recordedKey is one key of a merged file.
type recordedKey struct {
	Path []string `json:"path"`
	// SHA256 is the digest of the value. It is empty for an object that FAM made around its keys:
	// FAM removes it only when it is empty.
	SHA256 string `json:"sha256,omitempty"`
}

// deletedSuffix follows the name of a bundle that the config no longer lists.
const deletedSuffix = " (no longer in the config)"

const noProof = "FAM has no proof that it made this"

// orphan is the state of a removal of an item of a bundle that the config no longer lists. An item
// that FAM must not remove stays, with a warning and without an error: no config line is left to
// correct.
type orphan struct {
	stays string
	// keep keeps the item in the record, so that a later apply tries again.
	keep bool
}

func (b base) removal() *orphan { return b.orphan }

// leave is the check of an item that stays.
func (o *orphan) leave(why string) Check {
	o.stays = why
	return Check{Status: Satisfied, Detail: "stays: " + why}
}

func removalOf(t Task) *orphan {
	if x, ok := t.(interface{ removal() *orphan }); ok {
		return x.removal()
	}
	return nil
}

// bundleRecord is the record of one machine during a run.
type bundleRecord struct {
	raw     []byte
	exists  bool
	bundles []recordedBundle
	// damaged holds the bundle entries that FAM cannot read. It keeps them.
	damaged []recordedBundle
	// removed holds the items of the bundles that the config no longer lists.
	removed []removedBundle
}

type removedBundle struct {
	name  string
	items []removedItem
}

type removedItem struct {
	r recordedTask
	// task removes the item. It is nil for an item that stays.
	task  Task
	stays string
	// keep keeps the item in the record.
	keep bool
	// needed is true for an item that the config still uses.
	needed bool
}

// recordTask describes a task for the record and for the comparison with it. ok is false for a
// task that installs nothing of its own.
func recordTask(env *Env, t Task) (r recordedTask, ok bool) {
	switch x := t.(type) {
	case *FileTask:
		return recordedTask{Kind: "file", Name: x.Path, Sudo: x.sudo}, !x.Absent
	case *ManagedFileTask:
		return recordedTask{Kind: "file", Name: x.Path}, true
	case *BlockTask:
		return recordedTask{Kind: "file", Name: x.Path}, true
	case *SymlinkTask:
		return recordedTask{Kind: "symlink", Name: x.Path, Target: x.Target, Sudo: x.sudo}, !x.Absent
	case *MergeTask:
		return recordedTask{Kind: "merge", Name: x.Path, Format: x.Format, Sudo: x.sudo, Keys: flatKeys(x.Format, x.Values, nil)}, !x.Absent
	case *ServiceTask:
		r := recordedTask{Kind: "service", Name: x.Unit, Scope: x.Scope, Sudo: x.sudo}
		if x.Content != nil {
			r.unit = x.unitPath(env)
		}
		return r, !x.Absent
	case *LingerTask:
		return recordedTask{Kind: "linger", Name: x.user(env), Sudo: x.sudo}, !x.Absent
	case *GitHubReleaseTask:
		return recordedTask{Kind: "github-release", Name: x.Binary, Repo: x.Repo}, !x.Absent
	case *SkillTask:
		return recordedTask{Kind: "skill", Name: x.skillName()}, true
	case *ScriptTask:
		return recordedTask{Kind: "script", Name: x.Title, Stays: "FAM cannot undo a script"}, true
	case *PackageTask:
		r := recordedTask{Kind: "package", Name: x.Binary, Binary: x.Binary, Manager: x.Manager, Sudo: x.sudo}
		if x.Manager != "" {
			r.Name = x.PackageName
		}
		// The text of a command can hold a secret.
		if x.Manager == "" || x.Uninstall != fmt.Sprintf(managers[x.Manager].uninstall, transport.Quote(x.PackageName)) {
			r.Stays = "FAM does not record its own uninstall command"
		}
		return r, !x.Absent
	}
	return r, false
}

// undo is the task that removes a recorded item, or nil when this version does not know it.
func (r recordedTask) undo(group string) Task {
	b := base{group: group, sudo: r.Sudo, orphan: &orphan{}}
	switch r.Kind {
	case "file":
		return &FileTask{base: b, Path: r.Name, Absent: true, wantSHA: r.SHA256}
	case "symlink":
		return &SymlinkTask{base: b, Path: r.Name, Target: r.Target, Absent: true}
	case "merge":
		return &MergeTask{base: b, Path: r.Name, Format: r.Format, Absent: true, own: r.Keys}
	case "service":
		t := &ServiceTask{base: b, Unit: r.Name, Scope: r.Scope, Absent: true, wantSHA: r.SHA256}
		if r.SHA256 != "" {
			t.Content = new(string)
		}
		return t
	case "linger":
		return &LingerTask{base: b, User: r.Name, Absent: true}
	case "github-release":
		return &GitHubReleaseTask{base: b, Repo: r.Repo, Binary: r.Name, Absent: true}
	case "skill":
		return &SkillRemoveTask{base: b, Name_: r.Name}
	case "package":
		t := &PackageTask{base: b, Binary: r.Binary, Absent: true}
		if managedPackage(t, r.Name, r.Manager) == nil {
			return t
		}
	}
	return nil
}

// known is false for a damaged item, and for an item of another FAM version. It stays in the record
// as it is.
func (r recordedTask) known() bool {
	switch {
	case r.damaged:
		return false
	case r.Kind == "script", r.Kind == "uninstall", r.Kind == "package" && r.Stays != "":
		return true
	}
	return r.undo("") != nil
}

// paths are the paths of an item on the machine. A skill has the folder and the links to it.
func (r recordedTask) paths(env *Env) []string {
	switch r.Kind {
	case "file", "symlink", "merge":
		return []string{env.Path(r.Name)}
	case "github-release":
		return []string{env.Home(".local/bin/" + r.Name)}
	case "skill":
		return []string{env.Home(agentsSkills + "/" + r.Name), env.Home(".claude/skills/" + r.Name), env.Home(".gemini/config/skills/" + r.Name)}
	case "service":
		if r.SHA256 != "" {
			return []string{(&ServiceTask{Unit: r.Name, Scope: r.Scope}).unitPath(env)}
		}
		if r.unit != "" {
			return []string{r.unit}
		}
	}
	return nil
}

// program is the program that an item puts into PATH, or "".
func (r recordedTask) program(env *Env) string {
	switch r.Kind {
	case "package":
		return path.Base(r.Binary)
	case "github-release":
		return r.Name
	case "file", "symlink":
		if p := env.Path(r.Name); path.Base(path.Dir(p)) == "bin" {
			return path.Base(p)
		}
	}
	return ""
}

func (r recordedTask) key(env *Env) string {
	name := r.Name
	switch r.Kind {
	case "file", "symlink", "merge":
		name = env.Path(r.Name)
	}
	return strings.Join([]string{r.Kind, r.Scope, r.Manager, name}, "\x00")
}

func (r recordedTask) String() string {
	s := r.Kind + " " + r.Name
	if r.Manager != "" {
		s += " (" + r.Manager + ")"
	}
	if r.Kind == "merge" && len(r.Keys) > 0 {
		s += " (" + keyNames(r.Keys) + ")"
	}
	return s
}

// verifiable is true when the machine itself shows whether an item is still the one of FAM.
func (r recordedTask) verifiable() bool {
	switch r.Kind {
	case "package", "linger":
		return false
	case "service":
		return r.SHA256 != ""
	}
	return true
}

// --- keys of merged files ---

// valueDigest is the digest of a value and its type, as FAM reads the value from a file of the
// format: TOML has dates, and tells 1 from 1.0.
func valueDigest(format string, v any) string {
	doc := newOmap()
	doc.set("v", v)
	switch format {
	case "json", "json-comments", "jsonc":
		var b bytes.Buffer
		if writeJSON(&b, doc, "") == nil {
			if d, err := parseJSON(b.Bytes()); err == nil {
				doc = d
			}
		}
	case "toml":
		if b, err := toml.Marshal(toPlain(doc)); err == nil {
			if d, err := parseTOML(b); err == nil {
				doc = d
			}
		}
	}
	var b strings.Builder
	writeTyped(&b, doc)
	return sha([]byte(b.String()))
}

func writeTyped(b *strings.Builder, v any) {
	switch x := v.(type) {
	case *omap:
		b.WriteString("{")
		for _, k := range slices.Sorted(slices.Values(x.keys)) {
			fmt.Fprintf(b, "%q:", k)
			writeTyped(b, x.vals[k])
		}
		b.WriteString("}")
	case []any:
		b.WriteString("[")
		for _, e := range x {
			writeTyped(b, e)
		}
		b.WriteString("]")
	default:
		fmt.Fprintf(b, "%T %q,", v, fmt.Sprint(v))
	}
}

// flatKeys lists the keys of m: each object, then its keys.
func flatKeys(format string, m *omap, prefix []string) []recordedKey {
	var out []recordedKey
	for _, k := range m.keys {
		p := append(slices.Clone(prefix), k)
		if sub, ok := m.vals[k].(*omap); ok {
			out = append(append(out, recordedKey{Path: p}), flatKeys(format, sub, p)...)
		} else {
			out = append(out, recordedKey{Path: p, SHA256: valueDigest(format, m.vals[k])})
		}
	}
	return out
}

// keyTree is the object with the keys ks, without values.
func keyTree(ks []recordedKey) *omap {
	root := newOmap()
	for _, k := range ks {
		m := root
		for i, name := range k.Path {
			sub, ok := m.vals[name].(*omap)
			if last := i == len(k.Path)-1; last && k.SHA256 != "" {
				m.set(name, nil)
			} else if !ok {
				sub = newOmap()
				m.set(name, sub)
			}
			m = sub
		}
	}
	return root
}

// parent returns the object that holds the last part of p, or nil.
func (m *omap) parent(p []string) *omap {
	for _, k := range p[:len(p)-1] {
		sub, ok := m.vals[k].(*omap)
		if !ok {
			return nil
		}
		m = sub
	}
	return m
}

func (m *omap) has(p []string) bool {
	d := m.parent(p)
	if d == nil {
		return false
	}
	_, ok := d.get(p[len(p)-1])
	return ok
}

// removeOwn removes the keys that still have the value of FAM. kept are the keys with another value.
func removeOwn(format string, doc *omap, own []recordedKey) (removed []string, kept []recordedKey) {
	for _, k := range slices.Backward(own) { // An object comes before its keys.
		if !doc.has(k.Path) {
			continue
		}
		d, last := doc.parent(k.Path), k.Path[len(k.Path)-1]
		sub, isMap := d.vals[last].(*omap)
		switch {
		case k.SHA256 == "" && isMap && len(sub.keys) > 0:
			// The object holds other keys.
		case k.SHA256 == "" && isMap:
			d.del(last)
			name := strings.Join(k.Path, ".")
			if !slices.ContainsFunc(removed, func(r string) bool { return strings.HasPrefix(r, name+".") }) {
				removed = append(removed, name)
			}
		case k.SHA256 != "" && valueDigest(format, d.vals[last]) == k.SHA256:
			d.del(last)
			removed = append(removed, strings.Join(k.Path, "."))
		default:
			kept = append(kept, k)
		}
	}
	slices.Reverse(removed)
	slices.Reverse(kept)
	return removed, kept
}

func keyNames(ks []recordedKey) string {
	var out []string
	for _, k := range ks {
		if !holdsKeys(ks, k) {
			out = append(out, strings.Join(k.Path, "."))
		}
	}
	return strings.Join(out, ", ")
}

// holdsKeys reports whether ks has a key in the object k.
func holdsKeys(ks []recordedKey, k recordedKey) bool {
	return slices.ContainsFunc(ks, func(w recordedKey) bool {
		return len(w.Path) > len(k.Path) && slices.Equal(w.Path[:len(k.Path)], k.Path)
	})
}

func findKey(ks []recordedKey, p []string) int {
	return slices.IndexFunc(ks, func(k recordedKey) bool { return slices.Equal(k.Path, p) })
}

// touchesKey reports whether the key p, a key in it, or an object around it is in ks.
func touchesKey(ks []recordedKey, k recordedKey) bool {
	return slices.ContainsFunc(ks, func(w recordedKey) bool {
		n := min(len(w.Path), len(k.Path))
		if !slices.Equal(w.Path[:n], k.Path[:n]) {
			return false
		}
		// The keys of one object do not touch each other, only the object that holds them does.
		return len(w.Path) >= len(k.Path) || w.SHA256 != ""
	})
}

// --- plan ---

// parse reads the record. A damaged entry does not stop FAM: it stays in the record, and FAM
// removes nothing for it.
func (rec *bundleRecord) parse() error {
	var f recordFile
	if err := json.Unmarshal(rec.raw, &f); err != nil {
		return err
	}
	if f.Bundles == nil {
		return errors.New("it has no list of bundles")
	}
	for _, b := range f.Bundles {
		if b.raw != nil {
			rec.damaged = append(rec.damaged, b)
		} else {
			rec.bundles = append(rec.bundles, b)
		}
	}
	return nil
}

// warnDamaged names the damaged entries of the record.
func (mr *machineRun) warnDamaged() {
	var names []string
	for _, b := range mr.record.damaged {
		names = append(names, fmt.Sprintf("bundle %q", b.Name))
	}
	for _, b := range mr.record.bundles {
		for i, r := range b.Tasks {
			if r.damaged {
				names = append(names, fmt.Sprintf("item %d of the bundle %q", i+1, b.Name))
			}
		}
	}
	if len(names) > 0 {
		mr.res.Warnings = append(mr.res.Warnings, fmt.Sprintf("~/%s has damaged entries: %s. FAM keeps them and removes nothing for them. Delete these entries from the file when you do not need them", bundlesRecord, strings.Join(names, ", ")))
	}
}

// readRecord starts to read the record of the machine. The function that it returns waits for it.
func readRecord(ctx context.Context, env *Env) func() (*bundleRecord, error) {
	var rec bundleRecord
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		if rec.raw, rec.exists, err = env.T.ReadFile(ctx, env.Home(bundlesRecord), false); err != nil || !rec.exists {
			return
		}
		if err = rec.parse(); err != nil {
			err = fmt.Errorf("~/%s is not valid: %w. Remove it, then apply. FAM then does not know what it installed, and leaves the bundles that you deleted from the config on the machine", bundlesRecord, err)
		}
	}()
	return func() (*bundleRecord, error) { <-done; return &rec, err }
}

// addRemovals adds a section for each recorded bundle that the config no longer lists for this
// machine. These sections come first: an uninstall needs the variables and the PATH of the bundle,
// which the environment section takes away, and a listed bundle can then install what a removal
// takes away.
func addRemovals(mr *machineRun) {
	env, rec := mr.env, mr.record
	mr.warnDamaged()
	listed := map[string]bool{}
	for _, u := range mr.spec.Bundles {
		listed[u.Bundle.Name] = true
	}

	// Everything that the config still wants on this machine.
	var wanted []recordedTask
	want := func(t Task, by string) {
		if r, ok := recordTask(env, t); ok {
			r.by = by
			wanted = append(wanted, r)
		}
	}
	var prune *SkillPruneTask
	for _, s := range mr.sects {
		by := "fam"
		if strings.HasPrefix(s.Name, "bundle ") {
			by = ""
		}
		for _, t := range s.Tasks {
			want(t, by)
			if p, ok := t.(*SkillPruneTask); ok {
				prune = p
			}
		}
	}
	for _, u := range mr.spec.Bundles {
		if !u.Skipped() {
			continue
		}
		manager := ""
		if u.Bundle.Manager != nil {
			manager = string(*u.Bundle.Manager)
		}
		for _, t := range u.Bundle.Tasks {
			// A skipped bundle can have tasks that do not convert on this machine.
			if x, err := convert(t, "", false, manager, env.Facts); err == nil {
				want(x, "skipped")
			}
		}
		for _, b := range rec.bundles {
			if b.Name == u.Bundle.Name {
				for _, r := range b.Tasks {
					if r.by = "skipped"; r.known() {
						wanted = append(wanted, r)
					}
				}
			}
		}
	}
	for n := range prune.Keep {
		wanted = append(wanted, recordedTask{Kind: "skill", Name: n})
	}

	var sects []Section
	for _, b := range slices.Backward(rec.bundles) {
		if listed[b.Name] {
			continue
		}
		sec := Section{Name: "bundle " + b.Name + deletedSuffix}
		rb := removedBundle{name: b.Name}
		for _, r := range slices.Backward(b.Tasks) {
			for _, it := range planRemoval(env, r, wanted, sec.Name) {
				if it.task != nil {
					sec.Tasks = append(sec.Tasks, it.task)
				}
				if r.Kind == "skill" {
					prune.Keep[r.Name] = true // This section removes it, or it stays.
				}
				rb.items = append(rb.items, it)
			}
		}
		slices.Reverse(rb.items)
		rec.removed = append(rec.removed, rb)
		if len(sec.Tasks) > 0 {
			sects = append(sects, sec)
		}
	}
	mr.sects = append(sects, mr.sects...)
}

// planRemoval decides what happens to one item of a deleted bundle. The result is empty for an item
// that a present bundle takes over. An item that the config still needs stays in the record, so that
// FAM can remove it later.
func planRemoval(env *Env, r recordedTask, wanted []recordedTask, group string) (out []removedItem) {
	switch {
	case r.damaged:
		return []removedItem{{r: r, keep: true}}
	case !r.known():
		return []removedItem{{r: r, stays: "this version of FAM does not know this kind of item", keep: true}}
	}
	needed := func(r recordedTask, w recordedTask) removedItem {
		switch {
		case w.by == "skipped" && r.key(env) == w.key(env):
			return removedItem{r: r, keep: true}
		case r.Stays != "":
			return removedItem{r: r, stays: r.Stays} // FAM can also not remove it later.
		}
		return removedItem{r: r, stays: "the config still needs it for " + w.String() + ". FAM removes it when nothing needs it any more", keep: true, needed: true}
	}
	prog := r.program(env)
	uses := func(q string) bool {
		return slices.ContainsFunc(r.paths(env), func(p string) bool { return q == p || strings.HasPrefix(q, p+"/") })
	}
	for _, w := range wanted {
		if r.Kind == "merge" && w.Kind == "merge" && env.Path(r.Name) == env.Path(w.Name) {
			var mine, shared []recordedKey
			for _, k := range r.Keys {
				if touchesKey(w.Keys, k) {
					shared = append(shared, k)
				} else {
					mine = append(mine, k)
				}
			}
			if len(shared) > 0 && w.by != "" {
				held := r
				held.Keys = shared
				w.Keys = nil
				out = append(out, needed(held, w))
			}
			if r.Keys = mine; len(mine) == 0 {
				return out
			}
			continue
		}
		if r.key(env) == w.key(env) && w.by == "" {
			return out
		}
		switch {
		case r.key(env) == w.key(env), slices.ContainsFunc(w.paths(env), uses), w.Kind == "symlink" && uses(env.Path(w.Target)),
			r.Kind == "package" && w.Kind == "package" && w.by == "fam" && slices.Contains(agentPackages[w.Binary], r.Name),
			r.Kind == "service" && w.Kind == "service" && r.Name == w.Name && r.Scope == w.Scope,
			prog != "" && (r.Kind == "package" || w.Kind == "package") && (prog == w.program(env) || w.Manager != "" && prog == managers[w.Manager].tool):
			return append(out, needed(r, w))
		}
	}
	if r.Stays != "" {
		return append(out, removedItem{r: r, stays: r.Stays})
	}
	return append(out, removedItem{r: r, task: r.undo(group)})
}

// warnStays adds one warning for each deleted bundle with items that stay on the machine.
func (mr *machineRun) warnStays() {
	if mr.record == nil {
		return
	}
	for _, b := range mr.record.removed {
		var stays []string
		advice := ""
		for _, it := range b.items {
			why := it.stays
			if it.task != nil {
				why = removalOf(it.task).stays
				it.r.Keys = nil // The reason names the keys.
			}
			if why != "" {
				stays = append(stays, it.r.String()+": "+why)
				if !it.needed {
					advice = ". Remove by hand what you do not need"
				}
			}
		}
		if len(stays) > 0 {
			mr.res.Warnings = append(mr.res.Warnings, fmt.Sprintf("the bundle %q is no longer in the config, but FAM does not remove this: %s%s", b.name, strings.Join(stays, "; "), advice))
		}
	}
}

// --- apply ---

// recordData returns the new record, or nil when the machine has it already. FAM writes it before
// the first change, to name what a run that breaks off can leave behind, and again (done) after the
// last task.
func (l *applyLoop) recordData(done bool) ([]byte, error) {
	env, rec := l.env, l.mr.record
	f := recordFile{Bundles: []recordedBundle{}}
	f.Bundles = append(f.Bundles, rec.damaged...)
	add := func(name string, ts []recordedTask) {
		// FAM never writes an entry that it cannot read.
		ts = slices.DeleteFunc(ts, func(r recordedTask) bool { return r.known() && !r.complete() })
		if len(ts) > 0 {
			f.Bundles = append(f.Bundles, recordedBundle{Name: name, Tasks: ts})
		}
	}
	// keepItem is the entry of an item that this run removes with t, before (!done) or after it.
	keepItem := func(r recordedTask, t Task) (recordedTask, bool) {
		if done {
			s := l.status(t)
			o := removalOf(t)
			return r, s != Changed && s != Unchanged || o != nil && o.keep
		}
		if l.first[t].c.Status == Change && !r.verifiable() {
			// When this run breaks off, the next one cannot tell whether a new install is from FAM.
			r.Stays = noProof
		}
		return r, true
	}
	old := map[string]recordedBundle{}
	for _, b := range rec.bundles {
		old[b.Name] = b
	}
	for _, b := range slices.Backward(rec.removed) {
		var left []recordedTask
		for _, it := range b.items {
			r, keep := it.r, it.keep || !done
			if it.task != nil {
				r, keep = keepItem(it.r, it.task)
			}
			if keep {
				left = append(left, r)
			}
		}
		add(b.name, left)
	}
	var now []recordedTask // What FAM owns after this run, for two bundles with the same item.
	sections := map[string][]Task{}
	for _, s := range l.mr.sects {
		sections[s.Name] = s.Tasks
	}
	for _, u := range l.mr.spec.Bundles {
		name := u.Bundle.Name
		tasks := sections["bundle "+name]
		switch {
		case u.Skipped():
			add(name, old[name].Tasks)
		case u.State == "absent":
			removes := map[string]Task{}
			for _, t := range tasks {
				if rt, ok := t.(*SkillRemoveTask); ok {
					removes[recordedTask{Kind: "skill", Name: rt.Name_}.key(env)] = t
				} else if r, present := recordTask(env, t); !present {
					removes[r.key(env)] = t
				}
			}
			var left []recordedTask
			for _, r := range old[name].Tasks {
				if !r.known() {
					left = append(left, r)
					continue
				}
				keep := r.Stays == "" && !(done && l.sectionDone(tasks))
				if t := removes[r.key(env)]; t != nil {
					r, keep = keepItem(r, t)
				}
				if keep {
					left = append(left, r)
				}
			}
			add(name, left)
		default:
			std := strings.HasPrefix(strings.TrimPrefix(u.Bundle.Source, "project"), "package://github.com/gregor-tokarev/fam/")
			var ts []recordedTask
			for _, t := range tasks {
				if _, ok := t.(*ScriptTask); ok && std {
					continue // Housekeeping of FAM, for example the removal of an earlier release.
				}
				for _, r := range l.entries(t, done, now) {
					ts = append(ts, r)
					if r.Stays == "" {
						now = append(now, r)
					}
				}
			}
			for _, r := range old[name].Tasks {
				if !r.known() {
					ts = append(ts, r)
				}
			}
			if len(ts) > 0 && len(u.Bundle.Uninstall) > 0 && !std {
				ts = append(ts, recordedTask{Kind: "uninstall", Name: "tasks", Stays: "FAM does not record them"})
			}
			add(name, ts)
		}
	}
	data, err := json.MarshalIndent(f, "", " ")
	if err != nil {
		return nil, err
	}
	if data = append(data, '\n'); bytes.Equal(data, rec.raw) {
		return nil, nil
	}
	return data, nil
}

// status is the result of a task, or Skipped when FAM did not come to it.
func (l *applyLoop) status(t Task) Status {
	if i, ok := l.index[t]; ok {
		return Status(l.r.Tasks[i].Status)
	}
	return Skipped
}

func (l *applyLoop) sectionDone(ts []Task) bool {
	return !slices.ContainsFunc(ts, func(t Task) bool { s := l.status(t); return s != Changed && s != Unchanged })
}

// owned returns the entries that let FAM remove the item, also under another bundle name, the
// newest first.
func (l *applyLoop) owned(key string, now []recordedTask) (out []recordedTask) {
	for _, r := range now {
		if r.key(l.env) == key {
			out = append(out, r)
		}
	}
	for _, b := range l.mr.record.bundles {
		for _, r := range b.Tasks {
			if r.Stays == "" && r.known() && r.key(l.env) == key {
				out = append(out, r)
			}
		}
	}
	return out
}

// entries returns the record of a task of a present bundle.
func (l *applyLoop) entries(t Task, done bool, now []recordedTask) []recordedTask {
	r, ok := recordTask(l.env, t)
	if !ok {
		return nil
	}
	first, st := l.first[t].c.Status, l.status(t)
	wrote := done && l.applied[t] // Apply ran and succeeded in this run.
	had := l.owned(r.key(l.env), now)
	absent := done && first != Satisfied && (st == Skipped || st == Failed || st == Conflict) // Probably not there.
	switch x := t.(type) {
	case *SkillTask, *GitHubReleaseTask:
		if absent && st == Skipped && len(had) == 0 {
			return nil
		}
		return []recordedTask{r} // The marker and the receipt on the machine are the proof.
	case *ScriptTask:
		if absent && st == Skipped {
			return nil
		}
		return []recordedTask{r}
	case *MergeTask:
		var mine, rest []recordedKey
		for _, k := range r.Keys {
			i := -1
			for _, h := range had {
				if i = findKey(h.Keys, k.Path); i >= 0 {
					if !wrote || slices.ContainsFunc(x.same, func(p []string) bool { return slices.Equal(p, k.Path) }) {
						k = h.Keys[i]
					}
					break
				}
			}
			added := wrote && slices.ContainsFunc(x.added, func(p []string) bool { return slices.Equal(p, k.Path) })
			if i >= 0 || added {
				mine = append(mine, k)
			} else if !holdsKeys(r.Keys, k) {
				rest = append(rest, k)
			}
		}
		var out []recordedTask
		if len(rest) > 0 && !absent {
			kept := r
			kept.Keys, kept.Stays = rest, noProof
			for i := range kept.Keys {
				kept.Keys[i].SHA256 = "-" // Only the name matters.
			}
			out = append(out, kept)
		}
		if r.Keys = mine; len(mine) > 0 {
			out = append(out, r)
		}
		return out
	case *FileTask:
		if wrote && x.wrote {
			r.SHA256 = sha(x.Content)
			return []recordedTask{r}
		}
	case *SymlinkTask:
		if wrote {
			return []recordedTask{r}
		}
	case *ServiceTask:
		if x.Content != nil {
			if wrote && (x.created || len(had) > 0 && x.wrote) {
				r.SHA256 = sha([]byte(*x.Content))
				return []recordedTask{r}
			}
		} else if wrote && !x.wasOn {
			return []recordedTask{r}
		}
	default: // package, linger
		if wrote && r.Stays == "" {
			return []recordedTask{r}
		}
	}
	for _, h := range had {
		// A package or service that was gone, and that FAM did not install again, is not from FAM
		// when it comes back.
		if h.verifiable() || first != Change || done && st == Unchanged || wrote {
			return []recordedTask{h}
		}
	}
	if absent && (st == Skipped || r.Kind == "file" || r.Kind == "symlink") { // Also a link that Apply refused.
		return nil
	}
	if r.Stays == "" {
		r.Stays = noProof
	}
	return []recordedTask{r}
}

var errRecordChanged = errors.New("another fam apply changed this machine at the same time (~/" + bundlesRecord + " is not the one that this run read). Wait until it ends, then run fam apply again. FAM does not remove what is not in the record")

// recordPlan is the write of the record. It runs only when the record is still the one that this
// run read or wrote.
func (l *applyLoop) recordPlan(data []byte) *PrimPlan {
	rec := l.mr.record
	ifSHA := ""
	if rec.exists {
		ifSHA = sha(rec.raw)
	}
	return writePrimPlan(l.env.Home(bundlesRecord), data, 0o600, false, false, !rec.exists, ifSHA, "")
}

// writeRecord writes data when it is not nil.
func (l *applyLoop) writeRecord(ctx context.Context, data []byte) error {
	if data == nil {
		return nil
	}
	fail := func(err error) error {
		if errors.Is(err, errRecordChanged) || transport.IsConnError(err) {
			return err
		}
		return fmt.Errorf("write the record of the installed bundles: %w", err)
	}
	p := l.env.Home(bundlesRecord)
	if pb, ok := l.env.T.(transport.PrimBatcher); ok && pb.SupportsPrimBatch() {
		var pr transport.PrimResult
		if err := pb.BatchPrims(ctx, []transport.PrimOp{l.recordOp(data, 0)}, func(r transport.PrimResult) { pr = r }); err != nil {
			return fail(err)
		}
		if err := l.recordResult(pb, data, pr); err != nil {
			return fail(err)
		}
		return nil
	}
	if err := l.confirmRecord(ctx); err != nil {
		return fail(err)
	}
	if err := l.env.T.WriteFile(ctx, p, data, 0o600, false); err != nil {
		return fail(err)
	}
	l.recordWritten(data)
	return nil
}

func (l *applyLoop) recordWritten(data []byte) {
	l.mr.record.raw, l.mr.record.exists, l.firstRecord, l.recordSeen = data, true, nil, true
}

// confirmRecord fails when the record is not the one that this run read or wrote.
func (l *applyLoop) confirmRecord(ctx context.Context) error {
	rec := l.mr.record
	cur, exists, err := l.env.T.ReadFile(ctx, l.env.Home(bundlesRecord), false)
	if err != nil {
		return err
	}
	if exists != rec.exists || !bytes.Equal(cur, rec.raw) {
		return errRecordChanged
	}
	l.recordSeen = true
	return nil
}

// recordOp writes the record in a batch. The first record is the first operation of a chain, to
// save a round trip. The chain stops when the write fails, so the record is always on the machine
// before a change.
func (l *applyLoop) recordOp(data []byte, index int) transport.PrimOp {
	plan := l.recordPlan(data)
	op, _ := plan.finalizeOp(index, false) // Only a skill can fail here.
	op.Want = plan.want()
	return op
}

func (l *applyLoop) recordResult(pb transport.PrimBatcher, data []byte, pr transport.PrimResult) error {
	if pr.EnvChanged {
		pb.MarkEnvChanged()
	}
	if pr.Stale {
		return errRecordChanged
	}
	if err := primError(l.recordPlan(data), pr); err != nil {
		return err
	}
	l.recordWritten(data)
	return nil
}
