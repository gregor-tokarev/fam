package engine

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/gregor-tokarev/fam/internal/config"
	"github.com/gregor-tokarev/fam/internal/facts"
	"github.com/gregor-tokarev/fam/internal/pklgen/bundle"
	pklmanager "github.com/gregor-tokarev/fam/internal/pklgen/tasks/manager"
	"github.com/gregor-tokarev/fam/internal/secrets"
	"github.com/gregor-tokarev/fam/internal/transport"
)

// Import is what FAM found on this machine and can write as a project.
type Import struct {
	Machine string
	Facts   facts.Facts
	Agents  []string
	Bundles []ImportBundle
	Skills  []*SkillSource
	// Shared is the text of instructions/AGENTS.md, and Claude of instructions/CLAUDE.md. Both are
	// templates: rendering gives the text of the machine.
	Shared, Claude string
	// Gaps are the things that FAM saw and does not write into the project.
	Gaps []ImportGap
	// Managed describes what another FAM project already manages on this machine.
	Managed ImportManaged
}

// ImportBundle is a standard bundle whose tool is on the machine.
type ImportBundle struct {
	// Call is the Pkl expression, for example `std.git.github()`.
	Call    string   `json:"call"`
	Secrets []string `json:"secrets,omitempty"`
	skills  []string
}

// ImportCandidate is a standard bundle that can match the machine.
type ImportCandidate struct {
	Call   string
	Bundle bundle.Bundle
}

// ImportGap is one thing that is not in the project, and why.
type ImportGap struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// ImportManaged is what another FAM project manages. Skills holds the managed skills that the new
// project does not list: an apply of the new project removes them.
type ImportManaged struct {
	Found   bool     `json:"found"`
	Skills  []string `json:"skills,omitempty"`
	Secrets bool     `json:"secrets,omitempty"`
}

type importer struct {
	env *Env
	out *Import
}

func (im *importer) gap(name, format string, a ...any) {
	im.out.Gaps = append(im.out.Gaps, ImportGap{Name: name, Reason: fmt.Sprintf(format, a...)})
}

// ScanMachine reads this machine for `fam import`. It uses the checks of the tasks, which change
// nothing, so a found item is one that `fam plan` also finds. std returns the standard bundles
// for the facts of the machine, in the order of the new config.
func ScanMachine(ctx context.Context, std func(context.Context, facts.Facts) ([]ImportCandidate, error)) (*Import, error) {
	t := transport.NewLocal("cockpit", nil, nil)
	f, err := facts.Collect(ctx, t, "", true, nil)
	if err != nil {
		return nil, err
	}
	name, _, _ := strings.Cut(f.Hostname, ".")
	if !skillName.MatchString(name) { // the rule of a machine name is the same
		name = "cockpit"
	}
	f.Machine = name
	// npm writes a log for each command, also for a query.
	os.Setenv("npm_config_logs_max", "0")
	os.Setenv("npm_config_update_notifier", "false")
	t.SetOS(f.OS)
	t.Shell = f.Shell
	im := &importer{
		env: &Env{T: t, Facts: f, Machine: config.Machine{Name: name, Cockpit: true}, withoutFAM: true},
		out: &Import{Machine: name, Facts: f},
	}
	if err := im.agents(ctx); err != nil {
		return nil, err
	}
	candidates, err := std(ctx, f)
	if err != nil {
		return nil, err
	}
	if err := im.bundles(ctx, candidates); err != nil {
		return nil, err
	}
	if err := im.skills(ctx); err != nil {
		return nil, err
	}
	if err := im.instructions(ctx); err != nil {
		return nil, err
	}
	return im.out, im.managed()
}

// problem returns why a task does not accept the machine as it is, or "".
func (im *importer) problem(ctx context.Context, t Task) string {
	if _, err := check(ctx, im.env, t); err != nil {
		return reason(err)
	}
	return ""
}

// reason is the text of a check error for the report. The output of a command can hold secrets, so
// it is not part of the reason.
func reason(err error) string {
	var ee *ExitError
	if errors.As(err, &ee) {
		return fmt.Sprintf("%s failed with exit code %d", ee.Label, ee.Code)
	}
	return firstLine(err.Error())
}

