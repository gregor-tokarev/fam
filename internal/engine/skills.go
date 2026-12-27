package engine

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/gregor-tokarev/fam/internal/transport"
)

// skillFile is one file of a skill folder.
type skillFile struct {
	rel  string
	data []byte
	exec bool
}

// SkillSource is one skill on the cockpit.
type SkillSource struct {
	Name   string
	Dir    string
	Origin string
	files  []skillFile
}

func loadSkill(name, dir, origin string) (*SkillSource, error) {
	if _, err := os.Stat(filepath.Join(dir, "SKILL.md")); err != nil {
		return nil, fmt.Errorf("skill %s (%s): %s has no SKILL.md", name, origin, dir)
	}
	s := &SkillSource{Name: name, Dir: dir, Origin: origin}
	if err := s.walk(dir, "", 0); err != nil {
		return nil, fmt.Errorf("skill %s (%s): %w", name, origin, err)
	}
	sort.Slice(s.files, func(i, j int) bool { return s.files[i].rel < s.files[j].rel })
	return s, nil
}

// walk reads the files of a skill folder. It follows symbolic links to files and folders
// (os.Stat), so that linked resources are part of the copy.
func (s *SkillSource) walk(dir, prefix string, depth int) error {
	if depth > 16 {
		return fmt.Errorf("%s: the folders are more than 16 levels deep (a link loop?)", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		rel := path.Join(prefix, e.Name())
		if rel == managedMarker {
			continue
		}
		info, err := os.Stat(p)
		if err != nil {
			return err
		}
		switch {
		case info.IsDir():
			if err := s.walk(p, rel, depth+1); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			s.files = append(s.files, skillFile{rel: rel, data: data, exec: info.Mode().Perm()&0o100 != 0})
		}
	}
	return nil
}

// digest is the content digest of the skill: path, exec bit, and SHA-256 of each file.
func (s *SkillSource) digest() string {
	var lines []string
	for _, f := range s.files {
		h := sha256.Sum256(f.data)
		lines = append(lines, fmt.Sprintf("%s %s %v", hex.EncodeToString(h[:]), f.rel, f.exec))
	}
	return digestLines(lines)
}

func digestLines(lines []string) string {
	sort.Strings(lines)
	h := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(h[:])
}

func (s *SkillSource) tarball() ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	dirs := map[string]bool{}
	for _, f := range s.files {
		for d := path.Dir(f.rel); d != "." && !dirs[d]; d = path.Dir(d) {
			dirs[d] = true
		}
	}
	var dl []string
	for d := range dirs {
		dl = append(dl, d)
	}
	sort.Strings(dl)
	for _, d := range dl {
		if err := tw.WriteHeader(&tar.Header{Name: d + "/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
			return nil, err
		}
	}
	for _, f := range s.files {
		mode := int64(0o644)
		if f.exec {
			mode = 0o755
		}
		if err := tw.WriteHeader(&tar.Header{Name: f.rel, Typeflag: tar.TypeReg, Mode: mode, Size: int64(len(f.data))}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(f.data); err != nil {
			return nil, err
		}
	}
	marker := []byte(markerText)
	if err := tw.WriteHeader(&tar.Header{Name: managedMarker, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(marker))}); err != nil {
		return nil, err
	}
	if _, err := tw.Write(marker); err != nil {
		return nil, err
	}
	err := tw.Close()
	return buf.Bytes(), err
}

// markerText is the content of the marker file in a skill folder of FAM.
const markerText = "This skill is managed by FAM. FAM replaces or removes this folder.\n"

// takeOver is the detail of a skill that the user installed with the content of the config.
const takeOver = "take over (FAM did not make it, but the content is the same)"

// replaceFolder is the detail of a skill folder in ~/.claude/skills with the content of the skill.
const replaceFolder = "replace the folder with a link (the content is the same)"

// ownSkillFolder reports whether FAM can take over or remove dir: it has exactly the files of the
// skill, and no parent folder is a link (for example to a dotfiles repository), because the files
// there belong to another place.
func ownSkillFolder(ctx context.Context, env *Env, dir string, src *SkillSource) (bool, error) {
	r, err := env.ShOK(ctx, fmt.Sprintf(`p=$(dirname -- %s)
[ ! -L "$p" ] && [ ! -L "$(dirname -- "$p")" ] && echo own; exit 0`, transport.Quote(dir)), false, "look above "+dir)
	if err != nil || r.Out() != "own" {
		return false, err
	}
	return sameSkillFolder(ctx, env, dir, src)
}

// sameSkillFolder reports whether dir is a real folder with exactly the files of the skill. A folder
// with anything else in it, for example a link, is not the same, and neither is a folder that FAM
// cannot read in full.
func sameSkillFolder(ctx context.Context, env *Env, dir string, src *SkillSource) (bool, error) {
	r, err := env.ShOK(ctx, fmt.Sprintf(`d=%s
[ -d "$d" ] && [ ! -L "$d" ] && [ -z "$(find "$d" ! -type f ! -type d | head -n 1)" ] && echo plain; exit 0`, transport.Quote(dir)), false, "look into "+dir)
	if err != nil || r.Out() != "plain" {
		return false, err
	}
	got, err := remoteDigest(ctx, env, dir)
	var ee *ExitError
	if errors.As(err, &ee) {
		return false, nil // a file or folder that FAM cannot read
	}
	return err == nil && got == src.digest(), err
}

// remoteDigest computes the digest of a skill folder on the machine. The script prints one line
// for each file: the path in hex (any byte is safe, also a backslash, a space, or a newline),
// the SHA-256 of the content (read from stdin, so the hash tool never escapes the name), and
// the exec bit of the owner.
func remoteDigest(ctx context.Context, env *Env, dir string) (string, error) {
	script := fmt.Sprintf(`set -e
cd %s
find . -type f ! -path ./%s -exec sh -c '
set -e
for f do
  [ -r "$f" ] || { echo "a file is not readable" >&2; exit 1; }
  n=$(printf "%%s" "${f#./}" | od -An -v -tx1 | tr -d " \n")
  h=$(%s < "$f" | awk "{print \$1}")
  x=false; [ -z "$(find "$f" -prune -perm -u+x)" ] || x=true
  printf "%%s %%s %%s\n" "$n" "$h" "$x"
done' sh {} +`, transport.Quote(dir), managedMarker, env.T.SHA256Cmd())
	r, err := env.ShOK(ctx, script, false, "digest of "+dir)
	if err != nil {
		return "", err
	}
	var lines []string
	for _, l := range strings.Split(strings.TrimSpace(r.Out()), "\n") {
		f := strings.Fields(l)
		if len(f) == 0 {
			continue
		}
		if len(f) != 3 {
			return "", fmt.Errorf("digest of %s: FAM could not read every file", dir)
		}
		name, err := hex.DecodeString(f[0])
		if err != nil || len(f[1]) != 64 {
			return "", fmt.Errorf("digest of %s: unexpected line %q", dir, l)
		}
		lines = append(lines, fmt.Sprintf("%s %s %s", f[1], name, f[2]))
	}
	return digestLines(lines), nil
}

// skillLoadError marks a failure while downloading or unpacking a remote skill source.
// Plan and apply treat it identically to a config-stage build error.
type skillLoadError struct{ err error }

func (e *skillLoadError) Error() string { return e.err.Error() }
func (e *skillLoadError) Unwrap() error { return e.err }

// asyncSkill resolves a remote skill source in the background while remote checks run.
type asyncSkill struct {
	name   string
	dir    string
	origin string
	done   chan struct{}
	src    *SkillSource
	err    error
}

var skillFetchSem = make(chan struct{}, 8)

func startAsyncSkill(ctx context.Context, spec skillSpec, name, origin string) *asyncSkill {
	a := &asyncSkill{name: name, dir: spec.String(), origin: origin, done: make(chan struct{})}
	go func() {
		defer close(a.done)
		select {
		case skillFetchSem <- struct{}{}:
			defer func() { <-skillFetchSem }()
		case <-ctx.Done():
			a.err = ctx.Err()
			return
		}
		a.src, a.err = spec.load(ctx, name, origin)
	}()
	return a
}

func resolvedSkill(src *SkillSource) *asyncSkill {
	ch := make(chan struct{})
	close(ch)
	return &asyncSkill{name: src.Name, dir: src.Dir, origin: src.Origin, done: ch, src: src}
}

func (a *asyncSkill) wait(ctx context.Context) (*SkillSource, error) {
	select {
	case <-a.done:
		return a.src, a.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// SkillTask copies one skill to ~/.agents/skills/<name>.
// Always uses loader (already completed for local/static skills) so there is only one code path.
type SkillTask struct {
	base
	loader *asyncSkill
	units  []Unit
	// adopt is true when the last check found a folder of the user with the same content.
	adopt bool
}

// Restarts implements Restarter.
func (t *SkillTask) Restarts() []Unit { return t.units }

// Kind implements Task.
func (t *SkillTask) Kind() string { return "skill" }

func (t *SkillTask) skillName() string   { return t.loader.name }
func (t *SkillTask) skillDir() string    { return t.loader.dir }
func (t *SkillTask) skillOrigin() string { return t.loader.origin }

// loaded reports whether the skill source is ready, without waiting.
func (t *SkillTask) loaded() bool {
	select {
	case <-t.loader.done:
		return true
	default:
		return false
	}
}

// skillsManaged reports whether the folders of all skills are on the machine and belong to FAM.
func skillsManaged(ctx context.Context, env *Env, ts []Task) bool {
	ops, ok := env.T.(transport.SkillOps)
	if !ok || !ops.HasNativeSkillOps() {
		return false
	}
	for _, t := range ts {
		st, err := ops.SkillCheck(ctx, t.(*SkillTask).dir(env), managedMarker)
		if err != nil || !st.Exists || !st.IsDir || !st.Managed {
			return false
		}
	}
	return true
}

func (t *SkillTask) resolve(ctx context.Context) (*SkillSource, error) {
	src, err := t.loader.wait(ctx)
	if err != nil {
		return nil, &skillLoadError{err: err}
	}
	return src, nil
}

// resolveAllSkills waits for every async remote skill loader in sects and returns the first load
// error (unwrapped) so plan, apply, and verify always report broken remote skill sources before
// any target mutation or verification.
func resolveAllSkills(ctx context.Context, sects []Section) error {
	for _, s := range sects {
		if s.SkipReason != "" {
			continue
		}
		for _, t := range s.Tasks {
			st, ok := t.(*SkillTask)
			if !ok {
				continue
			}
			if _, err := st.resolve(ctx); err != nil {
				var sle *skillLoadError
				if errors.As(err, &sle) {
					return sle.err
				}
				return err
			}
		}
	}
	return nil
}

// Name implements Task.
func (t *SkillTask) Name() string { return t.skillName() + " (" + t.skillOrigin() + ")" }

func (t *SkillTask) dir(env *Env) string { return env.Home(agentsSkills + "/" + t.skillName()) }

func (t *SkillTask) specReqs(env *Env) []transport.SpecReq {
	dir := t.dir(env)
	return []transport.SpecReq{{
		Key:    transport.SpecKeySkill(dir, managedMarker),
		Op:     "skill_check",
		Dir:    dir,
		Marker: managedMarker,
	}}
}

// Check implements Task.
func (t *SkillTask) Check(ctx context.Context, env *Env) (Check, error) {
	t.adopt = false
	d := t.dir(env)
	var st transport.SkillState
	if ops, ok := env.T.(transport.SkillOps); ok && ops.HasNativeSkillOps() {
		var err error
		st, err = ops.SkillCheck(ctx, d, managedMarker)
		if err != nil {
			return Check{}, err
		}
	} else {
		fi, err := env.T.Stat(ctx, d, false)
		if err != nil {
			return Check{}, err
		}
		if fi.Exists {
			st.Exists = true
			st.IsDir = fi.Type == "dir"
			if st.IsDir {
				m, err := env.T.Stat(ctx, d+"/"+managedMarker, false)
				if err != nil {
					return Check{}, err
				}
				st.Managed = m.Exists
				if st.Managed {
					got, err := remoteDigest(ctx, env, d)
					if err != nil {
						return Check{}, err
					}
					st.Digest = got
				}
			}
		}
	}
	src, err := t.resolve(ctx)
	if err != nil {
		return Check{}, err
	}
	if !st.Exists {
		if err := env.layoutProblem(ctx, t); err != nil {
			return Check{}, err
		}
		return Check{
			Status: Change,
			Detail: "copy",
			Plan: &PrimPlan{
				Op:         transport.PrimOp{Op: "skill_write", Label: "copy skill " + src.Name, Dir: d, Marker: managedMarker, Verify: true, IfMissing: true},
				TargetPath: d,
				WantDigest: src.digest(),
				Tarball:    src.tarball,
			},
		}, nil
	}
	if !st.IsDir {
		return Check{}, conflict(fmt.Sprintf("%s exists and FAM did not make it. Remove or rename it, or rename the skill", d))
	}
	if !st.Managed {
		same, err := ownSkillFolder(ctx, env, d, src)
		if err != nil {
			return Check{}, err
		}
		if same {
			t.adopt = true
			return Check{Status: Change, Detail: takeOver}, nil
		}
		return Check{}, conflict(fmt.Sprintf("the skill folder %s exists and FAM did not make it. Remove or rename it, or rename the skill", d))
	}
	if st.Digest == src.digest() {
		return Check{Status: Satisfied}, nil
	}
	return Check{
		Status: Change,
		Detail: "update",
		Plan: &PrimPlan{
			Op:         transport.PrimOp{Op: "skill_write", Label: "copy skill " + src.Name, Dir: d, Marker: managedMarker, Verify: true, IfDigest: st.Digest},
			TargetPath: d,
			WantDigest: src.digest(),
			Tarball:    src.tarball,
		},
	}, nil
}

// Apply implements Task. FAM extracts the skill into a temporary folder, then swaps the folders.
func (t *SkillTask) Apply(ctx context.Context, env *Env) (string, error) {
	src, err := t.resolve(ctx)
	if err != nil {
		return "", err
	}
	tb, err := src.tarball()
	if err != nil {
		return "", err
	}
	d := t.dir(env)
	// The user made this folder, and it has the content of the config: only add the marker. In all
	// other cases, the write below stops at a folder without a marker.
	if t.adopt {
		same, err := ownSkillFolder(ctx, env, d, src)
		if err != nil {
			return "", err
		}
		if same {
			return "taken over", env.T.WriteFile(ctx, d+"/"+managedMarker, []byte(markerText), 0o644, false)
		}
	}
	if ops, ok := env.T.(transport.SkillOps); ok && ops.HasNativeSkillOps() {
		if err := ops.SkillWrite(ctx, d, managedMarker, tb); err != nil {
			return "", err
		}
		return "copied", nil
	}
	script := fmt.Sprintf(`set -e
d=%[1]s
mkdir -p -- "$(dirname -- "$d")"
t=$(mktemp -d "$(dirname -- "$d")/.fam-tmp-%[2]s.XXXXXX")
trap 'rm -rf -- "$t"' EXIT
tar -xf - -C "$t"
chmod 755 "$t"
if [ -d "$d" ]; then
  [ -f "$d/%[3]s" ] || { echo "$d exists and FAM did not make it" >&2; exit 3; }
  rm -rf -- "$d"
fi
mv -- "$t" "$d"
trap - EXIT`, transport.Quote(d), src.Name, managedMarker)
	r, err := env.T.Run(ctx, transport.Cmd{Script: script, Stdin: tb, Label: "copy skill " + src.Name})
	if err != nil {
		return "", err
	}
	if r.Code != 0 {
		return "", &ExitError{Label: "copy skill", Code: r.Code, Stderr: r.Err()}
	}
	return "copied", nil
}

// SkillLinkTask links ~/.claude/skills/<name> to the skill.
type SkillLinkTask struct {
	base
	Name_  string
	loader *asyncSkill
	// replace is true when the last check found a folder of the user to replace with the link.
	replace bool
}

// Kind implements Task.
func (t *SkillLinkTask) Kind() string { return "symlink" }

// Name implements Task.
func (t *SkillLinkTask) Name() string { return "~/.claude/skills/" + t.Name_ }

func (t *SkillLinkTask) specReqs(env *Env) []transport.SpecReq {
	return []transport.SpecReq{specStat(false, env.Home(".claude/skills/"+t.Name_))}
}

// Check implements Task.
func (t *SkillLinkTask) Check(ctx context.Context, env *Env) (Check, error) {
	t.replace = false
	p := env.Home(".claude/skills/" + t.Name_)
	want := env.Home(agentsSkills + "/" + t.Name_)
	fi, err := env.T.Stat(ctx, p, false)
	if err != nil {
		return Check{}, err
	}
	switch {
	case !fi.Exists:
		if err := env.layoutProblem(ctx, t); err != nil {
			return Check{}, err
		}
		return Check{
			Status: Change,
			Detail: "link to " + want,
			Plan: &PrimPlan{
				Op:         transport.PrimOp{Op: "symlink", Label: "link skill " + t.Name_, Path: p, Target: want, IfMissing: true},
				TargetPath: p,
				WantTarget: want,
			},
		}, nil
	case fi.Type == "link" && fi.Target == want:
		return Check{Status: Satisfied}, nil
	}
	// Another path to the same folder: a relative link, or a link in place of ~/.claude/skills.
	r, err := env.ShOK(ctx, fmt.Sprintf("[ %s -ef %s ] && echo same; exit 0", transport.Quote(p), transport.Quote(want)), false, "compare "+p)
	if err != nil {
		return Check{}, err
	}
	if r.Out() == "same" {
		return Check{Status: Satisfied}, nil
	}
	if fi.Type == "dir" {
		src, err := t.source(ctx)
		if err != nil {
			return Check{}, err
		}
		same, err := ownSkillFolder(ctx, env, p, src)
		if err != nil {
			return Check{}, err
		}
		if same {
			t.replace = true
			return Check{Status: Change, Detail: replaceFolder}, nil
		}
	}
	return Check{}, conflict(fmt.Sprintf("%s exists and FAM did not make it. Remove or rename it, or rename the skill", p))
}

func (t *SkillLinkTask) source(ctx context.Context) (*SkillSource, error) {
	src, err := t.loader.wait(ctx)
	if err != nil {
		return nil, &skillLoadError{err: err}
	}
	return src, nil
}

// Apply implements Task.
func (t *SkillLinkTask) Apply(ctx context.Context, env *Env) (string, error) {
	p := env.Home(".claude/skills/" + t.Name_)
	want := env.Home(agentsSkills + "/" + t.Name_)
	remove := ""
	if t.replace {
		// Remove the folder only while the skill has the same content in ~/.agents/skills.
		// The rule for linked parents is only for the folder that FAM removes, as in Check.
		src, err := t.source(ctx)
		if err != nil {
			return "", err
		}
		if own, err := ownSkillFolder(ctx, env, p, src); err != nil {
			return "", err
		} else if !own {
			return "", conflict(fmt.Sprintf("%s changed. FAM does not replace it with a link", p))
		}
		if same, err := sameSkillFolder(ctx, env, want, src); err != nil {
			return "", err
		} else if !same {
			return "", conflict(fmt.Sprintf("%s changed. FAM does not replace %s with a link", want, p))
		}
		remove = fmt.Sprintf(`if [ %[1]s -ef %[2]s ]; then echo "the folder and the skill are the same folder" >&2; exit 1; fi
rm -rf -- %[1]s
`, transport.Quote(p), transport.Quote(want))
	}
	_, err := env.ShOK(ctx, fmt.Sprintf("set -e\n"+`%[3]smkdir -p -- "$(dirname -- %[1]s)"
ln -s -- %[2]s %[1]s`, transport.Quote(p), transport.Quote(want), remove), false, "link skill "+t.Name_)
	return "linked", err
}

// SkillPruneTask removes skills that FAM manages and that the config does not list any more.
type SkillPruneTask struct {
	base
	Keep map[string]bool
	// Legacy holds the folders of skills/ in the project that no bundle of the machine lists.
	// Earlier FAM versions copied them to every machine, so FAM does not remove them silently.
	Legacy map[string]bool
}

// Kind implements Task.
func (t *SkillPruneTask) Kind() string { return "skills" }

// Name implements Task.
func (t *SkillPruneTask) Name() string { return "remove old skills" }

// listScript prints the managed skills that the config does not keep.
func (t *SkillPruneTask) listScript(env *Env) string {
	keep := make([]string, 0, len(t.Keep))
	for n := range t.Keep {
		keep = append(keep, "'"+strings.ReplaceAll(n, "'", `'\''`)+"'")
	}
	sort.Strings(keep)
	skip := ""
	if len(keep) > 0 {
		skip = `case "$n" in ` + strings.Join(keep, "|") + `) continue ;; esac; `
	}
	return fmt.Sprintf(`d=%s
[ -d "$d" ] || exit 0
for m in "$d"/*/%s; do [ -f "$m" ] || continue; n=$(basename "$(dirname "$m")"); %sprintf '%%s\n' "$n"; done; exit 0`, transport.Quote(env.Home(agentsSkills)), managedMarker, skip)
}

func (t *SkillPruneTask) specReqs(env *Env) []transport.SpecReq {
	return []transport.SpecReq{specExec(false, t.listScript(env), 10*time.Minute)}
}

func (t *SkillPruneTask) stale(ctx context.Context, env *Env) ([]string, error) {
	r, err := env.ShOK(ctx, t.listScript(env), false, "list managed skills")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range strings.Split(r.Out(), "\n") {
		n = strings.TrimSpace(n)
		if n != "" && !t.Keep[n] {
			if t.Legacy[n] {
				return nil, conflict(fmt.Sprintf("FAM no longer copies the folders of skills/ to every machine, and no bundle of this machine lists the skill %[1]q. Add `new fam.AgentSkill { source = \"../skills/%[1]s\" }` to a bundle in bundles/ to keep it, or add it with `state = \"absent\"` to remove it", n))
			}
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
}

// Check implements Task.
func (t *SkillPruneTask) Check(ctx context.Context, env *Env) (Check, error) {
	s, err := t.stale(ctx, env)
	if err != nil {
		return Check{}, err
	}
	if len(s) == 0 {
		return Check{Status: Satisfied}, nil
	}
	return Check{Status: Change, Detail: "remove " + strings.Join(s, ", ")}, nil
}

// Apply implements Task. It also removes the Claude link of each removed skill.
func (t *SkillPruneTask) Apply(ctx context.Context, env *Env) (string, error) {
	s, err := t.stale(ctx, env)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("set -e\n")
	for _, n := range s {
		d := env.Home(agentsSkills + "/" + n)
		l := env.Home(".claude/skills/" + n)
		fmt.Fprintf(&b, "if [ -L %[1]s ] && { [ \"$(readlink -- %[1]s)\" = %[2]s ] || [ %[1]s -ef %[2]s ]; }; then rm -f -- %[1]s; fi\n", transport.Quote(l), transport.Quote(d))
		fmt.Fprintf(&b, "[ -f %[1]s/%[2]s ] && rm -rf -- %[1]s\n", transport.Quote(d), managedMarker)
	}
	_, err = env.ShOK(ctx, b.String(), false, "remove old skills")
	return "removed " + strings.Join(s, ", "), err
}

// skillsSection removes the managed skills that the config no longer lists. keep holds the
// skills of the bundles; listed holds every skill name that a bundle of the machine lists, also
// an absent or skipped one.
func skillsSection(env *Env, keep, listed map[string]bool) (Section, error) {
	g := base{group: "skills"}
	sec := Section{Name: "skills"}
	legacy := map[string]bool{}
	dir := filepath.Join(env.Project.Base, "skills")
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return sec, err
	}
	for _, e := range entries {
		if _, err := os.Stat(filepath.Join(dir, e.Name(), "SKILL.md")); err == nil && !listed[e.Name()] {
			legacy[e.Name()] = true
		}
	}
	sec.Tasks = append(sec.Tasks, &SkillPruneTask{base: g, Keep: keep, Legacy: legacy})
	return sec, nil
}

// SkillRemoveTask removes one skill that FAM manages, and its Claude link: a skill task with
// the state "absent", or a skill of an absent bundle. A folder that FAM did not make stays.
type SkillRemoveTask struct {
	base
	Name_ string
	units []Unit
}

// Restarts implements Restarter.
func (t *SkillRemoveTask) Restarts() []Unit { return t.units }

// Kind implements Task.
func (t *SkillRemoveTask) Kind() string { return "skill" }

// Name implements Task.
func (t *SkillRemoveTask) Name() string { return t.Name_ }

func (t *SkillRemoveTask) script(env *Env) string {
	d := transport.Quote(env.Home(agentsSkills + "/" + t.Name_))
	l := transport.Quote(env.Home(".claude/skills/" + t.Name_))
	return fmt.Sprintf(`d=%[1]s; l=%[2]s
mine=; [ -f "$d/%[3]s" ] && mine=1
link=; [ -L "$l" ] && { [ "$(readlink -- "$l")" = "$d" ] || [ "$l" -ef "$d" ]; } && link=1
other=; [ -z "$mine" ] && { [ -n "$link" ] || [ -e "$d" ] || [ -L "$d" ]; } && other=1
[ -n "$mine" ] || link=`, d, l, managedMarker)
}

func (t *SkillRemoveTask) checkScript(env *Env) string {
	return t.script(env) + "\n" + `[ -z "$other" ] || echo other; [ -z "$mine$link" ] || echo change; exit 0`
}

func (t *SkillRemoveTask) specReqs(env *Env) []transport.SpecReq {
	return []transport.SpecReq{specExec(false, t.checkScript(env), 10*time.Minute)}
}

// Check implements Task.
func (t *SkillRemoveTask) Check(ctx context.Context, env *Env) (Check, error) {
	r, err := env.ShOK(ctx, t.checkScript(env), false, "check skill "+t.Name_)
	if err != nil {
		return Check{}, err
	}
	if strings.TrimSpace(r.Out()) == "change" {
		return Check{Status: Change, Detail: "remove"}, nil
	}
	if t.orphan != nil && strings.TrimSpace(r.Out()) == "other" {
		return t.orphan.leave("there is no skill folder with the marker of FAM"), nil
	}
	return Check{Status: Satisfied}, nil
}

// Apply implements Task.
func (t *SkillRemoveTask) Apply(ctx context.Context, env *Env) (string, error) {
	_, err := env.ShOK(ctx, t.script(env)+"\n"+`set -e
[ -z "$link" ] || rm -f -- "$l"
[ -z "$mine" ] || rm -rf -- "$d"`, false, "remove skill "+t.Name_)
	return "removed", err
}
