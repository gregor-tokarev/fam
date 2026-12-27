package engine

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/gregor-tokarev/fam/internal/transport"
)

// Most of the time of `fam apply --update` is the update commands, and most of these wait for a
// server. The apply loop runs the updates of a run of satisfied tasks as one group:
//
//   - Updates that share a tool or a bundle run in config order (see updateTools). All others run
//     at the same time.
//   - The updates of one package manager run in one command. When it fails, each one runs alone, so
//     that the error names its package.
//   - A satisfied task between two updates that depend on each other is checked between them.
//   - Each command waits only for the versions before it of its own packages, and reads the versions
//     after it before the next command with the same tools starts.
//   - After the last command, one pass checks all tasks of the group. The verify scripts start with
//     it.
//
// The first failure in config order stops the updates after it that did not start.

// toolLanes gives the programs that must not run at the same time: they lock or change the same
// files. A program and the program that installs it have the same lane.
var toolLanes = map[string]string{
	"brew": "brew",
	"apt":  "apt", "apt-get": "apt", "dpkg": "apt",
	"dnf": "dnf", "yum": "dnf", "rpm": "dnf",
	"pacman": "pacman", "yay": "pacman",
	"apk":  "apk",
	"snap": "snap", "flatpak": "flatpak",
	"node": "node", "npm": "node", "npx": "node", "pnpm": "node", "yarn": "node", "corepack": "node", "vp": "node",
	"bun": "bun", "bunx": "bun",
	"uv": "uv", "uvx": "uv",
	"pip": "pip", "pip3": "pip", "pipx": "pip",
	"cargo": "cargo", "rustup": "cargo", "rustup-init": "cargo",
	"go": "go",
}

// scriptTools adds the lanes of the programs that a script names.
func scriptTools(lanes map[string]bool, script string) {
	for _, w := range strings.FieldsFunc(script, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("._-", r)
	}) {
		if lane := toolLanes[w]; lane != "" {
			lanes[lane] = true
		}
	}
}

// updateTools returns the lanes of a task: its bundle or agent, the programs that it uses, and the
// program that it installs. Two tasks with a common lane keep their order.
func updateTools(t Task) map[string]bool {
	lanes := map[string]bool{t.Group(): true}
	switch x := t.(type) {
	case *PackageTask:
		if lane := toolLanes[path.Base(x.Binary)]; lane != "" {
			lanes[lane] = true
		}
		if x.Manager != "" {
			lanes[toolLanes[managers[x.Manager].tool]] = true
		}
		switch {
		case x.MethodSh != "":
			// The script of an agent names all package managers, but uses only one.
			if lane := toolLanes[installMethodTools[x.method]]; lane != "" {
				lanes[lane] = true
			} else if x.method != "native" {
				scriptTools(lanes, x.UpdateSh)
			}
		case x.Manager == "" || x.CustomUpdate:
			scriptTools(lanes, x.UpdateSh)
		}
	case *ScriptTask:
		scriptTools(lanes, x.CheckSh)
		scriptTools(lanes, x.ApplySh)
	}
	return lanes
}

func overlaps(a, b map[string]bool) bool {
	for k := range a {
		if b[k] {
			return true
		}
	}
	return false
}

// readMethods reads how each agent with an update was installed.
func readMethods(ctx context.Context, env *Env, ts []Task) {
	var wg sync.WaitGroup
	for _, t := range ts {
		pt, ok := t.(*PackageTask)
		if !ok || !pt.Updates() || pt.MethodSh == "" || pt.method != "" {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := env.UserScript(ctx, pt.MethodSh, pt.sudo, "install method of "+pt.Binary, 2*time.Minute)
			if err == nil && r.Code == 0 {
				pt.method = r.Out()
			}
		}()
	}
	wg.Wait()
}