func (im *importer) agents(ctx context.Context) error {
	names := make([]string, 0, len(agentDefs))
	for n := range agentDefs {
		names = append(names, n)
	}
	sort.Strings(names)
	var settings []string
	for _, n := range names {
		sec, err := agentsSection(im.env, &config.Spec{Agents: []config.AgentSpec{{Name: n}}})
		if err != nil {
			return err
		}
		// The first task is the CLI. The others are the links to the instructions and the skills.
		c, err := check(ctx, im.env, sec.Tasks[0])
		if err != nil {
			return errors.New(reason(err))
		}
		if c.Status != Satisfied {
			continue
		}
		why := ""
		for _, t := range sec.Tasks[1:] {
			if why = im.problem(ctx, t); why != "" {
				break
			}
		}
		if why != "" {
			im.gap("agent "+n, "%s", why)
			continue
		}
		im.out.Agents = append(im.out.Agents, n)
		if p := agentDefs[n].settings; exists(im.env.Path(p)) {
			settings = append(settings, p)
		}
	}
	if len(settings) > 0 {
		im.gap(strings.Join(settings, ", "), "agent settings can hold secrets, so FAM did not read them. Apply keeps them. To manage keys, add `settings` to agents.pkl")
	}
	return nil
}

// bundles finds the standard bundles with a satisfied check of each task. A bundle whose tool is
// on the machine in another way is a gap: FAM would install the tool a second time.
func (im *importer) bundles(ctx context.Context, candidates []ImportCandidate) error {
	type result struct {
		b   *ImportBundle
		gap string
		err error
	}
	results := make([]result, len(candidates))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i, c := range candidates {
		if !c.Bundle.Supported {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			r := &results[i]
			r.b, r.gap, r.err = im.bundle(ctx, config.BundleUse{Bundle: c.Bundle, State: "present", Origin: "config"}, c.Call)
		}()
	}
	wg.Wait()
	for i, r := range results {
		switch {
		case r.err != nil:
			return r.err
		case r.b != nil:
			im.out.Bundles = append(im.out.Bundles, *r.b)
		case r.gap != "":
			im.gap(candidates[i].Call, "%s", r.gap)
		}
	}
	return nil
}

// bundle returns the bundle when it matches the machine, or the reason when only its tool is there.
func (im *importer) bundle(ctx context.Context, u config.BundleUse, call string) (*ImportBundle, string, error) {
	// Without the skills first: FAM downloads them only for a tool that is on the machine.
	tools := func(u config.BundleUse) ([]Task, error) {
		sec, err := bundleSection(ctx, u, im.env.Facts, true)
		return slices.DeleteFunc(sec.Tasks, isSkillTask), err
	}
	ts, err := tools(u)
	if err != nil {
		return nil, "", err
	}
	var binaries []string
	npm := true
	for _, t := range ts {
		switch x := t.(type) {
		case *PackageTask:
			binaries = append(binaries, x.bin(im.env))
			npm = npm && x.Manager == "npm"
		case *GitHubReleaseTask:
			binaries = append(binaries, x.Binary)
		}
	}
	if len(binaries) == 0 {
		return nil, "", nil
	}
	files := map[string]string{} // the real file of each program
	for _, b := range binaries {
		r, err := im.env.UserScript(ctx, "command -v "+transport.Quote(b), false, "find "+b, 0)
		if err != nil {
			return nil, "", err
		}
		if r.Code != 0 {
			return nil, "", nil
		}
		if files[b], err = filepath.EvalSymlinks(r.Out()); err != nil {
			files[b] = r.Out() // for example a shell builtin
		}
	}
	why := im.unsatisfied(ctx, ts, files)
	if why != "" && npm {
		// The same npm package can come from another package manager of npm packages.
		for _, m := range []pklmanager.Manager{"vite", "bun"} {
			v := u
			v.Bundle.Manager = &m
			if ts, err := tools(v); err != nil {
				return nil, "", err
			} else if im.unsatisfied(ctx, ts, files) == "" {
				u, why = v, ""
				call += fmt.Sprintf(".withManager(%q)", string(m))
				break
			}
		}
	}
	if why != "" {
		return nil, fmt.Sprintf("`%s` is on this machine, but not as this bundle sets it up (%s)", path.Base(binaries[0]), why), nil
	}
	b := &ImportBundle{Call: call, Secrets: append([]string{}, u.Bundle.RequiredSecrets...)}
	sec, err := bundleSection(ctx, u, im.env.Facts, false)
	if err != nil {
		return nil, "", err
	}
	for _, t := range sec.Tasks {
		if !isSkillTask(t) {
			continue
		}
		if st, ok := t.(*SkillTask); ok {
			b.skills = append(b.skills, st.skillName())
			if !exists(st.dir(im.env)) {
				return nil, fmt.Sprintf("the tool is on this machine, but its skill %s is not. Add the bundle to install the skill", st.skillName()), nil
			}
		}
		c, err := check(ctx, im.env, t)
		if err != nil {
			return nil, "the tool is on this machine, but its skill does not match: " + reason(err), nil
		}
		if _, ok := t.(*SkillTask); ok && c.Status != Satisfied && c.Detail != takeOver {
			return nil, "the tool is on this machine, but its skill " + t.(*SkillTask).skillName() + " has other content", nil
		}
	}
	return b, "", nil
}

