package engine

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/gregor-tokarev/fam/internal/transport"
)

const scriptTimeout = 30 * time.Minute

// ScriptTask is a user script with a check.
type ScriptTask struct {
	base
	Title   string
	CheckSh string
	Creates string
	ApplySh string
	// Uninstall marks a script from the uninstall tasks of an absent bundle.
	Uninstall bool
	units     []Unit
}

// Kind implements Task.
func (t *ScriptTask) Kind() string { return "script" }

// Name implements Task.
func (t *ScriptTask) Name() string { return t.Title }

// Restarts implements Restarter.
func (t *ScriptTask) Restarts() []Unit { return t.units }

func (t *ScriptTask) specReqs(env *Env) []transport.SpecReq {
	if t.CheckSh == "" {
		return []transport.SpecReq{specStat(t.sudo, env.Path(t.Creates))}
	}
	return []transport.SpecReq{specExec(t.sudo, env.userScriptFull(t.CheckSh), scriptTimeout)}
}

// Check implements Task. Exit code 0 is satisfied, 100 is a change, any other code is an error.
func (t *ScriptTask) Check(ctx context.Context, env *Env) (Check, error) {
	script := t.CheckSh
	if script == "" {
		// Stat reports a folder that FAM cannot look into as an error, not as a missing path.
		fi, err := env.T.Stat(ctx, env.Path(t.Creates), t.sudo)
		if err != nil {
			return Check{}, err
		}
		if fi.Exists {
			return Check{Status: Satisfied}, nil
		}
		return Check{Status: Change, Detail: t.Creates + " does not exist"}, nil
	}
	r, err := env.UserScript(ctx, script, t.sudo, "check "+t.Title, scriptTimeout)
	if err != nil {
		return Check{}, err
	}
	switch r.Code {
	case 0:
		return Check{Status: Satisfied}, nil
	case 100:
		detail := lastLine(r.Out())
		if detail == "" {
			detail = "check returned 100"
		}
		return Check{Status: Change, Detail: detail}, nil
	default:
		return Check{}, sudoHint(&ExitError{Label: "check", Code: r.Code, Stderr: r.Err(), Stdout: r.Out()}, t.sudo, "script")
	}
}

// Apply implements Task.
func (t *ScriptTask) Apply(ctx context.Context, env *Env) (string, error) {
	r, err := env.UserScript(ctx, t.ApplySh, t.sudo, "apply "+t.Title, scriptTimeout)
	if err != nil {
		return "", err
	}
	if r.Code != 0 {
		return "", sudoHint(&ExitError{Label: "apply", Code: r.Code, Stderr: r.Err(), Stdout: r.Out()}, t.sudo, "script")
	}
	return "applied", nil
}

// lastLine returns the last line in full: FAM hides secret values later, and a cut value
// would not match.
func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	return s
}

// PackageTask is a command line program with install, update, and uninstall commands.
type PackageTask struct {
	base
	Binary     string
	Install    string
	UpdateSh   string
	Uninstall  string
	VersionCmd string
	Absent     bool
	// Label replaces the binary name in output.
	Label string
	// Pin is a pinned version. A different installed version is a change; apply runs Install,
	// which installs the pinned version.
	Pin string
	// Manager and PackageName are set for a package that a package manager installs.
	// FAM then asks the package manager, not PATH, whether the package is installed.
	Manager     string
	PackageName string
	// ApplySudo runs install, update, and uninstall with sudo (OS package managers).
	ApplySudo bool
	// CustomInstall / CustomUpdate are true when the bundle provided explicit install/update scripts.
	CustomInstall bool
	CustomUpdate  bool
	// SkipUpdate turns the update off for this run, with this detail. FAM sets it before the
	// apply loop when the verify scripts of the bundle pass.
	SkipUpdate string
	// Dir is the folder of the binary (`~/…`), which env.sh puts first in PATH.
	Dir string
	// MethodSh prints how an agent was installed (see installMethodTools). readMethods keeps the
	// answer in method, so that the update does not wait for package managers that it does not use.
	MethodSh string
	method   string
	units    []Unit
	// uninstalled is true after the uninstall command of this run succeeded.
	uninstalled bool
}

func (t *PackageTask) applySudo() bool { return t.sudo || t.ApplySudo }