// updateNode is one command of a group: the updates of one or more packages, or the check of a
// satisfied task between updates.
type updateNode struct {
	at       int // position in the group; the first one for more packages
	tools    map[string]bool
	pkgs     []groupPackage
	check    Task
	checkErr error
	after    []*updateNode // the nodes that must end first

	before []string // the version of each package before all updates
	known  chan struct{}
	errs   []error // the result of each package whose update ran, from the first package
	merged int     // the number of packages in the merged command, when it failed
	now    []string
	lost   bool // a version after the update is unknown, because the connection was lost
	done   chan struct{}
}

type groupPackage struct {
	at   int
	task *PackageTask
}

// planUpdates makes the nodes of a group from tasks in config order.
func planUpdates(seg []Task) []*updateNode {
	var nodes []*updateNode
	pending := func(t Task) *PackageTask {
		if pt, ok := t.(*PackageTask); ok && pt.Updates() {
			return pt
		}
		return nil
	}
	// join finds a node of the same manager that can run pt too. A node between them that shares a
	// tool with pt must stay between them.
	join := func(pt *PackageTask, tools map[string]bool) *updateNode {
		if pt.CustomUpdate || pt.Manager == "" || !managers[pt.Manager].batchUpdate {
			return nil
		}
		for i := len(nodes) - 1; i >= 0; i-- {
			n := nodes[i]
			if len(n.pkgs) > 0 {
				p := n.pkgs[0].task
				if !p.CustomUpdate && p.Manager == pt.Manager && p.applySudo() == pt.applySudo() {
					return n
				}
			}
			if overlaps(n.tools, tools) {
				return nil
			}
		}
		return nil
	}
	for i, t := range seg {
		tools := updateTools(t)
		pt := pending(t)
		if pt == nil {
			// Only a task between two updates of its tools can change what the second one does.
			before, after := false, false
			for _, n := range nodes {
				before = before || overlaps(n.tools, tools)
			}
			for _, x := range seg[i+1:] {
				after = after || before && pending(x) != nil && overlaps(updateTools(x), tools)
			}
			if after {
				nodes = append(nodes, &updateNode{at: i, tools: tools, check: t})
			}
			continue
		}
		if n := join(pt, tools); n != nil {
			n.pkgs = append(n.pkgs, groupPackage{i, pt})
			for k := range tools {
				n.tools[k] = true
			}
			continue
		}
		nodes = append(nodes, &updateNode{at: i, tools: tools, pkgs: []groupPackage{{i, pt}}})
	}
	for i, n := range nodes {
		n.known, n.done = make(chan struct{}), make(chan struct{})
		for _, p := range nodes[:i] {
			if overlaps(p.tools, n.tools) {
				n.after = append(n.after, p)
			}
		}
	}
	return nodes
}

// versions reads the version of each package of n. lost is true after a lost connection.
func (n *updateNode) versions(ctx context.Context, env *Env) (out []string, lost bool) {
	out = make([]string, len(n.pkgs))
	errs := make([]error, len(n.pkgs))
	var wg sync.WaitGroup
	for i, p := range n.pkgs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i], errs[i] = p.task.Before(ctx, env)
		}()
	}
	wg.Wait()
	return out, errors.Join(errs...) != nil
}

// update runs the updates of n. next reports whether the package at a position may still start.
func (n *updateNode) update(ctx context.Context, env *Env, next func(at int) bool) {
	pkgs := n.pkgs
	for i, p := range pkgs {
		if !next(p.at) {
			pkgs = pkgs[:i]
			break
		}
	}
	if len(pkgs) > 1 {
		ok, err := updateTogether(ctx, env, pkgs)
		if ok || err != nil {
			for range pkgs {
				n.errs = append(n.errs, err)
			}
			return
		}
		n.merged = len(pkgs)
	}
	for _, p := range pkgs {
		if !next(p.at) {
			return
		}
		err := p.task.runUpdate(ctx, env)
		n.errs = append(n.errs, err)
		if err != nil {
			return
		}
	}
}