func isSkillTask(t Task) bool {
	_, link := t.(*SkillLinkTask)
	return link || isSkill(t)
}

// mayOwn reports whether the program at file can come from the package. The query commands of npm,
// bun, and Vite+ write logs and folders on a machine that does not use them, and an import must
// change nothing. So FAM asks one of them only about a program that it installed.
func mayOwn(mgr, pkg, file string) bool {
	switch mgr {
	case "npm":
		return strings.Contains(file, "/node_modules/"+pkg+"/") && !strings.Contains(file, "/install/global/node_modules/")
	case "bun":
		return strings.Contains(file, "/install/global/node_modules/"+pkg+"/")
	case "vite":
		return path.Base(file) == "vp" // each program of Vite+ is a link to vp
	}
	return true
}

// unsatisfied returns the first difference between the tasks and the machine, or "". files has the
// real file of each program.
func (im *importer) unsatisfied(ctx context.Context, ts []Task, files map[string]string) string {
	for _, t := range ts {
		if pt, ok := t.(*PackageTask); ok && !mayOwn(pt.Manager, pt.PackageName, files[pt.bin(im.env)]) {
			return "FAM would install the package " + pt.Name() + " too"
		}
		c, err := check(ctx, im.env, t)
		if err != nil {
			return reason(err)
		}
		if c.Status != Satisfied {
			if _, ok := t.(*PackageTask); ok {
				return "FAM would install the package " + t.Name() + " too"
			}
			return t.Name()
		}
	}
	return ""
}

// skills finds the skills that no FAM project manages.
func (im *importer) skills(ctx context.Context) error {
	inBundle := map[string]bool{}
	for _, b := range im.out.Bundles {
		for _, n := range b.skills {
			inBundle[n] = true
		}
	}
	names := map[string]bool{}
	for _, dir := range []string{agentsSkills, ".claude/skills"} {
		entries, err := os.ReadDir(im.env.Home(dir))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		for _, e := range entries {
			// Tools keep their own data in hidden folders.
			if !strings.HasPrefix(e.Name(), ".") {
				names[e.Name()] = true
			}
		}
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)
	for _, n := range sorted {
		if inBundle[n] {
			continue
		}
		dir, link := im.env.Home(agentsSkills+"/"+n), im.env.Home(".claude/skills/"+n)
		if exists(dir + "/" + managedMarker) {
			im.out.Managed.Skills = append(im.out.Managed.Skills, n)
			continue
		}
		if !exists(dir) {
			dir = link
		}
		src, why := importSkill(n, dir)
		if why == "" {
			loader := resolvedSkill(src)
			for _, t := range []Task{&SkillTask{loader: loader}, &SkillLinkTask{Name_: n, loader: loader}} {
				if why = im.problem(ctx, t); why != "" {
					break
				}
			}
		}
		if why != "" {
			im.gap("skill "+n, "%s", why)
			continue
		}
		im.out.Skills = append(im.out.Skills, src)
	}
	return nil
}

// secretFile matches the names of files that usually hold secrets.
var secretFile = regexp.MustCompile(`(?i)^(\.env(\..+)?|\.netrc|\.npmrc|\.pypirc|id_(rsa|dsa|ecdsa|ed25519)|credentials(\.json)?|.*\.(pem|key|p12|pfx))$`)

// secretValue matches the common forms of tokens and private keys.
var secretValue = regexp.MustCompile(`-----BEGIN [A-Z ]*PRIVATE KEY-----|\b(sk-[A-Za-z0-9_-]{20,}|gh[pousr]_[A-Za-z0-9]{30,}|github_pat_[A-Za-z0-9_]{30,}|glpat-[A-Za-z0-9_-]{20,}|xox[abeprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{35}|npm_[A-Za-z0-9]{36})`)

