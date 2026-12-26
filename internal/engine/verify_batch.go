package engine

import (
	"context"
	"math"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gregor-tokarev/fam/internal/output"
	"github.com/gregor-tokarev/fam/internal/progress"
	"github.com/gregor-tokarev/fam/internal/transport"
)

// runVerifyPairs executes the (noninteractive, interactive) verify pair for each spec in specs
// concurrently (capped below sshd MaxSessions on SSH), sharing the warm ControlMaster connection.
// runSecond controls whether the interactive shell runs after a non-connection noninteractive
// result (for example, gateUpdates skips interactive when noninteractive already failed).
func runVerifyPairs(ctx context.Context, env *Env, p *progress.Machine, specs []VerifySpec, runSecond func(shellRun) bool) [][2]shellRun {
	if len(specs) == 0 {
		return nil
	}
	// StopOnFail is what a runSecond that looks at the result means: a failed first shell decides.
	runs := runLoginShells(ctx, env, newRunning(p), specs, !runSecond(shellRun{row: output.VerifyResult{Status: "failed"}, ran: true}))
	var mu sync.Mutex
	var stopAt atomic.Int64
	stopAt.Store(math.MaxInt64)
	var wg sync.WaitGroup
	// Keep SSH direct verify sessions below sshd MaxSessions (10).
	limit := parallelCommands
	if env.T.Kind() != "ssh" {
		limit = maxCheckConcurrency(env.T)
	}
	sem := make(chan struct{}, limit)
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

// runLoginShells runs the specs in one round trip when the transport can start login shells on the
// machine. A shell that did not run has no result. After a lost connection, the first shell
// without a result has the error.
func runLoginShells(ctx context.Context, env *Env, rp *running, specs []VerifySpec, stopOnFail bool) [][2]shellRun {
	runs := make([][2]shellRun, len(specs))
	lr, ok := env.T.(transport.LoginShellRunner)
	if !ok {
		return runs
	}
	checks := make([]transport.LoginCheck, len(specs))
	for i, v := range specs {
		reconnect := v.Event == "reconnect"
		checks[i] = transport.LoginCheck{Script: v.Script, Label: "verify " + v.Name, Timeout: verifyTimeout,
			Interactive: !reconnect, StopOnFail: stopOnFail, NewConnection: reconnect}
		rp.begin(i, "verify "+v.Name)
	}
	err := lr.RunLoginShells(ctx, checks, func(i, k int, res transport.Result, err error) {
		runs[i][k] = shellRun{row: verifyRow(specs[i], verifyShells[k], res, err), ran: true}
		if k == 1 || !checks[i].Interactive || stopOnFail && runs[i][k].row.Status != "passed" {
			rp.end(i)
		}
	})
	if transport.IsConnError(err) {
		for i := range runs {
			for k := range runs[i] {
				if !runs[i][k].ran && (k == 0 || checks[i].Interactive && !(stopOnFail && runs[i][0].row.Status != "passed")) {
					runs[i][k] = shellRun{err: err, ran: true}
					return runs
				}
			}
		}
	}
	return runs
}

const verifyTimeout = 5 * time.Minute