// runUpdateNodes runs the updates of seg, and returns when all commands ended. ran has the error, or
// nil, of each update that ran, and the error of a check between updates. FAM can then still read the last versions: versions waits for them,
// and returns the versions before and after each update that ran, also as a part of a merged command
// that failed.
func runUpdateNodes(ctx context.Context, env *Env, seg []Task, rp *running) (ran map[Task]error, versions func() map[Task][2]string) {
	nodes := planUpdates(seg)
	// The packages after this position do not start.
	var last atomic.Int64
	last.Store(math.MaxInt64)
	stopAfter := func(at int) {
		for {
			cur := last.Load()
			if int64(at) >= cur || last.CompareAndSwap(cur, int64(at)) {
				return
			}
		}
	}
	next := func(at int) bool { return int64(at) <= last.Load() }
	for _, n := range nodes {
		go func() {
			defer close(n.known)
			n.before, _ = n.versions(ctx, env)
		}()
	}
	sem := make(chan struct{}, maxCheckConcurrency(env.T))
	run := func(id int, n *updateNode) {
		for _, p := range n.after {
			<-p.done
		}
		<-n.known
		// An update before this one can change a tool while FAM reads a version with it.
		again := slices.Contains(n.before, "")
		for _, p := range n.after {
			again = again || !slices.Equal(p.before, p.now)
		}
		if again && next(n.at) {
			n.before, _ = n.versions(ctx, env)
		}
		sem <- struct{}{}
		defer func() { <-sem }()
		switch {
		case !next(n.at):
		case n.check != nil:
			if c, err := check(ctx, env, n.check); err != nil || c.Status != Satisfied {
				stopAfter(n.at) // The loop repairs this task before the updates after it.
				n.checkErr = err
			}
		default:
			label := taskLabel(n.pkgs[0].task)
			if len(n.pkgs) > 1 {
				label = fmt.Sprintf("update %d %s packages", len(n.pkgs), n.pkgs[0].task.Manager)
			}
			rp.begin(id, label)
			defer rp.end(id)
			n.update(ctx, env, next)
			for i, err := range n.errs {
				if err != nil {
					stopAfter(n.pkgs[i].at)
				}
			}
		}
	}
	var commands sync.WaitGroup
	for id, n := range nodes {
		commands.Add(1)
		go func() {
			defer close(n.done)
			run(id, n)
			commands.Done()
			if n.now = n.before; len(n.errs)+n.merged > 0 {
				n.now, n.lost = n.versions(ctx, env)
			}
		}()
	}
	commands.Wait()
	ran = map[Task]error{}
	for _, n := range nodes {
		for i, err := range n.errs {
			ran[n.pkgs[i].task] = err
		}
		if n.checkErr != nil {
			ran[n.check] = n.checkErr
		}
	}
	return ran, func() map[Task][2]string {
		out := map[Task][2]string{}
		for _, n := range nodes {
			<-n.done
			if n.lost {
				n.now, _ = n.versions(ctx, env) // A new session started: ask again.
				n.lost = false
			}
			for i, p := range n.pkgs[:max(len(n.errs), n.merged)] {
				out[p.task] = [2]string{n.before[i], n.now[i]}
			}
		}
		return out
	}
}

// updateTogether updates packages of one manager in one command. ok is false when the command
// fails. err is only a connection error.
func updateTogether(ctx context.Context, env *Env, pkgs []groupPackage) (ok bool, err error) {
	first := pkgs[0].task
	m := managers[first.Manager]
	args := make([]string, len(pkgs))
	for i, p := range pkgs {
		args[i] = transport.Quote(p.task.PackageName)
	}
	tpl := m.update
	if m.updateNoUpdate != "" && env.aptUpdated {
		tpl = m.updateNoUpdate
	}
	// "install -g %s@latest": each package has the suffix of the placeholder.
	head, rest, _ := strings.Cut(tpl, "%s")
	suffix, rest, _ := strings.Cut(rest+" ", " ")
	script := strings.TrimSpace(head + strings.Join(args, suffix+" ") + suffix + " " + rest)
	r, err := env.UserScript(ctx, script, first.applySudo(), fmt.Sprintf("update %d %s packages", len(pkgs), first.Manager), scriptTimeout)
	if transport.IsConnError(err) {
		return false, err
	}
	if err != nil || r.Code != 0 {
		return false, nil
	}
	if first.Manager == "apt" {
		env.aptUpdated = true
	}
	return true, nil
}