// secretText matches forms that always hold a secret: an authorization header, a quoted value or a
// whole NAME=value line with a secret name, and a password in a URL.
var secretText = regexp.MustCompile(`(?im)authorization["']?[ \t]*[:=][ \t]*["']?(?:bearer|basic|token)[ \t]+([^\s"']{8,})` +
	`|` + secretName + `["']?[ \t]*[:=][ \t]*["']([^\s"']{8,})["']` +
	`|^[ \t]*(?:export[ \t]+)?[A-Z0-9_]*` + secretName + `=([^\s"'()]{8,})[ \t]*$` +
	`|[a-z][a-z0-9+.-]*://[^\s/:@]*:([^\s/@]+)@`)

// secretWord matches forms that are also normal text or code. They count only with a digit.
var secretWord = regexp.MustCompile(`(?i)(?:` + secretName + `["']?[ \t]*[:=][ \t]*|\b(?:bearer|basic)[ \t]+)(?:"([^"\n]{8,})"|'([^'\n]{8,})'|([A-Za-z0-9+/_.~=-]{8,}))`)

const secretName = `(?:token|secret|passw(?:or)?d|api_?key|access_?key|private_?key|credentials?)`

// placeholder matches the example values of documentation.
var placeholder = regexp.MustCompile(`(?i)^(\$.*|<.*|\{.*|x+|\*+|\.+|pass(word)?|secret|token|.*(your|example|placeholder|changeme).*)$`)

// hasSecret reports whether a text looks like it holds a secret. It is strict: a false alarm leaves
// a file out of the project, and the report names it.
func hasSecret(data []byte) bool {
	if secretValue.Match(data) {
		return true
	}
	for _, m := range secretText.FindAllSubmatch(data, -1) {
		if !placeholder.Match(bytes.Join(m[1:], nil)) {
			return true
		}
	}
	for _, m := range secretWord.FindAllSubmatch(data, -1) {
		if v := bytes.Join(m[1:], nil); !placeholder.Match(v) && bytes.ContainsAny(v, "0123456789") {
			return true
		}
	}
	return false
}

// importSkill reads a skill folder, or returns why FAM does not copy it into a project.
func importSkill(name, dir string) (*SkillSource, string) {
	if !skillName.MatchString(name) {
		return nil, "the name is not valid for FAM: use letters, digits, '.', '_', and '-'"
	}
	if fi, err := os.Lstat(dir); err != nil {
		return nil, err.Error()
	} else if fi.Mode()&os.ModeSymlink != 0 {
		return nil, dir + " is a link to a folder in another place. FAM needs a real folder"
	}
	if exists(dir + "/" + managedMarker) {
		return nil, dir + " has the marker of FAM, but FAM keeps its skills in ~/.agents/skills"
	}
	if !exists(dir + "/SKILL.md") {
		return nil, dir + " has no SKILL.md"
	}
	files, size := 0, int64(0)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		switch {
		case d.Name() == ".git":
			return errors.New("it is a Git checkout. List its repository with `new fam.AgentSkill { source = \"https://github.com/…\" }`")
		case d.IsDir():
			return nil
		case !d.Type().IsRegular():
			return fmt.Errorf("%s is not a regular file (for example a link)", rel)
		case secretFile.MatchString(d.Name()):
			return fmt.Errorf("%s can hold secrets", rel)
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		files++
		size += fi.Size()
		if files > maxSkillFiles || size > maxSkillBytes {
			return fmt.Errorf("it has more than %d files or %d MiB", maxSkillFiles, maxSkillBytes>>20)
		}
		return nil
	})
	if err != nil {
		return nil, err.Error()
	}
	src, err := loadSkill(name, dir, "import")
	if err != nil {
		return nil, err.Error()
	}
	for _, f := range src.files {
		if hasSecret(f.data) {
			return nil, f.rel + " contains text that looks like a secret"
		}
	}
	return src, ""
}

