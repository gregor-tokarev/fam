package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unicode"

	"github.com/gregor-tokarev/fam/internal/config"
	"github.com/gregor-tokarev/fam/internal/facts"
	"github.com/gregor-tokarev/fam/internal/output"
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
	// Effects are the changes of the first apply to things that the user made.
	Effects []string
	// Managed describes what another FAM project already manages on this machine.
	Managed ImportManaged
}

// ImportBundle is a standard bundle whose tool is on the machine.
type ImportBundle struct {
	// Call is the Pkl expression, for example `std.git.github()`.
	Call    string   `json:"call"`
	Secrets []string `json:"secrets,omitempty"`
	name    string
	skills  []string
}

// ImportSkillsBundle is the name of the bundle with the imported skills.
const ImportSkillsBundle = "my-skills"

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
//
// Bundles holds the bundles in the record of the machine that the new project does not list: an
// apply removes what FAM installed for them. Left holds those with nothing that FAM can remove, and
// Shared the recorded bundles that the new project lists.
type ImportManaged struct {
	Found   bool     `json:"found"`
	Bundles []string `json:"bundles,omitempty"`
	Left    []string `json:"leftBundles,omitempty"`
	Shared  []string `json:"sharedBundles,omitempty"`
	Skills  []string `json:"skills,omitempty"`
	Secrets bool     `json:"secrets,omitempty"`
}

type importer struct {
	env *Env
	out *Import
	// broken holds the parents that are not folders and are in the report.
	broken map[string]bool
}

// brokenParent reports whether something above rel (relative to the home folder) is not a folder, as
// layoutProblem does. The report names it once.
func (im *importer) brokenParent(rel string) bool {
	for d := path.Dir(rel); d != "."; d = path.Dir(d) {
		if fi, err := os.Stat(im.env.Home(d)); exists(im.env.Home(d)) && (err != nil || !fi.IsDir()) {
			if !im.broken[d] {
				im.broken[d] = true
				im.gap("~/"+d, "it is not a folder and does not lead to one. FAM needs a folder there. Replace or remove it. Fix this before the first apply")
			}
			return true
		}
	}
	return false
}

func (im *importer) gap(name, format string, a ...any) {
	im.out.Gaps = append(im.out.Gaps, ImportGap{Name: printable(name), Reason: printable(fmt.Sprintf(format, a...))})
}

func (im *importer) effect(format string, a ...any) {
	im.out.Effects = append(im.out.Effects, printable(fmt.Sprintf(format, a...)))
}

// printable makes a text safe for a terminal: a file name can have control characters.
func printable(s string) string {
	if strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return strings.ReplaceAll(strings.Trim(strconv.Quote(s), `"`), `\"`, `"`)
	}
	return s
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
		out: &Import{Machine: name, Facts: f}, broken: map[string]bool{},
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
	im.skills(ctx)
	im.instructions(ctx)
	im.effects(ctx)
	im.managed(ctx)
	return im.out, ctx.Err()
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
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return "FAM cannot read " + pe.Path + ": " + pe.Err.Error()
	}
	return firstLine(err.Error())
}

// reasonFor is reason for a line of the report that starts with the path p.
func (im *importer) reasonFor(p string, err error) string {
	why := reason(err)
	if rest, ok := strings.CutPrefix(why, im.env.Path(p)+" "); ok {
		why = "it " + rest
	}
	return hideSecret(why)
}

