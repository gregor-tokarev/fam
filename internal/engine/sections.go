package engine

import (
	"context"
	"fmt"
	"strings"

	"github.com/gregor-tokarev/fam/internal/config"
	"github.com/gregor-tokarev/fam/internal/output"
	"github.com/gregor-tokarev/fam/internal/pklgen/tasks"
	"github.com/gregor-tokarev/fam/internal/transport"
)

// VerifySpec is one verify script of a bundle.
type VerifySpec struct {
	Bundle string
	Name   string
	Event  string
	Script string
	// Group is the task group that the script proves, for example "bundle rustup".
	Group string
	// Gate is true when a pass of the script before apply makes the updates of Group unnecessary.
	Gate bool
}

// buildSections returns the task sections of one machine in run order:
// environment and secrets, agents, bundles (every machine, then the tags, then the machine),
// agents that need Node.js, skills, instructions.
func buildSections(ctx context.Context, env *Env, spec *config.Spec, staticOnly bool) ([]Section, []VerifySpec, error) {
	var out []Section
	envSec, err := environmentSection(env, spec, env.Secrets)
	if err != nil {
		return nil, nil, err
	}
	out = append(out, envSec)
	// Agents come after the environment, so that their installers see the variables (for
	// example a proxy) and the secrets.
	agentSec, lateAgents, err := agentsSections(env, spec)
	if err != nil {
		return nil, nil, err
	}
	if len(agentSec.Tasks) > 0 {
		out = append(out, agentSec)
	}
	var verify []VerifySpec
	for _, u := range spec.Bundles {
		s, err := bundleSection(ctx, u, env.Facts, staticOnly)
		if err != nil {
			return nil, nil, err
		}
		if len(s.Tasks) > 0 || s.SkipReason != "" {
			out = append(out, s)
		}
		if u.State != "present" || u.Skipped() {
			continue
		}
		for _, v := range u.Bundle.Verify {
			name := firstLine(v.Script)
			if v.Name != nil {
				name = *v.Name
			}
			verify = append(verify, VerifySpec{Bundle: u.Bundle.Name, Name: name, Event: string(v.Event), Script: v.Script, Group: "bundle " + u.Bundle.Name, Gate: true})
		}
	}
	if len(lateAgents.Tasks) > 0 {
		out = append(out, lateAgents)
	}
	// The skills of the bundle tasks: each name once, across all bundles.
	bundleSkills := map[string]string{}
	keep := map[string]bool{}
	var skillNames []string
	for _, sec := range out {
		for _, t := range sec.Tasks {
			if st, ok := t.(*SkillTask); ok {
				name, dir := st.skillName(), st.skillDir()
				if prev, ok := bundleSkills[name]; ok {
					return nil, nil, fmt.Errorf("two skills have the name %q: %s and %s", name, prev, dir)
				}
				bundleSkills[name] = dir
				keep[name] = true
				skillNames = append(skillNames, name)
			}
		}
	}
	// Each skill name that a bundle lists. Keep existing skills of skipped bundles without
	// loading their sources or verifying them.
	listed := map[string]bool{}
	for _, u := range spec.Bundles {
		for i, task := range append(append([]tasks.Task{}, u.Bundle.Tasks...), u.Bundle.Uninstall...) {
			if name, ok := bundleSkillName(task, u); ok {
				listed[name] = true
				if u.Skipped() && i < len(u.Bundle.Tasks) {
					keep[name] = true
				}
			}
		}
	}
	sk, err := skillsSection(env, keep, listed)
	if err != nil {
		return nil, nil, err
	}
	// A skill that an absent bundle removes but another bundle installs stays.
	installed := map[string]bool{}
	for _, n := range skillNames {
		installed[n] = true
	}
	for i := range out {
		kept := out[i].Tasks[:0]
		for _, t := range out[i].Tasks {
			if rt, ok := t.(*SkillRemoveTask); ok && installed[rt.Name_] {
				continue
			}
			kept = append(kept, t)
		}
		out[i].Tasks = kept
	}
	out = append(out, sk)
	in, err := instructionsSection(env, spec)
	if err != nil {
		return nil, nil, err
	}
	out = append(out, in)
	env.setLayouts(out)
	for _, a := range spec.Agents {
		verify = append(verify, agentVerify(a.Name, skillNames)...)
	}
	return out, verify, nil
}

// shellRun is one verify shell of verifyMachine. It keeps only the report row, not the output.
// For a connection error it keeps only the error, and the report makes the row from it.
type shellRun struct {
	row output.VerifyResult
	err error
	ran bool
}

