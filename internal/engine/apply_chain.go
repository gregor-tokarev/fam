package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/gregor-tokarev/fam/internal/transport"
)

// The apply loop sends a run of tasks to the machine in one batch (a chain), so that the network
// wait does not grow with the number of tasks. The tasks run in the same order, each one checks
// right before it changes something, and the batch stops at the first result that is not the
// expected one. The loop then continues with that task in the normal way.
//
//   - A task that needs a file, link, or skill sends the write that its check planned. The write
//     runs only when the machine still has the state that the check found.
//   - A script or package sends the commands that applyTask would run (see sequencer). applyTask
//     then reads their results, so the rules and messages of a task are only in one place.
//   - Satisfied tasks send the reads of their check. The same results mean: still satisfied.

// sequencer is a task whose commands can run in a chain.
type sequencer interface {
	// sequence returns the commands that applyTask runs for this task when all goes well, in
	// order, or nil when the task cannot tell. The first check found a change.
	sequence(env *Env) []transport.SeqStep
}

func seqExec(sudo bool, fullScript string, timeoutMS int64) transport.SeqStep {
	return transport.SeqStep{Op: "exec", Script: fullScript, Sudo: sudo, TimeoutMS: timeoutMS}
}

type chainKind int

const (
	chainSame chainKind = iota
	chainPrim
	chainSeq
)

// chained is the result of one task of a chain. The loop reads it when it comes to the task.
type chained struct {
	kind   chainKind
	first  checked
	steps  []transport.SeqStep
	result transport.PrimResult
	err    error // the connection error that stopped the chain at this task
}

type chainOp struct {
	kind  chainKind
	tasks []Task
	op    transport.PrimOp
}

// buildChain collects operations from t to the first task that must run alone.
func (l *applyLoop) buildChain(t Task) []chainOp {
	var ops []chainOp
	paths := map[string]bool{}
	end := l.secEnd[t]
	restart := len(l.units) > 0
	envDirty := false // like applyLoop.envDirty
	for i := l.pos[t]; i < len(l.order); i++ {
		x := l.order[i]
		if i == end {
			// Units restart at the end of a section, before the next section starts.
			if restart && l.sectionHasRestarts[l.order[i-1]] {
				break
			}
			end, restart = l.secEnd[x], false
		}
		if _, ok := l.updated[x]; ok {
			break // Its update already ran: the loop stops here, or checks it again.
		}
		res, ok := l.first[x]
		if !ok || res.err != nil || l.chainTried[x] {
			break
		}
		co := chainOp{tasks: []Task{x}}
		sq, isSeq := x.(sequencer)
		switch {
		case res.c.Status == Satisfied && !hasPendingUpdate(x):
			if !res.readsKnown {
				return ops
			}
			if n := len(ops); n > 0 && ops[n-1].kind == chainSame {
				ops[n-1].tasks = append(ops[n-1].tasks, x)
				ops[n-1].op.Reqs = append(ops[n-1].op.Reqs, res.reads...)
				continue
			}
			co.kind = chainSame
			co.op = transport.PrimOp{Op: "same", Reqs: append([]transport.SpecReq(nil), res.reads...)}
		case res.c.Status == Change && res.c.Plan != nil:
			plan := res.c.Plan
			// Two tasks of one path: the second plan does not know the result of the first.
			if plan.TargetPath != "" && overlapsPath(paths, plan.TargetPath) {
				return ops
			}
			op, err := plan.finalizeOp(0, false)
			if err != nil {
				return ops
			}
			paths[plan.TargetPath] = true
			op.Want = plan.want()
			co.kind, co.op, restart = chainPrim, op, true
		case isSeq && res.c.Status == Change:
			// Packages of one manager install in one command (tryPackageBatch).
			if len(collectPackageBatch(l.order, i, l.first, l.secEnd, l.sectionHasRestarts)) > 1 {
				return ops
			}
			steps := sq.sequence(l.env)
			if len(steps) == 0 {
				return ops
			}
			co.kind, co.op, restart = chainSeq, transport.PrimOp{Op: "seq", Steps: steps}, true
		default:
			return ops
		}
		if envDirty && x.Group() != "environment" {
			ops[len(ops)-1].op.Reload, envDirty = true, false
		}
		if co.kind == chainPrim && (x.Group() == "environment" || mayChangeShellEnv(x)) {
			envDirty = true
		}
		ops = append(ops, co)
	}
	return ops
}