func (im *importer) agents(ctx context.Context) error {
	names := make([]string, 0, len(agentDefs))
	for n := range agentDefs {
		names = append(names, n)
	}
	sort.Strings(names)
	var settings []string
	linked := false
	for _, n := range names {
		before, after, err := agentsSections(im.env, &config.Spec{Agents: []config.AgentSpec{{Name: n}}})
		if err != nil {
			return err
		}
		// The first task is the CLI. The others are its settings and the links to the instructions
		// and the skills.
		tasks := append(before.Tasks, after.Tasks...)
		c, err := check(ctx, im.env, tasks[0])
		if err != nil {
			im.gap("agent "+n, "%s", reason(err))
			continue
		}
		if c.Status != Satisfied {
			continue
		}
		why, merge := "", ""
		for _, t := range tasks[1:] {
			c, err := check(ctx, im.env, t)
			if err != nil && c.Status != Conflict { // effects reports a conflict of the folders
				why = reason(err)
				break
			}
			if _, ok := t.(*MergeTask); ok && err != nil {
				im.gap(agentDefs[n].settings, "%s. Fix this before the first apply", im.reasonFor(agentDefs[n].settings, err))
			} else if ok && c.Status == Change {
				merge = hideSecret(c.Detail)
			}
		}
		if why != "" {
			im.gap("agent "+n, "%s", why)
			continue
		}
		im.out.Agents = append(im.out.Agents, n)
		if p := agentDefs[n].settings; exists(im.env.Path(p)) {
			settings = append(settings, p)
			linked = linked || isLink(im.env.Path(p))
			if merge != "" {
				im.effect("changes %s, because the agent needs it to read the instructions: %s", p, merge)
			}
		}
	}
	if len(settings) > 0 {
		links := ""
		if linked {
			links = " A file that is a link stays a link."
		}
		im.gap(strings.Join(settings, ", "), "agent settings can hold secrets, so FAM does not copy them. Apply keeps them, except for a change that this report names.%s To manage keys, add `settings` to agents.pkl", links)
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
	if ctx.Err() != nil {
		return ctx.Err()
	}
	for i, r := range results {
		switch {
		case r.err != nil:
			im.gap(candidates[i].Call, "%s", reason(r.err))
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
	b := &ImportBundle{Call: call, name: u.Bundle.Name, Secrets: append([]string{}, u.Bundle.RequiredSecrets...)}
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
func (im *importer) skills(ctx context.Context) {
	inBundle := map[string]bool{}
	for _, b := range im.out.Bundles {
		for _, n := range b.skills {
			inBundle[n] = true
		}
	}
	names := map[string]bool{}
	for _, dir := range []string{agentsSkills, ".claude/skills"} {
		if im.brokenParent(dir + "/skill") {
			continue
		}
		entries, err := os.ReadDir(im.env.Home(dir))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			im.gap("~/"+dir, "FAM cannot read the folder: %s. Fix this before the first apply", cause(err))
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
	var taken, replaced []string
	for _, n := range sorted {
		if inBundle[n] {
			continue
		}
		hidden := secretValue().MatchString(n)
		if exists(im.env.Home(agentsSkills + "/" + n + "/" + managedMarker)) {
			if hidden {
				n = "a skill with a name that looks like a secret"
			}
			im.out.Managed.Skills = append(im.out.Managed.Skills, printable(n))
			continue
		}
		if hidden {
			im.gap("a skill", "the name of its folder looks like a secret, so FAM does not show it")
			continue
		}
		dir, link := im.env.Home(agentsSkills+"/"+n), im.env.Home(".claude/skills/"+n)
		if !exists(dir) {
			dir = link
		}
		src, why := importSkill(n, dir)
		var details []string
		if why == "" {
			loader := resolvedSkill(src)
			for _, t := range []Task{&SkillTask{loader: loader}, &SkillLinkTask{Name_: n, loader: loader}} {
				c, err := check(ctx, im.env, t)
				if err != nil {
					rel := ".claude/skills/" + n
					if t.Kind() == "skill" {
						rel = agentsSkills + "/" + n
					}
					if c.Status == Conflict && im.brokenParent(rel) {
						continue // the plan has this conflict until the user fixes the link
					}
					why = reason(err)
					if c.Status == Conflict && (im.linkedParent(dir) || im.linkedParent(link)) {
						why = "its folder is behind a link to another place, for example a dotfiles repository. FAM does not change the files there"
					}
					break
				}
				details = append(details, c.Detail)
			}
		}
		if why != "" {
			im.gap("skill "+n, "%s", why)
			continue
		}
		im.out.Skills = append(im.out.Skills, src)
		if slices.Contains(details, takeOver) {
			taken = append(taken, n)
		}
		if slices.Contains(details, replaceFolder) {
			replaced = append(replaced, n)
		}
	}
	if len(taken) > 0 {
		im.effect("takes over these skill folders in ~/.agents/skills. From then on, FAM updates and removes them with the project: %s", strings.Join(taken, ", "))
	}
	if len(replaced) > 0 {
		im.effect("replaces these skill folders in ~/.claude/skills with links to the same files in ~/.agents/skills: %s", strings.Join(replaced, ", "))
	}
	im.agentSkills(names)
}

// agentSkills finds the skills in the own folders of the agents. names are the skills in
// ~/.agents/skills and ~/.claude/skills.
func (im *importer) agentSkills(names map[string]bool) {
	digests := map[string]string{}
	for _, s := range im.out.Skills {
		digests[s.Name] = s.digest()
	}
	for _, a := range im.out.Agents {
		dir := agentDefs[a].skills
		if dir == "" || sameFile(im.env.Home(dir), im.env.Home(agentsSkills)) || sameFile(im.env.Home(dir), im.env.Home(".claude/skills")) {
			continue
		}
		entries, err := os.ReadDir(im.env.Home(dir))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			im.gap("~/"+dir, "FAM cannot read the folder: %s", cause(err))
		}
		var copied []string
		for _, e := range entries {
			n := e.Name()
			switch {
			case strings.HasPrefix(n, "."):
				continue
			case secretValue().MatchString(n):
				im.gap("a skill in ~/"+dir, "the name of its folder looks like a secret, so FAM does not show it")
				continue
			}
			src, why := importSkill(n, im.env.Home(dir+"/"+n))
			switch {
			case why != "":
			case digests[n] == src.digest():
				continue // the same skill is in the project
			case names[n] || digests[n] != "":
				why = "another skill with this name is on this machine. The agent uses the one in ~/.agents/skills"
			}
			if why != "" {
				im.gap("skill ~/"+dir+"/"+n, "%s", why)
				continue
			}
			digests[n] = src.digest()
			im.out.Skills = append(im.out.Skills, src)
			copied = append(copied, n)
		}
		if len(copied) > 0 {
			im.effect("copies these skills from ~/%s to ~/.agents/skills, so every agent gets them. The old folders stay, and you can remove them after the apply: %s", dir, strings.Join(copied, ", "))
		}
	}
}

// linkedParent reports whether one of the two folders above p is a link.
func (im *importer) linkedParent(p string) bool {
	for _, d := range []string{filepath.Dir(p), filepath.Dir(filepath.Dir(p))} {
		if fi, err := os.Lstat(d); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

// cause is the reason of a file error without the path.
func cause(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return err.Error()
}

// lazyRegexp compiles a pattern at its first use: only an import needs these patterns.
func lazyRegexp(pattern string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(pattern) })
}

// secretFile matches the names of files that usually hold secrets.
var secretFile = lazyRegexp(`(?i)^(.*\.env(\..+)?|\.netrc|\.npmrc|\.pypirc|\.git-credentials|id_(rsa|dsa|ecdsa|ed25519)|(credentials|secrets?|auth)(\.(json|ya?ml|toml|txt))?|\.credentials\.json|.*\.(pem|key|p12|pfx|jks|kdbx))$`)

// secretValue matches the common forms of tokens and private keys, also in a name.
var secretValue = lazyRegexp(`-----BEGIN [A-Z ]*PRIVATE KEY-----|(?:^|[^A-Za-z0-9])(?:sk-[A-Za-z0-9_-]{20,}|[sr]k_(?:live|test)_[A-Za-z0-9]{10,}|whsec_[A-Za-z0-9]{20,}|hf_[A-Za-z0-9]{20,}|gh[pousr]_[A-Za-z0-9]{30,}|github_pat_[A-Za-z0-9_]{30,}|glpat-[A-Za-z0-9_-]{20,}|xox[abeprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16}|AIza[0-9A-Za-z_-]{35}|npm_[A-Za-z0-9]{36})`)

const (
	// passName matches the short names of passwords. In other names, pass is a normal word of code.
	passName   = `(?-i:_PASS|_PWD)|(?:db|database|smtp|mysql|mariadb|postgres|pg|sql|redis|mongo|ftp|mail|email|imap|ldap|admin|root|user)_?(?:pass|pwd)`
	secretName = `(?:token|secret|passw(?:or)?d|passphrase|` + passName + `|credentials?|(?:api|access|private|secret|encryption|signing|auth|master|account|service|client|session|license)[_-]?key)(?:_[a-z0-9_]+)?["']?[ \t]*`
	quoted     = `(?:"([^"\n]{8,})"|'([^'\n]{8,})')`
)

// secretText matches forms that always hold a secret: an authorization or key header, a quoted value
// or a whole NAME=value line with a secret name, and a password in a URL or for curl.
var secretText = lazyRegexp(`(?im)authorization["']?[ \t]*[:=][ \t]*["']?(?:bearer|basic|token)[ \t]+([^\s"']{8,})` +
	`|\bx-[a-z-]*(?:key|token|secret)["']?[ \t]*:[ \t]*["']?([^\s"']{8,})` +
	`|` + secretName + `[:=][ \t]*["']([^\s"']{8,})["']` +
	`|^[ \t]*(?:export[ \t]+)?[A-Z0-9_]*` + secretName + `=[ \t]*([^\s"'()]{8,})[ \t]*(?:#.*)?$` +
	`|[a-z][a-z0-9+.-]*://[^\s/:@]*:([^\s/@]+)@` +
	`|\bcurl\b[^\n]*?[ \t](?:-u|--user)[ \t=]*["']?[^\s:"'$<{]+:([^\s"'\x60]+)`)

// secretWord matches forms that are also normal text or code. They count only with a digit.
var secretWord = lazyRegexp(`(?i)(?:` + secretName + `[:=][ \t]*|\b(?:bearer|basic)[ \t]+)(?:` + quoted + `|([A-Za-z0-9+/_.~=-]{8,}))`)

// passphrase matches a quoted password, also with spaces. It counts when it does not describe a field.
var passphrase = lazyRegexp(`(?i)(?:passw(?:or)?d|passphrase|` + passName + `)(?:_[a-z0-9_]+)?["']?[ \t]*[:=][ \t]*` + quoted)

var description = lazyRegexp(`(?i)\b(the|an?|your|user|password|passphrase|must|enter|required|optional|invalid|is)\b`)

// notSecret matches the start of a setting about a secret, for example its file or type.
var notSecret = lazyRegexp(`(?i)^[^:=]*(token|secret|passw(or)?d|passphrase|pass|pwd|credentials?|key)[a-z0-9_]*_(name|type|file|path|ur[il]|count|limit|endpoint|provider|algo|algorithm)["']?[ \t]*[:=]`)

// placeholder matches the values of documentation: a variable, a template, a path, a web address, or
// words without a digit that say so.
var placeholder = lazyRegexp(`^(\$[A-Z_][A-Z0-9_]*|\$[A-Za-z_]+|\$[{(].*|<.*|[{%\[].*|(~|\.{1,2})/.*|/(home|Users|abs|path|etc|var|opt|tmp|run|usr)/.*|https?://.*|[A-Za-z_-]*[xX]{3,}[xX_-]*|\*+|.{0,12}(\.{3}|…)|(?i:pass(word)?|secret|token|same-origin|[a-z_ .-]*(your|example|placeholder|changeme|replace)[a-z_ .-]*)|[a-z_.]+,)$`)

// Each match of secretValue has one of valueWords, and each match of the other patterns has one of
// textWords or nameWords.
var (
	valueWords = []string{"PRIVATE KEY", "sk-", "k_live_", "k_test_", "whsec_", "hf_", "ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_", "glpat-", "xox", "AKIA", "AIza", "npm_"}
	textWords  = []string{"bearer", "basic", "://", "curl"}
	nameWords  = []string{"token", "secret", "pass", "pwd", "credential", "key", "authorization"} // with : or =
)

func containsAny(data []byte, words []string) bool {
	return slices.ContainsFunc(words, func(w string) bool { return bytes.Contains(data, []byte(w)) })
}

// hasSecret reports whether a text looks like it holds a secret. It is strict: a false alarm leaves
// a file out of the project, and the report names it.
func hasSecret(data []byte) bool {
	data = bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
	if containsAny(data, valueWords) && secretValue().Match(data) {
		return true
	}
	// Read only the lines with a word of the patterns: a skill can have large files. A shell command
	// on more than one line is one line here.
	var lines []byte
	for line := range bytes.Lines(bytes.ReplaceAll(data, []byte("\\\n"), []byte(" "))) {
		l := bytes.ToLower(line)
		if containsAny(l, textWords) || bytes.ContainsAny(l, ":=") && containsAny(l, nameWords) {
			lines = append(lines, line...)
		}
	}
	data = lines
	find := func(re *regexp.Regexp, counts func(v []byte) bool) bool {
		for _, m := range re.FindAllSubmatch(data, -1) {
			v := bytes.Join(m[1:], nil)
			if !placeholder().Match(v) && !notSecret().Match(m[0]) && counts(v) {
				return true
			}
		}
		return false
	}
	return find(secretText(), func([]byte) bool { return true }) ||
		find(secretWord(), func(v []byte) bool { return bytes.ContainsAny(v, "0123456789") }) ||
		find(passphrase(), func(v []byte) bool { return !description().Match(v) })
}

// importSkill reads a skill folder, or returns why FAM does not copy it into a project.
func importSkill(name, dir string) (*SkillSource, string) {
	if !skillName.MatchString(name) {
		return nil, "the name is not valid for FAM: use letters, digits, '.', '_', and '-'"
	}
	if fi, err := os.Lstat(dir); err != nil {
		return nil, cause(err)
	} else if fi.Mode()&os.ModeSymlink != 0 {
		return nil, dir + " is a link to a folder in another place. FAM needs a real folder"
	}
	if exists(dir + "/" + managedMarker) {
		return nil, dir + " has the marker of FAM, but FAM keeps its skills in ~/.agents/skills"
	}
	if fi, err := os.Lstat(dir + "/SKILL.md"); err != nil || fi.IsDir() {
		return nil, dir + " has no SKILL.md file"
	}
	files, size := 0, int64(0)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		switch {
		case secretValue().MatchString(rel):
			return errors.New("the name of a file in it looks like a secret")
		case d.Name() == ".git":
			return errors.New("it is a Git checkout. List its repository with `new fam.AgentSkill { source = \"https://github.com/…\" }`")
		case d.IsDir():
			return nil
		case !d.Type().IsRegular():
			return fmt.Errorf("%s is not a regular file (for example a link)", rel)
		case secretFile().MatchString(d.Name()):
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

// readRegular reads at most limit bytes of a regular file. It never waits for a named pipe.
func readRegular(p string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil {
		return nil, err
	} else if !fi.Mode().IsRegular() {
		return nil, errors.New("it is not a regular file")
	}
	return io.ReadAll(io.LimitReader(f, limit))
}

// textFile matches the names of instruction files. A link to another kind of file, for example
// the settings or the login of an agent, is not an instruction file.
var textFile = lazyRegexp(`(?i)\.(md|mdc|mdx|markdown|txt)$`)

// geminiMemory reports whether the file real, without links, is the one where Gemini CLI saves its
// memories. A GEMINI.md that is a link to the AGENTS.md of the user is not a memory file.
func (im *importer) geminiMemory(real string) bool {
	memory, name := im.env.Home(".gemini/GEMINI.md"), filepath.Base(real)
	return strings.EqualFold(name, "GEMINI.md") ||
		sameFile(real, memory) && (!isLink(memory) || name != "AGENTS.md" && name != "CLAUDE.md")
}

// instruction reads an instruction file. real is the file behind its links.
func (im *importer) instruction(p, real string) (string, error) {
	if im.geminiMemory(real) {
		return "", errors.New("it leads to GEMINI.md, where Gemini CLI saves its memories, so FAM does not copy it")
	}
	for _, d := range []string{famConfigDir, ".config/fam-secrets"} {
		if dir, err := filepath.EvalSymlinks(im.env.Home(d)); err == nil && strings.HasPrefix(real, dir+"/") {
			return "", errors.New("it is a link to a file that can hold secrets")
		}
	}
	if fi, err := os.Stat(real); err == nil && !fi.Mode().IsRegular() {
		return "", errors.New("it is not a regular file")
	}
	if name := filepath.Base(real); !textFile().MatchString(name) || secretFile().MatchString(name) {
		return "", errors.New("it is a link to a file that is not a Markdown or text file, so it can hold settings or secrets")
	}
	data, err := readRegular(real, maxSkillFile+1)
	if err != nil {
		return "", errors.New("FAM cannot read it: " + cause(err))
	}
	if len(data) > maxSkillFile {
		return "", fmt.Errorf("it has more than %d MiB", maxSkillFile>>20)
	}
	if line, body, ok := bytes.Cut(data, []byte("\n")); ok && bytes.HasPrefix(line, []byte(managedPrefix)) {
		im.out.Managed.Found = true
		data = body
	}
	if hasSecret(data) {
		return "", errors.New("it contains text that looks like a secret")
	}
	return strings.Trim(string(data), "\n"), nil
}

// instructions reads the instruction files. FAM gives the shared text to every agent, and Claude
// also gets the text of instructions/CLAUDE.md.
func (im *importer) instructions(ctx context.Context) {
	// The files that agents read come first, then the files in ~/.agents.
	shared := []string{"~/.codex/AGENTS.md"}
	for _, n := range im.out.Agents {
		for _, l := range agentDefs[n].links {
			// Gemini CLI and the Antigravity CLI share a link.
			if l.target == "~/.agents/AGENTS.md" && !slices.Contains(shared, l.path) {
				shared = append(shared, l.path)
			}
		}
	}
	if p := "~/.gemini/GEMINI.md"; slices.Contains(im.out.Agents, "gemini") && exists(im.env.Path(p)) {
		if real, err := filepath.EvalSymlinks(im.env.Path(p)); err == nil && !im.geminiMemory(real) {
			im.gap(p, "it is a link to %s. Gemini CLI also saves its memories there. Look for them in instructions/AGENTS.md before you share the project", hideSecret(real))
		} else {
			im.gap(p, "Gemini CLI also saves its memories there, so FAM does not copy it. It stays, and Gemini CLI still reads it")
		}
	}
	first := func(paths []string) (text, from string) {
		seen := map[string]bool{}
		for _, p := range paths {
			real, err := filepath.EvalSymlinks(im.env.Path(p))
			if err != nil {
				if exists(im.env.Path(p)) || !errors.Is(err, os.ErrNotExist) {
					im.gap(p, "FAM cannot read it: %s", cause(err))
				}
				continue
			}
			if seen[real] {
				continue // a link to a file that FAM already read
			}
			seen[real] = true
			s, err := im.instruction(p, real)
			switch {
			case err != nil:
				im.gap(p, "%s", err)
			case s == "" || s == text:
			case text == "":
				text, from = s, p
			default:
				im.gap(p, "it differs from %s, which the project uses", from)
			}
		}
		return text, from
	}
	agents, sharedFrom := first(append(shared, "~/.agents/AGENTS.md"))
	claude, claudeFrom := first([]string{"~/.claude/CLAUDE.md", "~/.agents/CLAUDE.md"})
	if agents != "" && claude != "" {
		own, starts := withoutShared(claude, agents)
		if !starts {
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
}

// effects finds what the first apply does to the instruction files and the shell files of the user.
func (im *importer) effects(ctx context.Context) {
	stop := func(p string, err error) {
		const fix = ". Fix this before the first apply"
		for i := range im.out.Gaps {
			if g := &im.out.Gaps[i]; g.Name == p {
				var ce *CheckError
				if errors.As(err, &ce) && ce.Conflict {
					g.Reason += ". " + printable(im.reasonFor(p, err))
				}
				g.Reason += fix
				return
			}
		}
		im.gap(p, "%s%s", im.reasonFor(p, err), fix)
	}
	for _, p := range []string{"~/.agents/AGENTS.md", "~/.agents/CLAUDE.md"} {
		if im.brokenParent(p[2:]) {
			continue
		}
		// An empty file of the user also counts as a file that FAM replaces.
		c, err := check(ctx, im.env, &ManagedFileTask{Path: p, Content: managedContent(nil)})
		if err != nil {
			stop(p, err)
		} else if strings.HasPrefix(c.Detail, "replace") {
			im.effect("replaces %s (FAM saves a copy next to it)", p)
		}
	}
	links := []*SymlinkTask{codexInstructions(base{}), claudeInstructions(base{})}
	for _, n := range im.out.Agents {
		for _, l := range agentDefs[n].links {
			// Gemini CLI and the Antigravity CLI share a link.
			if !slices.ContainsFunc(links, func(t *SymlinkTask) bool { return t.Path == l.path }) {
				links = append(links, &SymlinkTask{Path: l.path, Target: l.target, Backup: true})
			}
		}
	}
	for _, t := range links {
		if im.brokenParent(t.Path[2:]) {
			continue
		}
		c, err := check(ctx, im.env, t)
		if err != nil {
			stop(t.Path, err)
			continue
		}
		if c.Status != Change {
			continue
		}
		if old, err := os.Readlink(im.env.Path(t.Path)); err == nil {
			if secretValue().MatchString(old) {
				old = "another file"
			}
			if real, err := filepath.EvalSymlinks(im.env.Path(t.Path)); err == nil && strings.HasPrefix(t.Path, "~/.gemini/") && im.geminiMemory(real) {
				im.effect("points the link %s to %s. Now it points to %s: that file stays, and Gemini CLI still reads it as GEMINI.md", t.Path, t.Target, old)
				continue
			}
			if sameFile(im.env.Path(t.Path), im.env.Path(t.Target)) {
				im.effect("writes the link %s with the full path of %s. It leads to the same file as now", t.Path, t.Target)
				continue
			}
			if _, err := os.Stat(im.env.Path(t.Path)); errors.Is(err, os.ErrNotExist) {
				im.effect("points the link %s to %s. Now it points to %s, which does not exist", t.Path, t.Target, old)
				continue
			}
			im.effect("points the link %s to %s. Now it points to %s: that file stays, but later edits there do not reach the agent", t.Path, t.Target, old)
		} else if exists(im.env.Path(t.Path)) {
			im.effect("replaces %s with a link to %s (FAM saves a copy next to it)", t.Path, t.Target)
		} else if t.Path == "~/.config/opencode/AGENTS.md" && exists(im.env.Home(".claude/CLAUDE.md")) {
			im.effect("creates %s. OpenCode then reads it, and not ~/.claude/CLAUDE.md as now", t.Path)
		}
	}
	if im.brokenParent(envFile) {
		// The report has it.
	} else if c, err := check(ctx, im.env, &FileTask{Path: "~/" + envFile}); err != nil {
		stop("~/"+envFile, err)
	} else if c.Detail != "create" && !im.famEnv() {
		im.effect("replaces ~/%s. FAM did not write this file, and it saves no copy", envFile)
	}
	sec, err := environmentSection(im.env, &config.Spec{}, nil)
	if err != nil {
		stop("shell files", err)
		return
	}
	var shell []string
	for _, t := range sec.Tasks {
		if b, ok := t.(*BlockTask); ok {
			p := im.env.Path(b.Path)
			if c, err := check(ctx, im.env, b); err != nil {
				stop(b.Path, err)
			} else if c.Status != Change {
				continue
			} else if real, err := filepath.EvalSymlinks(p); err == nil && isLink(p) {
				im.effect("adds a block that loads the FAM environment to %s, because %s is a link to it. The link stays, and the file keeps its mode and owner", hideSecret(real), b.Path)
			} else if err == nil {
				shell = append(shell, b.Path) // apply creates a missing file: nothing of the user changes
			}
		}
	}
	if len(shell) > 0 {
		im.effect("adds a block that loads the FAM environment to %s", strings.Join(shell, ", "))
	}
}

// withoutShared removes the shared text from the text of Claude: as the start of the text, or else
// each section (a heading with its text) that is also in the shared text. starts is true when the
// text of Claude starts with the shared text.
func withoutShared(claude, shared string) (own string, starts bool) {
	if rest, ok := strings.CutPrefix(claude, shared); ok && (rest == "" || rest[0] == '\n') {
		return strings.Trim(rest, "\n"), true
	}
	have := map[string]bool{}
	for _, s := range markdownSections(shared) {
		have[s] = true
	}
	var rest []string
	for _, s := range markdownSections(claude) {
		if !have[s] {
			rest = append(rest, s)
		}
	}
	return strings.Join(rest, "\n\n"), false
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
func (im *importer) managed(ctx context.Context) {
	m := &im.out.Managed
	im.record(ctx)
	// Read only the first line: the next lines hold the secret values.
	head, err := readRegular(im.env.Home(secretsFile), int64(len(secrets.Header)))
	m.Secrets = string(head) == secrets.Header
	switch {
	case m.Secrets || errors.Is(err, os.ErrNotExist) && !exists(im.env.Home(secretsFile)):
	case err != nil:
		if !im.brokenParent(secretsFile) {
			im.gap("~/"+secretsFile, "FAM cannot read it: %s. The plan and the apply stop until you remove it. Fix this before the first apply", cause(err))
		}
	default:
		im.gap("~/"+secretsFile, "FAM did not write this file, and the import does not read its values. Apply keeps it, and new shells load it. The plan stops when its lines are not NAME=value")
	}
	m.Found = m.Found || m.Secrets || len(m.Skills) > 0 || im.famEnv()
}

// record reads the record of the bundles that FAM installed on this machine.
func (im *importer) record(ctx context.Context) {
	m, name := &im.out.Managed, "~/"+bundlesRecord
	rec, err := readRecord(ctx, im.env)()
	if err != nil {
		// Something is there, so FAM was probably here before.
		m.Found = true
		why := strings.NewReplacer(im.env.Home(bundlesRecord), "it", name, "it").Replace(reason(err))
		im.gap(name, "%s. The plan and the apply stop until you fix or remove it. Fix this before the first apply", why)
		return
	}
	if !rec.exists {
		return
	}
	m.Found = true
	mr := &machineRun{record: rec, res: &output.MachineResult{}}
	mr.warnDamaged()
	for _, w := range mr.res.Warnings {
		if secretValue().MatchString(w) {
			w = "it has damaged entries. FAM keeps them and removes nothing for them"
		}
		im.gap(name, "%s", strings.Replace(w, name, "it", 1))
	}
	listed := map[string]bool{ImportSkillsBundle: len(im.out.Skills) > 0}
	for _, b := range im.out.Bundles {
		listed[b.name] = true
	}
	for _, b := range rec.bundles {
		shown := printable(b.Name)
		if secretValue().MatchString(b.Name) {
			shown = "a bundle with a name that looks like a secret"
		}
		removable := func(r recordedTask) bool { return r.Stays == "" && r.known() }
		switch {
		case listed[b.Name]:
			m.Shared = append(m.Shared, shown)
		case slices.ContainsFunc(b.Tasks, removable):
			m.Bundles = append(m.Bundles, shown)
		default:
			m.Left = append(m.Left, shown)
		}
	}
}

// famEnv reports whether FAM wrote ~/.config/fam/env.sh. It has the first line of the secrets file.
func (im *importer) famEnv() bool {
	head, err := readRegular(im.env.Home(envFile), int64(len(secrets.Header)))
	return err == nil && string(head) == secrets.Header
}

func sameFile(a, b string) bool {
	x, err1 := os.Stat(a)
	y, err2 := os.Stat(b)
	return err1 == nil && err2 == nil && os.SameFile(x, y)
}

// hideSecret hides a text with a path that looks like a secret.
func hideSecret(s string) string {
	if secretValue().MatchString(s) {
		return "a path that looks like a secret, so FAM does not show it"
	}
	return s
}

func isLink(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}

func exists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}