// verifyRow is the report row of one verify shell.
func verifyRow(v VerifySpec, shell string, res transport.Result, err error) output.VerifyResult {
	if v.Event == "reconnect" {
		shell = "new connection"
	}
	vr := output.VerifyResult{Bundle: v.Bundle, Name: v.Name, Event: v.Event, Shell: shell, Code: res.Code}
	switch {
	case err != nil:
		vr.Status = "failed"
		vr.Code = -1
		vr.Output = err.Error()
	case res.Code == 0:
		vr.Status = "passed"
	default:
		vr.Status = "failed"
		vr.Output = tail(strings.TrimSpace(string(res.Stdout)+"\n"+string(res.Stderr)), 5)
	}
	return vr
}

// runVerify runs one verify script in a new login shell.
func runVerify(ctx context.Context, env *Env, v VerifySpec, interactive bool) (transport.Result, error) {
	return env.T.Run(ctx, transport.Cmd{Script: v.Script, LoginShell: true, Interactive: interactive, Timeout: verifyTimeout, Label: "verify " + v.Name})
}

// gateUpdates runs, before the apply loop, the verify scripts of each bundle and agent with a
// package update. When all these scripts pass in both shells, the tools of the group work, and FAM
// skips the updates of its packages: an update can take minutes (for example a Cargo build). It
// returns any gating verify results whose both shells passed so verifyMachine can reuse them if
// the apply loop changes nothing. It returns only a connection error.
//
// When all checks are satisfied, probably nothing changes, so FAM runs all other scripts here too.
//
// early returns the results of startVerify, when FAM started it before all checks ended.
func gateUpdates(ctx context.Context, mr *machineRun, pre map[Task]checked, early func() map[int][2]shellRun) (map[int][2]shellRun, error) {
	pkgs := map[string][]*PackageTask{}
	missing := map[string]bool{} // groups with a package that is not installed
	satisfied := true
	for _, s := range mr.sects {
		if s.SkipReason != "" {
			continue
		}
		for _, t := range s.Tasks {
			if res := pre[t]; res.err != nil || res.c.Status != Satisfied {
				satisfied = false
			}
			if pt, ok := t.(*PackageTask); ok && pt.Updates() {
				pkgs[pt.Group()] = append(pkgs[pt.Group()], pt)
				if res := pre[t]; res.err != nil || res.c.Status != Satisfied {
					missing[pt.Group()] = true
				}
			}
		}
	}
	if len(pkgs) == 0 && early == nil {
		return nil, nil
	}
	type item struct {
		idx  int
		v    VerifySpec
		gate bool // decides about the updates of its group
	}
	var items []item
	verified := map[string]bool{}
	failed := map[string]bool{}
	for i, v := range mr.verify {
		if v.Event != "fresh_shell" || !v.Gate || len(pkgs[v.Group]) == 0 {
			if satisfied && (v.Event == "fresh_shell" || v.Event == "reconnect") {
				items = append(items, item{idx: i, v: v})
			}
			continue
		}
		verified[v.Group] = true
		items = append(items, item{idx: i, v: v, gate: true})
	}
	cached := map[int][2]shellRun{}
	if len(items) > 0 {
		mr.p.Count("verifying before updates", len(items))
		// The script of a missing program fails, and an interactive shell then searches for a package
		// with that program, which is slow. So the first failure ends such a script.
		specs, stopOnFail := make([]VerifySpec, len(items)), make([]bool, len(items))
		for j, it := range items {
			specs[j], stopOnFail[j] = it.v, it.gate && missing[it.v.Group]
		}
		var pairs [][2]shellRun
		if early != nil {
			runs := early()
			for _, it := range items {
				pairs = append(pairs, runs[it.idx])
			}
		} else {
			pairs = runVerifyPairs(ctx, mr.env, mr.p, specs, stopOnFail, func(sr shellRun) bool {
				return sr.row.Status == "passed"
			})
		}
		for j, pair := range pairs {
			it := items[j]
			if transport.IsConnError(pair[0].err) {
				return nil, pair[0].err
			}
			if transport.IsConnError(pair[1].err) {
				return nil, pair[1].err
			}
			cached[it.idx] = pair
			if it.gate && (!pair[0].ran || pair[0].row.Status != "passed" || !pair[1].ran || pair[1].row.Status != "passed") {
				failed[it.v.Group] = true
			}
		}
	}
	for g, list := range pkgs {
		if failed[g] {
			continue
		}
		detail := "update skipped (no verify script; --update runs it)"
		if verified[g] {
			detail = "verify passed, update skipped"
		}
		for _, pt := range list {
			pt.SkipUpdate = detail
		}
	}
	// A failed script of a group runs again after its updates. The other scripts have one result.
	gates := map[int]bool{}
	for _, it := range items {
		gates[it.idx] = it.gate
	}
	reusable := map[int][2]shellRun{}
	for idx, pair := range finishedPairs(mr, cached) {
		if !gates[idx] || pair[0].row.Status == "passed" && pair[1].row.Status == "passed" {
			reusable[idx] = pair
		}
	}
	return reusable, nil
}