// runChain runs a chain that starts at t, and keeps the results in l.chained.
func (l *applyLoop) runChain(ctx context.Context, t Task) {
	tb, ok := l.env.T.(transport.TaskBatcher)
	if !ok || !tb.SupportsPrimBatch() || !tb.ReloadsShellEnv() || l.chainTried[t] {
		return
	}
	ops := l.buildChain(t)
	if len(ops) == 0 || len(ops) == 1 && ops[0].kind == chainSame {
		return
	}
	wire := make([]transport.PrimOp, len(ops))
	for i := range ops {
		ops[i].op.Index = i
		wire[i] = ops[i].op
	}
	record := l.firstRecord
	if record == nil && !l.recordSeen && l.mr.record.exists {
		record = l.mr.record.raw // Write the same record again: this fails when another run changed it.
	}
	if record != nil {
		wire = append([]transport.PrimOp{l.recordOp(record, len(ops))}, wire...)
	}
	l.env.markChanging(ctx)
	results := make(map[int]transport.PrimResult, len(ops))
	l.mr.p.Task(l.step+1, taskLabel(t))
	step := l.step
	err := tb.BatchPrims(ctx, wire, func(pr transport.PrimResult) {
		if pr.Index == len(ops) {
			if l.recordResult(tb, record, pr) != nil {
				l.firstRecord = record // flushRecord writes it, or fails.
			}
			return
		}
		results[pr.Index] = pr
		step += len(ops[pr.Index].tasks)
		if next := pr.Index + 1; next < len(ops) {
			l.mr.p.Task(step+1, taskLabel(ops[next].tasks[0]))
		}
	})
	for i, co := range ops {
		pr, ran := results[i]
		if ran && pr.Err != "" && co.kind != chainPrim {
			// The worker could not run the operation: these tasks run alone.
			pr.Stale = true
		}
		if ran && !pr.Stale {
			for _, x := range co.tasks {
				l.chained[x] = chained{kind: co.kind, first: l.first[x], steps: co.op.Steps, result: pr}
			}
			continue
		}
		if !ran && err != nil {
			l.chained[co.tasks[0]] = chained{first: l.first[co.tasks[0]], err: err}
			return
		}
		if ran {
			// The state is not the one of the first check: these tasks check again.
			for _, x := range co.tasks {
				l.chainTried[x] = true
			}
		}
		return
	}
}

// finishChained reports a task that ran in a chain.
func (l *applyLoop) finishChained(ctx context.Context, sectionName string, t Task, ch chained) {
	l.step++
	if ch.result.EnvChanged {
		l.env.T.(transport.TaskBatcher).MarkEnvChanged()
	}
	if ch.err != nil {
		l.afterChange(sectionName, t, Failed, ch.first.c.Detail, ch.err, touchApply)
		return
	}
	switch ch.kind {
	case chainPrim:
		st, err := Changed, primError(ch.first.c.Plan, ch.result)
		if err != nil {
			st = Failed
		}
		l.afterChange(sectionName, t, st, ch.first.c.Detail, err, touchApply)
	case chainSame:
		st, detail, err, tc := applyTask(ctx, l.env, t, &ch.first)
		l.afterChange(sectionName, t, st, detail, err, tc)
	case chainSeq:
		tb := l.env.T.(transport.TaskBatcher)
		tb.Replay(ch.steps, ch.result.Steps)
		st, detail, err, tc := applyTask(ctx, l.env, t, nil)
		if n := tb.EndReplay(); n > 0 && err == nil {
			st, err, tc = Failed, fmt.Errorf("internal error: FAM did not read %d results of this task", n), touchApply
		}
		l.afterChange(sectionName, t, st, detail, err, tc)
	}
}

// want is the state that verifyPrimResult expects, for the machine to compare.
func (p *PrimPlan) want() map[string]any {
	switch p.Op.Op {
	case "write":
		return map[string]any{"type": "file", "sha256": p.WantSHA256, "mode": uint32(p.WantMode.Perm())}
	case "symlink":
		return map[string]any{"type": "link", "target": p.WantTarget}
	case "skill_write":
		return map[string]any{"is_dir": true, "managed": true, "digest": p.WantDigest}
	}
	return nil
}

// primError is the error of a primitive that ran, or nil.
func primError(plan *PrimPlan, pr transport.PrimResult) error {
	if pr.Err != "" {
		err := errors.New(pr.Err)
		if plan.SudoKind != "" {
			err = sudoHint(err, plan.Op.Sudo, plan.SudoKind)
		}
		return err
	}
	return verifyPrimResult(plan, pr)
}

// sequence implements sequencer: check, apply, check.
func (t *ScriptTask) sequence(env *Env) []transport.SeqStep {
	check, missing := seqExec(t.sudo, env.userScriptFull(t.CheckSh), scriptTimeout.Milliseconds()), 100
	if t.CheckSh == "" {
		check, missing = transport.SeqStep{Op: "stat", Path: env.Path(t.Creates), Sudo: t.sudo}, 3
	}
	before, after := check, check
	before.OK, before.End = []int{missing}, []int{0}
	apply := seqExec(t.sudo, env.userScriptFull(t.ApplySh), scriptTimeout.Milliseconds())
	apply.OK, after.OK = []int{0}, []int{0}
	return []transport.SeqStep{before, apply, after}
}

// sequence implements sequencer. A pinned version, a removal, and apt (its command depends on the
// packages before it) run alone.
func (t *PackageTask) sequence(env *Env) []transport.SeqStep {
	if t.Absent || t.Pin != "" || t.Manager == "apt" {
		return nil
	}
	find := t.specReqs(env)[0]
	step := func(ok ...int) transport.SeqStep {
		st := seqExec(find.Sudo, find.Script, find.TimeoutMS)
		st.OK = ok
		return st
	}
	run := func(script string) transport.SeqStep {
		st := seqExec(t.applySudo(), env.userScriptFull(script), scriptTimeout.Milliseconds())
		st.OK = []int{0}
		return st
	}
	var version []transport.SeqStep
	if cmd := t.versionScript(env); cmd != "" {
		st := seqExec(t.sudo, env.userScriptFull(cmd), find.TimeoutMS)
		st.Any = true
		version = append(version, st)
	}
	var out []transport.SeqStep
	first := step(3)
	if !t.Updates() {
		first.End = []int{0}
	}
	out = append(out, first)
	if t.Manager != "" {
		out = append(out, step(3)) // Apply asks the manager again.
	}
	out = append(append(out, run(t.Install)), version...)
	return append(out, step(0))
}