// errNoManager means that the package manager of a package is not on the machine (yet).
var errNoManager = fmt.Errorf("the package manager is not installed")

// Kind implements Task.
func (t *PackageTask) Kind() string { return "package" }

// Name implements Task.
func (t *PackageTask) Name() string {
	if t.Label != "" {
		return t.Label
	}
	if t.Manager != "" {
		return t.PackageName + " (" + t.Manager + ")"
	}
	return t.Binary
}

// Restarts implements Restarter.
func (t *PackageTask) Restarts() []Unit { return t.units }

// bin returns the binary name, or its absolute path when the config gives a path.
func (t *PackageTask) bin(env *Env) string {
	if strings.HasPrefix(t.Binary, "~/") || strings.HasPrefix(t.Binary, "/") {
		return env.Path(t.Binary)
	}
	return t.Binary
}

// pathSh adds Dir to PATH as env.sh does, so that a plan before the first apply finds the binary.
func (t *PackageTask) pathSh() string {
	if t.Dir == "" {
		return ""
	}
	return envPathFirstLine(t.Dir)
}

func (t *PackageTask) binCheckScript(env *Env) string {
	return t.pathSh() + "if command -v " + transport.Quote(t.bin(env)) + " >/dev/null 2>&1; then exit 0; else exit 3; fi"
}

func (t *PackageTask) specReqs(env *Env) []transport.SpecReq {
	script := t.binCheckScript(env)
	if t.Manager != "" {
		script = managerCheck(t.Manager, t.PackageName)
	}
	return []transport.SpecReq{specExec(t.sudo, env.userScriptFull(script), 2*time.Minute)}
}

// installed exits 0 when the program is found, 3 when it is not. Any other code is an error
// (for example sudo without a password).
func (t *PackageTask) installed(ctx context.Context, env *Env) (bool, error) {
	if t.Manager != "" && env.mgrCache != nil {
		if ok, handled, err := env.mgrCache.lookup(ctx, env, t.Manager, t.PackageName, t.sudo); handled {
			return ok, err
		}
	}
	script := t.binCheckScript(env)
	label := "find " + t.Binary
	if t.Manager != "" {
		script, label = managerCheck(t.Manager, t.PackageName), "ask "+t.Manager+" for "+t.PackageName
	}
	r, err := env.UserScript(ctx, script, t.sudo, label, 2*time.Minute)
	if err != nil {
		return false, err
	}
	switch r.Code {
	case 0:
		return true, nil
	case 3:
		return false, nil
	case 4:
		if t.Manager != "" {
			return false, errNoManager
		}
	}
	return false, sudoHint(&ExitError{Label: "find " + t.Binary, Code: r.Code, Stderr: r.Err(), Stdout: r.Out()}, t.sudo, "package")
}

// versionScript is the version command with the path of the binary, or "".
func (t *PackageTask) versionScript(env *Env) string {
	cmd := t.VersionCmd
	if b := t.bin(env); b != t.Binary && strings.HasPrefix(cmd, t.Binary+" ") {
		cmd = transport.Quote(b) + cmd[len(t.Binary):]
	}
	if cmd != "" {
		cmd = t.pathSh() + cmd
	}
	return cmd
}

func (t *PackageTask) version(ctx context.Context, env *Env) string {
	cmd := t.versionScript(env)
	if cmd == "" {
		return ""
	}
	r, err := env.UserScript(ctx, cmd, t.sudo, "version of "+t.Binary, 2*time.Minute)
	if err != nil || r.Code != 0 {
		return ""
	}
	return firstLine(r.Out())
}