// verifyShells are the two shells of each fresh_shell script.
var verifyShells = [2]string{"noninteractive", "interactive"}

// verifyMachineWithCache runs the verify scripts in new shells, reusing cached fresh_shell results
// from gateUpdates when no task mutated the machine.
func verifyMachineWithCache(ctx context.Context, mr *machineRun, cached map[int][2]shellRun) {
	r := mr.res
	env := mr.env
	addRow := func(vr output.VerifyResult) {
		if vr.Status == "passed" {
			r.Counts.VerifyOK++
		} else {
			r.Counts.VerifyBad++
		}
		r.Verify = append(r.Verify, vr)
	}
	add := func(v VerifySpec, shell string, res transport.Result, err error) {
		addRow(verifyRow(v, shell, res, err))
	}
	run := func(ctx context.Context, v VerifySpec, interactive bool) (transport.Result, error) {
		return runVerify(ctx, env, v, interactive)
	}
	runnable := 0
	var toRun []int
	for i, v := range mr.verify {
		if v.Event == "fresh_shell" || v.Event == "reconnect" {
			runnable++
			if _, ok := cached[i]; !ok {
				toRun = append(toRun, i)
			}
		}
	}
	if len(toRun) > 0 || runnable > len(cached) {
		mr.p.Count("verifying", runnable)
	}

	runs := make([][2]shellRun, len(mr.verify))
	for i, pair := range cached {
		runs[i] = pair
	}

	if len(toRun) > 0 {
		specs := make([]VerifySpec, len(toRun))
		for j, idx := range toRun {
			specs[j] = mr.verify[idx]
		}
		pairs := runVerifyPairs(ctx, env, mr.p, specs, nil, func(shellRun) bool { return true })
		for j, pair := range pairs {
			runs[toRun[j]] = pair
		}
	}

	// Report the shells in config order, as if they ran one after the other: up to and
	// including the first shell, in config order, that lost the connection. A shell that did not
	// start after a connection error has no row.
	// A reconnect script already has a result when the connection is newer than the last change.
	var reconnect []VerifySpec
	var reconnected []output.VerifyResult
	for i, v := range mr.verify {
		switch v.Event {
		case "fresh_shell":
			for k := range verifyShells {
				sr := runs[i][k]
				if !sr.ran {
					continue
				}
				if transport.IsConnError(sr.err) {
					addRow(verifyRow(v, verifyShells[k], transport.Result{}, sr.err))
					setError(r, sr.err)
					return
				}
				addRow(sr.row)
			}
		case "reconnect":
			if runs[i][0].ran && runs[i][0].err == nil {
				reconnected = append(reconnected, runs[i][0].row)
			} else {
				reconnect = append(reconnect, v)
			}
		case "reboot":
			r.Verify = append(r.Verify, output.VerifyResult{Bundle: v.Bundle, Name: v.Name, Event: v.Event, Shell: "-", Status: "skipped", Output: "reboot verification is not in FAM version 0"})
		}
	}
	for _, row := range reconnected {
		addRow(row)
	}
	if len(reconnect) > 0 {
		mr.p.Stage("reconnecting to verify")
		if err := env.T.Reconnect(ctx); err != nil {
			setError(r, err)
			return
		}
		done := runnable - len(reconnect)
		again := runLoginShells(ctx, env, nil, reconnect, nil)
		for i, v := range reconnect {
			done++
			if again[i][0].ran && again[i][0].err == nil {
				addRow(again[i][0].row)
				continue
			}
			mr.p.Task(done, "verify "+v.Name)
			res, err := run(ctx, v, false)
			add(v, "new connection", res, err)
			if transport.IsConnError(err) {
				setError(r, err)
				return
			}
		}
	}
	if r.Counts.VerifyBad > 0 && r.Status != "error" {
		r.Status = "failed"
		r.ErrorKind = "verify"
		r.Error = "a verify script failed"
	}
}