// updated is the result of one update of a group. The loop reports it when it comes to the task.
type updated struct {
	st     Status
	detail string
	err    error
}

// recheckUpdated checks a package again when a task or a restart changed the machine after its update.
func (l *applyLoop) recheckUpdated(ctx context.Context, t Task, u updated, inSection bool) updated {
	if !l.recheck || u.err != nil {
		return u
	}
	if _, ok := l.pre[t]; !ok {
		l.refreshFrom(ctx, t, l.step+1, inSection)
	}
	res := l.pre[t]
	switch {
	case !res.ran || res.err != nil:
		return updated{Failed, "check after update failed", errors.Join(fmt.Errorf("FAM could not check %s after a later change", t.Name()), res.err)}
	case res.c.Status != Satisfied:
		return updated{Failed, u.detail, fmt.Errorf("a later change broke it: the check finds a difference: %s", res.c.Detail)}
	}
	return u
}

// isSkill reports whether t only writes text for agents, which no update reads.
func isSkill(t Task) bool {
	switch t.(type) {
	case *SkillTask, *SkillLinkTask:
		return true
	}
	return false
}

// updateGroup returns the tasks from t to the first one that needs a change, or that has a result of
// an earlier group: the loop reports that result, and can stop or restart units there.
// With inSection, or after an update that can restart units, it ends with the section, because units
// restart there. whole is true when no task is left out.
func (l *applyLoop) updateGroup(t Task, inSection bool) (seg []Task, whole bool) {
	end := len(l.order)
	if inSection {
		end = l.secEnd[t]
	}
	whole = true
	for i := l.pos[t]; i < end; i++ {
		x := l.order[i]
		if _, ok := l.updated[x]; ok {
			return seg, false
		}
		if rs, ok := x.(Restarter); ok && hasPendingUpdate(x) && len(rs.Restarts()) > 0 {
			end = l.secEnd[x]
		}
		if !l.satisfied[x] {
			if res := l.first[x]; isSkill(x) && res.err == nil && res.c.Status == Change {
				whole = false
				continue
			}
			return seg, false
		}
		seg = append(seg, x)
	}
	return seg, whole && end == len(l.order)
}