// Write copies the files of the skill into dir.
func (s *SkillSource) Write(dir string) error {
	for _, f := range s.files {
		p := filepath.Join(dir, filepath.FromSlash(f.rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if f.exec {
			mode = 0o755
		}
		if err := os.WriteFile(p, f.data, mode); err != nil {
			return err
		}
	}
	return nil
}

// instructions reads the instruction files. FAM gives the shared text to every agent, and Claude
// also gets the text of instructions/CLAUDE.md.
func (im *importer) instructions(ctx context.Context) error {
	read := func(p string) (string, error) {
		data, err := os.ReadFile(im.env.Path(p))
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
		if line, body, ok := bytes.Cut(data, []byte("\n")); ok && bytes.HasPrefix(line, []byte(managedPrefix)) {
			im.out.Managed.Found = true
			data = body
		}
		if hasSecret(data) {
			im.gap(p, "it contains text that looks like a secret. Apply replaces this file (FAM saves a copy)")
			return "", nil
		}
		return strings.Trim(string(data), "\n"), nil
	}
	// The files that agents read come first, then the files in ~/.agents.
	shared := []string{"~/.codex/AGENTS.md"}
	for _, n := range im.out.Agents {
		for _, l := range agentDefs[n].links {
			if l.target == "~/.agents/AGENTS.md" {
				shared = append(shared, l.path)
			}
		}
	}
	first := func(paths []string) (text, from string, err error) {
		seen := map[string]bool{}
		for _, p := range paths {
			real, err := filepath.EvalSymlinks(im.env.Path(p))
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				im.gap(p, "FAM cannot read it: %v", err)
				continue
			}
			if err != nil || seen[real] {
				continue // missing, or a link to a file that FAM already read
			}
			seen[real] = true
			s, err := read(p)
			switch {
			case err != nil:
				return "", "", err
			case s == "" || s == text:
			case text == "":
				text, from = s, p
			default:
				im.gap(p, "it differs from %s, which the project uses. Apply replaces this file (FAM saves a copy)", from)
			}
		}
		return text, from, nil
	}
	agents, sharedFrom, err := first(append(shared, "~/.agents/AGENTS.md"))
	if err != nil {
		return err
	}
	claude, claudeFrom, err := first([]string{"~/.claude/CLAUDE.md", "~/.agents/CLAUDE.md"})
	if err != nil {
		return err
	}
	if agents != "" && claude != "" {
		own := withoutShared(claude, agents)
		if !strings.HasPrefix(claude, agents) {
			im.gap(claudeFrom, "it does not start with the text of %s. FAM gives that text to every agent, so Claude also gets it", sharedFrom)
		}
		claude = own
	}
	for _, l := range strings.Split(agents+"\n"+claude, "\n") {
		if strings.HasPrefix(l, "@") {
			im.gap("instruction imports", "the instructions have lines like `@file`. FAM keeps the lines, but it does not copy the files")
			break
		}
	}
	im.out.Shared, im.out.Claude = templateText(agents), templateText(claude)
	for _, p := range []string{"~/.agents/AGENTS.md", "~/.agents/CLAUDE.md"} {
		if why := im.problem(ctx, &ManagedFileTask{Path: p}); why != "" {
			im.gap(p, "%s. Fix this before the first apply", why)
		}
	}
	return nil
}

// withoutShared removes the shared text from the text of Claude: as the start of the text, or else
// each section (a heading with its text) that is also in the shared text.
func withoutShared(claude, shared string) string {
	if rest, ok := strings.CutPrefix(claude, shared); ok && (rest == "" || rest[0] == '\n') {
		return strings.Trim(rest, "\n")
	}
	have := map[string]bool{}
	for _, s := range markdownSections(shared) {
		have[s] = true
	}
	var own []string
	for _, s := range markdownSections(claude) {
		if !have[s] {
			own = append(own, s)
		}
	}
	return strings.Join(own, "\n\n")
}

// markdownSections splits a text before each heading that is not in a code block.
func markdownSections(text string) []string {
	var out []string
	var cur []string
	fence := false
	flush := func() {
		if s := strings.Trim(strings.Join(cur, "\n"), "\n"); s != "" {
			out = append(out, s)
		}
		cur = nil
	}
	for _, l := range strings.Split(text, "\n") {
		if t := strings.TrimSpace(l); strings.HasPrefix(t, "```") || strings.HasPrefix(t, "~~~") {
			fence = !fence
		}
		if !fence && strings.HasPrefix(l, "#") {
			flush()
		}
		cur = append(cur, l)
	}
	flush()
	return out
}

// templateText returns a template that renders to text.
func templateText(text string) string {
	if text == "" {
		return ""
	}
	return strings.ReplaceAll(text, "{{", "{{`{{`}}") + "\n"
}

// managed finds what another FAM project manages on this machine.
func (im *importer) managed() error {
	m := &im.out.Managed
	// Read only the first line: the next lines hold the secret values.
	if f, err := os.Open(im.env.Home(secretsFile)); err == nil {
		defer f.Close()
		line, _ := bufio.NewReaderSize(f, 16).ReadString('\n')
		m.Secrets = line == strings.SplitAfter(secrets.Header, "\n")[0]
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	m.Found = m.Found || m.Secrets || len(m.Skills) > 0 || exists(im.env.Home(envFile))
	return nil
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}