// versionConn is version, but it returns a connection error instead of an unknown version.
func (t *PackageTask) versionConn(ctx context.Context, env *Env) (string, error) {
	cmd := t.versionScript(env)
	if cmd == "" {
		return "", nil
	}
	r, err := env.UserScript(ctx, cmd, t.sudo, "version of "+t.Binary, 2*time.Minute)
	if transport.IsConnError(err) {
		return "", err
	}
	if err != nil || r.Code != 0 {
		return "", nil
	}
	return firstLine(r.Out()), nil
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

// Check implements Task.
func (t *PackageTask) Check(ctx context.Context, env *Env) (Check, error) {
	ok, err := t.installed(ctx, env)
	if err == errNoManager {
		// An earlier task can install the package manager (for example Node.js for npm).
		if t.orphan != nil {
			t.orphan.keep = true
			return t.orphan.leave(t.Manager + " is not on the machine, so FAM cannot uninstall it. FAM tries again on the next apply"), nil
		}
		if t.Absent {
			return Check{Status: Satisfied, Detail: t.Manager + " is not installed"}, nil
		}
		return Check{Status: Change, Detail: "install (" + managers[t.Manager].tool + " is not installed yet)"}, nil
	}
	if err != nil {
		return Check{}, err
	}
	if t.Absent {
		if !ok && t.orphan != nil && !t.uninstalled {
			// Another copy of the manager can answer here, without the package that FAM installed.
			r, err := env.UserScript(ctx, t.binCheckScript(env), t.sudo, "find "+t.Binary, 2*time.Minute)
			if err != nil {
				return Check{}, err
			}
			if r.Code == 0 {
				return t.orphan.leave(t.Manager + " does not have it, but the program " + t.Binary + " is still there"), nil
			}
		}
		if !ok {
			return Check{Status: Satisfied}, nil
		}
		if t.Uninstall == "" {
			return Check{}, fmt.Errorf("package %s has no uninstall command, so FAM cannot remove it", t.Binary)
		}
		return Check{Status: Change, Detail: "uninstall"}, nil
	}
	if !ok {
		return Check{Status: Change, Detail: "install"}, nil
	}
	if t.Pin != "" {
		if v := t.version(ctx, env); !versionIs(v, t.Pin) {
			return Check{Status: Change, Detail: fmt.Sprintf("installed %q, pinned %s", v, t.Pin)}, nil
		}
	}
	return Check{Status: Satisfied}, nil
}

// Apply implements Task.
func (t *PackageTask) Apply(ctx context.Context, env *Env) (string, error) {
	script, verb := t.Install, "installed"
	if t.Absent {
		script, verb = t.Uninstall, "uninstalled"
	}
	if t.Manager != "" {
		if _, err := t.installed(ctx, env); err == errNoManager {
			return "", fmt.Errorf("FAM cannot install %s: %s is not on the machine. Install it first, for example with an earlier bundle", t.PackageName, managers[t.Manager].tool)
		}
	}
	if t.Manager == "apt" && !t.CustomInstall && !t.Absent && env.aptUpdated {
		if tpl := managers[t.Manager].installNoUpdate; tpl != "" {
			script = fmt.Sprintf(tpl, transport.Quote(t.PackageName))
		}
	}
	r, err := env.UserScript(ctx, script, t.applySudo(), verb+" "+t.Name(), scriptTimeout)
	if err != nil {
		return "", err
	}
	if r.Code != 0 {
		return "", sudoHint(&ExitError{Label: strings.TrimSuffix(verb, "ed"), Code: r.Code, Stderr: r.Err(), Stdout: r.Out()}, t.applySudo(), "package")
	}
	t.uninstalled = t.Absent
	if t.Manager == "apt" && !t.CustomInstall && !t.Absent {
		env.aptUpdated = true
	}
	if v := t.version(ctx, env); v != "" && !t.Absent {
		return verb + " " + v, nil
	}
	return verb, nil
}

// Updates implements Updater.
func (t *PackageTask) Updates() bool { return !t.Absent && t.UpdateSh != "" && t.SkipUpdate == "" }

// Before implements Updater: the version before the update.
func (t *PackageTask) Before(ctx context.Context, env *Env) (string, error) {
	if !t.Updates() {
		return "", nil
	}
	return t.versionConn(ctx, env)
}

// runUpdate runs the update command.
func (t *PackageTask) runUpdate(ctx context.Context, env *Env) error {
	updScript := t.UpdateSh
	if t.Manager == "apt" && !t.CustomUpdate && env.aptUpdated {
		if tpl := managers[t.Manager].updateNoUpdate; tpl != "" {
			updScript = fmt.Sprintf(tpl, transport.Quote(t.PackageName))
		}
	}
	r, err := env.UserScript(ctx, updScript, t.applySudo(), "update "+t.Name(), scriptTimeout)
	if err != nil {
		return err
	}
	// Exit code 42 with "FAM-ROOT: <command>": the update needs root (an OS package). FAM runs
	// the command with its own sudo (sudo -n on workers, the password on the cockpit).
	if r.Code == 42 {
		cmd := ""
		for _, l := range strings.Split(r.Out(), "\n") {
			if c, ok := strings.CutPrefix(strings.TrimSpace(l), "FAM-ROOT: "); ok {
				cmd = c
			}
		}
		if cmd == "" {
			return fmt.Errorf("update %s: exit code 42 without a FAM-ROOT command", t.Name())
		}
		r, err = env.UserScript(ctx, cmd, true, "update "+t.Name()+" as root", scriptTimeout)
		if err != nil {
			return err
		}
	}
	if r.Code != 0 {
		return sudoHint(&ExitError{Label: "update", Code: r.Code, Stderr: r.Err(), Stdout: r.Out()}, t.applySudo(), "package")
	}
	if t.Manager == "apt" && !t.CustomUpdate {
		env.aptUpdated = true
	}
	return nil
}

// updateDetail compares the versions before and after an update.
func updateDetail(before, after string) (detail string, changed bool) {
	switch {
	case before != after:
		return fmt.Sprintf("updated %s -> %s", before, after), true
	case after == "":
		return "update ran", false
	}
	return "up to date (" + after + ")", false
}

func (t *PackageTask) lostByUpdate(env *Env) error {
	return fmt.Errorf("the update of %s ran, but FAM cannot find %s after it", t.Binary, t.bin(env))
}

// Update implements Updater. FAM compares the version before and after the update. The apply loop
// updates in groups (see updates.go). It uses this function for a package that was not installed
// at the first check, and that an earlier task installed.
func (t *PackageTask) Update(ctx context.Context, env *Env, before string) (Update, error) {
	if !t.Updates() {
		return Update{Detail: t.SkipUpdate}, nil
	}
	if err := t.runUpdate(ctx, env); err != nil {
		return Update{Ran: true}, err
	}
	if sr, ok := env.T.(transport.SessionRefresher); ok {
		if rerr := sr.RefreshSessionIfNeeded(ctx); rerr != nil {
			return Update{Ran: true}, rerr
		}
	}
	// Check again: an update must leave the program installed. The search and the version are
	// two separate commands, as before, but they run at the same time: both only read.
	var ok bool
	var err error
	var after string
	var verErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		after, verErr = t.versionConn(ctx, env)
	}()
	ok, err = t.installed(ctx, env)
	wg.Wait()
	if err == nil && verErr != nil {
		// The version command lost the connection, or exited with code 255. Then the version
		// is unknown, and FAM looks for the program once more, as the check after the update
		// did before: a lost connection is then a connection error.
		ok, err = t.installed(ctx, env)
	}
	if err != nil {
		return Update{Ran: true}, err
	} else if !ok {
		return Update{Ran: true, Changed: true}, t.lostByUpdate(env)
	}
	// The search and the version are the full check of the task, so the apply needs no other check.
	u := Update{Ran: true, Checked: true}
	u.Detail, u.Changed = updateDetail(before, after)
	if t.Pin != "" && !versionIs(after, t.Pin) {
		u.Diff = fmt.Sprintf("installed %q, pinned %s", after, t.Pin)
	}
	return u, nil
}

// releaseVersion removes a tag's path prefix and leading v.
func releaseVersion(tag string) string {
	return strings.TrimPrefix(tag[strings.LastIndexByte(tag, '/')+1:], "v")
}

// Allow build metadata and common release suffixes, but keep prereleases distinct.
var releaseBuildSuffix = regexp.MustCompile(`^(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*|-(release|stable|final|build)([.-][0-9A-Za-z-]+)*)$`)

// versionIs matches a whole version, including after a slash, without matching a longer version.
func versionIs(out, version string) bool {
	version = releaseVersion(version)
	for _, f := range strings.FieldsFunc(out, func(r rune) bool {
		return unicode.IsSpace(r) || r == '(' || r == ')' || r == ',' || r == '/'
	}) {
		f = strings.TrimPrefix(f, "v")
		if f == version || strings.HasPrefix(f, version) && releaseBuildSuffix.MatchString(strings.TrimPrefix(f, version)) {
			return true
		}
	}
	return false
}