// runUpdates runs the updates of the group that starts at t, a package with an update.
func (l *applyLoop) runUpdates(ctx context.Context, t Task, inSection bool) {
	seg, whole := l.updateGroup(t, inSection)
	// The check of each task must be newer than the last change of the machine. The check of a
	// skill can wait for GitHub, so it comes after the updates.
	var old []Task
	for _, x := range seg {
		if _, ok := l.pre[x]; !ok && !isSkill(x) {
			old = append(old, x)
		}
	}
	if len(old) > 0 {
		if l.pre == nil {
			l.pre = map[Task]checked{}
		}
		rp := newRunning(l.mr.p)
		rp.index = l.step + 1
		results, _ := checkAll(ctx, l.env, old, rp)
		for i, x := range old {
			if results[i].ran {
				l.pre[x] = results[i]
			}
		}
		l.refresh, l.fresh = true, true
	}
	for i, x := range seg {
		if res, ok := l.pre[x]; (ok || !isSkill(x)) && (!res.ran || res.err != nil || res.c.Status != Satisfied) {
			seg, whole = seg[:i], false
			break
		}
	}
	if len(seg) == 0 {
		return // t needs a change now.
	}

	if l.mutated {
		// A new PATH can find another program.
		for _, x := range seg {
			if pt, ok := x.(*PackageTask); ok {
				pt.method = ""
			}
		}
	}
	readMethods(ctx, l.env, seg)
	l.env.markChanging(ctx)
	rp := newRunning(l.mr.p)
	rp.index = l.step + 1
	ran, versions := runUpdateNodes(ctx, l.env, seg, rp)
	defer versions()                                // No command runs after this function.
	l.mutated, l.recheck = true, len(l.updated) > 0 // Results of an earlier group are now old.
	l.pre, l.refresh, l.fresh = map[Task]checked{}, true, true
	l.verified = nil

	var rest []Task
	for _, x := range seg {
		err, ok := ran[x]
		if err != nil {
			detail := "update failed"
			if !hasPendingUpdate(x) {
				detail = "check failed" // FAM never applies a task after an error of its check.
			}
			l.updated[x] = updated{Failed, detail, err}
			whole = false
			continue
		}
		if ok || !hasPendingUpdate(x) {
			rest = append(rest, x)
		} else {
			whole = false // It did not start.
		}
	}
	if sr, ok := l.env.T.(transport.SessionRefresher); ok {
		if err := sr.RefreshSessionIfNeeded(ctx); err != nil {
			for _, x := range rest {
				if _, ok := ran[x]; ok {
					l.updated[x] = updated{Failed, "update failed", err}
				}
			}
			l.touched = true
			return
		}
	}
	// Probably no task needs a change now, so the verify scripts start with the checks. The loop
	// keeps their results only when it changes nothing after them.
	var wait func() map[int][2]shellRun
	if whole {
		w, stop := startVerify(ctx, l.mr, nil)
		defer stop()
		wait = w
	}
	// An update can also add its lines to a shell startup file, after the block of FAM. With all
	// blocks in place, the loop does not check them again at its end.
	blocks := 0
	if whole {
		for _, x := range l.order[:l.pos[t]] {
			if _, ok := x.(*BlockTask); ok {
				rest = append(rest, x)
				blocks++
			}
		}
	}
	rp = newRunning(l.mr.p)
	rp.index = l.step + 1
	// Another run can have changed the record during the updates. FAM reads it with the checks.
	var recordErr error
	confirmed := make(chan struct{})
	go func() { defer close(confirmed); recordErr = l.confirmRecord(ctx) }()
	results, _ := checkAll(ctx, l.env, rest, rp)
	<-confirmed
	if recordErr != nil {
		// Report what ran, and change nothing more.
		setError(l.r, recordErr)
		l.stopped, l.failedInSection, l.recordFailed, whole = true, true, true, false
	}
	changed := versions()
	for x, v := range changed {
		// A merged command that failed can still update some of its packages.
		if _, ok := ran[x]; !ok && v[1] != "" && v[0] != v[1] {
			detail, _ := updateDetail(v[0], v[1])
			l.updated[x] = updated{Changed, detail, nil}
		}
	}
	for i, x := range rest {
		res := results[i]
		if _, ok := ran[x]; ok {
			u := x.(*PackageTask).updateResult(l.env, changed[x], res)
			l.updated[x] = u
			whole = whole && u.err == nil
			continue
		}
		if res.ran && i < len(rest)-blocks {
			l.pre[x] = res
		}
		whole = whole && res.ran && res.err == nil && res.c.Status == Satisfied
	}
	if whole {
		l.verified = finishedPairs(l.mr, wait())
	}
}

// updateResult is the result of an update that ran without an error, from the versions before and
// after it. res is the check after it.
func (t *PackageTask) updateResult(env *Env, versions [2]string, res checked) updated {
	if !res.ran {
		return updated{Failed, "check after update failed", fmt.Errorf("FAM could not check %s after its update", t.Name())}
	}
	if res.err != nil {
		return updated{Failed, "check after update failed", res.err}
	}
	detail, changed := updateDetail(versions[0], versions[1])
	switch {
	case res.c.Status == Satisfied && changed:
		return updated{Changed, detail, nil}
	case res.c.Status == Satisfied:
		return updated{Unchanged, detail, nil}
	case t.Pin != "" && res.c.Detail != "install":
		return updated{Failed, detail, fmt.Errorf("the check finds a difference after the update: %s", res.c.Detail)}
	}
	return updated{Failed, "update failed", t.lostByUpdate(env)}
}
