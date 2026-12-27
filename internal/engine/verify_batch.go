package engine

import (
	"context"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gregor-tokarev/fam/internal/progress"
	"github.com/gregor-tokarev/fam/internal/transport"
)

// runVerifyPairs executes the (noninteractive, interactive) verify pair for each spec in specs
// concurrently (capped below sshd MaxSessions on SSH), sharing the warm ControlMaster connection.
// runSecond controls whether the interactive shell runs after a non-connection noninteractive
// result (for example, gateUpdates skips interactive when noninteractive already failed).
//
// The two shells of a spec run at the same time, except when stopOnFail is true for its index: then
// the interactive shell starts only after the first shell passes. A nil stopOnFail is false for all.
func runVerifyPairs(ctx context.Context, env *Env, p *progress.Machine, specs []VerifySpec, stopOnFail []bool, runSecond func(shellRun) bool) [][2]shellRun {
	if len(specs) == 0 {
		return nil
	}
	if env.T.Kind() != "ssh" {
		return runLocalShells(ctx, env, newRunning(p), specs, stopOnFail)
	}
	runs := runLoginShells(ctx, env, newRunning(p), specs, stopOnFail)
	var mu sync.Mutex
	var stopAt atomic.Int64
	stopAt.Store(math.MaxInt64)
	var wg sync.WaitGroup
	// Keep SSH direct verify sessions below sshd MaxSessions (10).
	sem := make(chan struct{}, parallelCommands)
	rp := newRunning(p)
	for i, v := range specs {
		if v.Event == "reconnect" {
			continue
		}
		if a := runs[i]; a[0].err != nil || a[1].err != nil {
			break
		} else if a[1].ran || a[0].ran && !runSecond(a[0]) {
			continue
		}
		sem <- struct{}{}
		if int64(i) > stopAt.Load() {
			<-sem
			break
		}
		wg.Add(1)
		rp.begin(i, "verify "+v.Name)
		go func(i int, v VerifySpec) {
			defer wg.Done()
			defer func() { <-sem }()
			defer rp.end(i)
			for k, interactive := range []bool{false, true} {
				if k > 0 && int64(i) > stopAt.Load() {
					return
				}
				if k == 0 && runs[i][0].ran {
					continue
				}
				res, err := runVerify(ctx, env, v, interactive)
				conn := transport.IsConnError(err)
				var sr shellRun
				if conn {
					sr = shellRun{err: err, ran: true}
				} else {
					sr = shellRun{row: verifyRow(v, verifyShells[k], res, err), ran: true}
				}
				mu.Lock()
				runs[i][k] = sr
				if conn && int64(i) < stopAt.Load() {
					stopAt.Store(int64(i))
				}
				mu.Unlock()
				if conn || (k == 0 && !runSecond(sr)) {
					return
				}
			}
		}(i, v)
	}
	wg.Wait()
	return runs
}

// runLocalShells runs the specs on the cockpit. All shells run at the same time: many scripts wait
// for a network service, so one shell after the other would double the time. See runVerifyPairs for
// stopOnFail.
func runLocalShells(ctx context.Context, env *Env, rp *running, specs []VerifySpec, stopOnFail []bool) [][2]shellRun {
	runs := make([][2]shellRun, len(specs))
	sem := make(chan struct{}, maxCheckConcurrency(env.T))
	var wg sync.WaitGroup
	for i, v := range specs {
		if v.Event == "reconnect" {
			continue
		}
		rp.begin(i, "verify "+v.Name)
		run := func(k int) {
			res, err := runVerify(ctx, env, v, k == 1)
			runs[i][k] = shellRun{row: verifyRow(v, verifyShells[k], res, err), ran: true}
		}
		if stopOnFail != nil && stopOnFail[i] {
			sem <- struct{}{}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				defer rp.end(i)
				if run(0); runs[i][0].row.Status == "passed" {
					run(1)
				}
			}()
			continue
		}
		var left atomic.Int32
		left.Store(2)
		for k := range 2 {
			sem <- struct{}{}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				run(k)
				if left.Add(-1) == 0 {
					rp.end(i)
				}
			}()
		}
	}
	wg.Wait()
	return runs
}

// startVerify starts all fresh_shell and reconnect scripts of the machine in the background. wait
// returns the finished shells by the index of the script in mr.verify, and stop cancels the rest.
func startVerify(ctx context.Context, mr *machineRun, p *progress.Machine) (wait func() map[int][2]shellRun, stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	var specs []VerifySpec
	var idx []int
	for i, v := range mr.verify {
		if v.Event == "fresh_shell" || v.Event == "reconnect" {
			specs, idx = append(specs, v), append(idx, i)
		}
	}
	done := make(chan struct{})
	out := make(map[int][2]shellRun, len(specs))
	go func() {
		defer close(done)
		for j, pair := range runVerifyPairs(ctx, mr.env, p, specs, nil, func(shellRun) bool { return true }) {
			out[idx[j]] = pair
		}
	}()
	return func() map[int][2]shellRun { <-done; return out }, func() { cancel(); <-done }
}

// finishedPairs keeps the scripts whose shells all ran without a transport error.
func finishedPairs(mr *machineRun, pairs map[int][2]shellRun) map[int][2]shellRun {
	out := map[int][2]shellRun{}
	for i, pair := range pairs {
		if mr.verify[i].Event == "reconnect" {
			pair[1] = pair[0] // It has only one shell.
		}
		if pair[0].ran && pair[1].ran && pair[0].err == nil && pair[1].err == nil {
			out[i] = pair
		}
	}
	return out
}

// runLoginShells runs the specs in one round trip when the transport can start login shells on the
// machine. A shell that did not run has no result. After a lost connection, the first shell
// without a result has the error. See runVerifyPairs for stopOnFail.
func runLoginShells(ctx context.Context, env *Env, rp *running, specs []VerifySpec, stopOnFail []bool) [][2]shellRun {
	runs := make([][2]shellRun, len(specs))
	lr, ok := env.T.(transport.LoginShellRunner)
	if !ok {
		return runs
	}
	checks := make([]transport.LoginCheck, len(specs))
	for i, v := range specs {
		reconnect := v.Event == "reconnect"
		checks[i] = transport.LoginCheck{Script: v.Script, Label: "verify " + v.Name, Timeout: verifyTimeout,
			Interactive: !reconnect, StopOnFail: stopOnFail != nil && stopOnFail[i], NewConnection: reconnect}
		rp.begin(i, "verify "+v.Name)
	}
	// stopped reports whether the first shell of the check failed and the second one must not run.
	stopped := func(i int) bool {
		return checks[i].StopOnFail && runs[i][0].ran && runs[i][0].row.Status != "passed"
	}
	err := lr.RunLoginShells(ctx, checks, func(i, k int, res transport.Result, err error) {
		runs[i][k] = shellRun{row: verifyRow(specs[i], verifyShells[k], res, err), ran: true}
		if !checks[i].Interactive || runs[i][0].ran && runs[i][1].ran || stopped(i) {
			rp.end(i)
		}
	})
	if transport.IsConnError(err) {
		for i := range runs {
			for k := range runs[i] {
				if !runs[i][k].ran && (k == 0 || checks[i].Interactive && !stopped(i)) {
					runs[i][k] = shellRun{err: err, ran: true}
					return runs
				}
			}
		}
	}
	return runs
}

const verifyTimeout = 5 * time.Minute
