package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gregor-tokarev/fam/internal/config"
	"github.com/gregor-tokarev/fam/internal/daemon"
	"github.com/gregor-tokarev/fam/internal/facts"
	"github.com/gregor-tokarev/fam/internal/output"
	"github.com/gregor-tokarev/fam/internal/progress"
	"github.com/gregor-tokarev/fam/internal/schema"
	"github.com/gregor-tokarev/fam/internal/secrets"
	"github.com/gregor-tokarev/fam/internal/transport"
	"github.com/gregor-tokarev/fam/internal/version"
)

// Mode is the command.
type Mode string

// Modes.
const (
	ModePlan   Mode = "plan"
	ModeApply  Mode = "apply"
	ModeVerify Mode = "verify"
)

// Options configure a run.
type Options struct {
	Mode         Mode
	Project      *Project
	Machines     []string
	Serial       bool
	SSHConfig    string
	SudoPassword func(ctx context.Context) ([]byte, error)
	Observer     transport.Observer
	// Progress receives short progress lines (for example the pkl download). It can be nil.
	Progress io.Writer
	// Reporter shows the stages and the tasks while the run runs. It can be nil.
	Reporter *progress.Reporter
	RunID    string
	// OnRedactor receives the redactor for the secret values, so that the run log can hide them.
	OnRedactor func(*output.Redactor)
	// LogDir is the folder of the run log, or "". FAM shows it with the result.
	LogDir string
	// RefreshSecrets reads the secrets from Infisical also when the cache is fresh.
	RefreshSecrets bool
	// Update runs the update command of each package. Without it, apply skips the updates of a
	// bundle or agent whose verify scripts pass before the apply loop.
	Update bool
	// Diff makes a plan compare the content of files. Only the text output shows it.
	Diff bool
}

// machineRun holds the state of one machine during a run.
type machineRun struct {
	m      config.Machine
	p      *progress.Machine
	res    *output.MachineResult
	env    *Env
	spec   *config.Spec
	sects  []Section
	verify []VerifySpec
	// update runs all updates (--update).
	update bool
	// record is nil for verify.
	record *bundleRecord
}

// Run runs plan, apply, or verify.
func Run(ctx context.Context, opts Options) *output.Run {
	start := time.Now()
	res := &output.Run{Command: string(opts.Mode), RunID: opts.RunID, Version: version.Version, Started: start.UTC().Format(time.RFC3339),
		Base: opts.Project.Base, Config: opts.Project.ConfigPath, Machines: []output.MachineResult{}}
	defer func() {
		res.Duration = time.Since(start).Round(time.Millisecond).String()
		res.OK = res.Error == ""
		for i := range res.Machines {
			m := &res.Machines[i]
			res.Summary.Plus(m.Counts)
			if m.Status == "failed" || m.Status == "error" || m.Status == "conflict" {
				res.OK = false
			}
			if m.Counts.VerifyBad > 0 {
				res.OK = false
			}
		}
	}()
	fail := func(err error) *output.Run { res.Error = err.Error(); return res }

	// 1. Validate the config.
	pkg, err := schema.Current()
	if err != nil {
		return fail(err)
	}
	// Put the fam package of this binary into the Pkl cache, so that Pkl needs no download.
	if err := schema.SeedAll(pkg); err != nil {
		return fail(fmt.Errorf("write the fam package into the Pkl cache: %w", err))
	}
	if err := schema.Check(opts.Project.Base, pkg); err != nil {
		return fail(err)
	}
	if _, err := os.Stat(opts.Project.ConfigPath); err != nil {
		return fail(fmt.Errorf("no config entrypoint: %w", err))
	}
	opts.Reporter.Step("evaluating the config")
	ev := config.NewLazyEvaluator(opts.Project.Base, opts.Project.ConfigPath, pkg.Checksum, opts.Progress)
	defer ev.Close()
	local := facts.Facts{}
	{
		lt := transport.NewLocal("cockpit", nil, nil)
		if f, err := facts.CollectLocalCached(ctx, lt, "", true, nil); err == nil {
			local = f
		}
	}
	// Step 1 reads only what does not depend on the facts of a machine: the machines with their
	// tags, and the secrets. Pkl is lazy, so the rest of the config is not evaluated here.
	// FAM evaluates and validates the full config once for each machine, with its own facts.
	vprops := local.Properties()
	machines, sec, err := ev.Init(ctx, vprops)
	if err != nil {
		return fail(err)
	}
	if len(machines) == 0 {
		return fail(errors.New("the config has no machines"))
	}
	if err := checkProject(opts.Project); err != nil {
		return fail(err)
	}
	// All secret values that FAM hides: the values of the cockpit file, and the old values that
	// it finds in the secrets file of each machine (after a rotation, scripts still see them).
	var secretMu sync.Mutex
	var hidden []string
	// known is only text that shownFacts and shownPaths also have, so that FAM warns about each
	// secret in it.
	known := output.Known{Paths: []string{local.Home, opts.Project.Base}}
	redactor := output.NewRedactor(nil, known)
	addSecrets := func(values []string, names output.Known) {
		secretMu.Lock()
		defer secretMu.Unlock()
		hidden = append(hidden, values...)
		known.Paths = append(known.Paths, names.Paths...)
		known.Names = append(known.Names, names.Names...)
		redactor = output.NewRedactor(hidden, known)
		opts.Reporter.SetRedactor(redactor)
		if opts.OnRedactor != nil {
			opts.OnRedactor(redactor)
		}
	}
	var secretList []secrets.Secret
	defer func() {
		secretMu.Lock()
		defer secretMu.Unlock()
		output.Redact(res, redactor)
		output.RedactDiffs(res, hidden, redactor)
		if opts.Mode == ModeVerify {
			return
		}
		// After Redact: a secret value can also be a word of the warning.
		for i := range res.Machines {
			r := &res.Machines[i]
			for _, m := range machines {
				if m.Name == r.Name {
					text := append(shownFacts(m, r.Facts), shownPaths(opts.Project, local.Home, opts.LogDir)...)
					text = append(text, shown{"a user name", local.User})
					for _, t := range r.Tasks {
						if name, ok := strings.CutPrefix(t.Group, "bundle "); ok {
							text = append(text, shown{"a bundle name", strings.TrimSuffix(name, deletedSuffix)})
						}
					}
					// A bundle can have only verify scripts.
					for _, v := range r.Verify {
						if !strings.HasPrefix(v.Bundle, "agent ") {
							text = append(text, shown{"a bundle name", v.Bundle})
						}
					}
					r.Warnings = append(r.Warnings, shownSecrets(secretList, redactor, text)...)
				}
			}
		}
	}()
	var secretWarnings []string
	if sec != nil {
		opts.Reporter.Step("reading the secrets")
		src, err := loadSecrets(ctx, sec, opts.Project.Base, opts.RefreshSecrets, false)
		// Hide the credentials also when the read failed.
		addSecrets(src.values(), output.Known{})
		if err != nil {
			return fail(err)
		}
		secretList, secretWarnings = src.List, src.Warnings
	}
	cockpits := 0
	for _, m := range machines {
		if m.IsCockpit() {
			cockpits++
		}
	}
	if cockpits > 1 {
		return fail(fmt.Errorf("the config has %d machines with `cockpit = true`. Only one machine can be the cockpit", cockpits))
	}
	if len(opts.Machines) > 0 {
		var sel []config.Machine
		for _, name := range opts.Machines {
			found := false
			for _, m := range machines {
				if m.Name == name {
					sel = append(sel, m)
					found = true
				}
			}
			if !found {
				return fail(fmt.Errorf("--machine %s: the config has no machine with this name", name))
			}
		}
		machines = sel
	}
	if len(machines) == 0 {
		return fail(errors.New("the config has no machines"))
	}
	// Only the machines of this run: FAM does not show the others, so it cannot warn about them.
	var names output.Known
	for _, m := range machines {
		names.Names = append(names.Names, m.Name)
		if !m.IsCockpit() {
			names.Names = append(names.Names, m.User, m.Address)
		}
	}
	addSecrets(nil, names)

	// 2-7 for each machine. Machines run in parallel unless --serial.
	runs := make([]*machineRun, len(machines))
	// Add all machines before the first starts, so that the live lines keep their order.
	machineProgress := make([]*progress.Machine, len(machines))
	for i, m := range machines {
		machineProgress[i] = opts.Reporter.Machine(m.Name)
	}
	work := func(i int) {
		m := machines[i]
		mr := &machineRun{m: m, p: machineProgress[i], update: opts.Update, res: &output.MachineResult{Name: m.Name, Cockpit: m.Cockpit, Tags: m.Tags, Tasks: []output.TaskResult{}}}
		mr.res.Warnings = append(mr.res.Warnings, secretWarnings...)
		runs[i] = mr
		// pkl-go sends the requests of all evaluators over one channel, so machines can evaluate
		// at the same time.
		runMachine(ctx, opts, mr, local, secretList, addSecrets, func(props map[string]string) (*config.Spec, error) {
			return ev.EvalSpec(ctx, m.Name, props)
		})
		mr.p.Done(mr.res.Status)
	}
	if opts.Serial {
		for i := range machines {
			work(i)
		}
	} else {
		var wg sync.WaitGroup
		for i := range machines {
			wg.Add(1)
			go func(i int) { defer wg.Done(); work(i) }(i)
		}
		wg.Wait()
	}
	for _, mr := range runs {
		res.Machines = append(res.Machines, *mr.res)
	}
	sort.SliceStable(res.Machines, func(i, j int) bool { return res.Machines[i].Name < res.Machines[j].Name })
	return res
}

// checkProject stops when the base does not contain the directories that the config needs.
func checkProject(p *Project) error {
	if st, err := os.Stat(p.InstructionsDir); err != nil || !st.IsDir() {
		return fmt.Errorf("the project has no instructions directory %s. Create it with an AGENTS.md file, or set --instructions", p.InstructionsDir)
	}
	if _, err := os.Stat(p.InstructionsDir + "/AGENTS.md"); err != nil {
		return fmt.Errorf("the project has no %s/AGENTS.md. Create it (it can be empty)", p.InstructionsDir)
	}
	return nil
}

type evalSpecFunc func(props map[string]string) (*config.Spec, error)

func setError(r *output.MachineResult, err error) {
	r.Status = "error"
	r.Error = err.Error()
	switch {
	case transport.IsConnError(err):
		r.ErrorKind = "connection"
	case errors.Is(err, facts.ErrWindows):
		r.ErrorKind = "unsupported"
	default:
		var ee *config.EvalError
		var ce *config.ConfigError
		if errors.As(err, &ee) || errors.As(err, &ce) {
			r.ErrorKind = "config"
		} else if r.ErrorKind == "" {
			r.ErrorKind = "task"
		}
	}
}

func runMachine(ctx context.Context, opts Options, mr *machineRun, cockpitFacts facts.Facts, secretList []secrets.Secret, addSecrets func([]string, output.Known), evalSpec evalSpecFunc) {
	m := mr.m
	var t transport.Transport
	if m.IsCockpit() {
		l := transport.NewLocal(m.Name, opts.SudoPassword, opts.Observer)
		t = l
		mr.res.Transport = "local"
	} else {
		if m.Address == "" {
			setError(mr.res, fmt.Errorf("machine %s has no address", m.Name))
			return
		}
		sshT := transport.NewSSH(m.Name, m.Target(), opts.SSHConfig, opts.Observer)
		sshT.Pool = daemon.NewPool()
		t = sshT
		mr.res.Transport = "ssh"
		mr.res.Target = m.Target()
	}
	defer t.Close()

	// 2. Collect facts (and read existing secrets file + run speculative checks in the same
	// initial SSH connection when cached facts are available).
	mr.p.Stage("collecting facts")
	var f facts.Facts
	var err error
	var oldSecrets []byte
	var oldSecretsKnown, secretsUnreadable bool

	var specSpec *config.Spec
	var specEnv *Env
	var specSects []Section
	var specVerify []VerifySpec
	var specHit bool

	if m.IsCockpit() && cockpitFacts.OS != "" {
		f = cockpitFacts
		f.Machine = m.Name
		f.Cockpit = m.Cockpit
		f.Tags = append([]string{}, m.Tags...)
	} else if sbs, ok := t.(transport.SpecBootstrapper); ok {
		var expectedSHA string
		var specReqs []transport.SpecReq
		cf, hasCF := facts.LoadCache(m.Target(), opts.SSHConfig, m.Name, m.Cockpit, m.Tags)
		if hasCF && (opts.Mode == ModePlan || opts.Mode == ModeApply) {
			if sp, serr := evalSpec(cf.Facts.Properties()); serr == nil {
				se := &Env{T: t, Facts: cf.Facts, Machine: m, Project: opts.Project, Secrets: secretList, Diff: opts.Diff}
				if ss, sv, berr := buildSections(ctx, se, sp, false); berr == nil {
					specSpec, specEnv, specSects, specVerify = sp, se, ss, sv
					expectedSHA = cf.RawSHA256
					specReqs = buildSpecChecks(se, ss, opts.Mode == ModeApply && opts.Update)
					specReqs = append(specReqs, specRead(false, se.Home(bundlesRecord), transport.ReadOpts{}))
				}
			}
		}
		boot, berr := sbs.BootstrapSpec(ctx, facts.Script(), secretsFile, expectedSHA, specReqs)
		err = berr
		if err == nil {
			factsRes := boot.FactsRes
			oldSecrets = boot.SecretsData
			specHit = boot.SpecHit
			f, err = facts.Parse(ctx, t, factsRes, m.Name, m.Cockpit, m.Tags)
			oldSecretsKnown = true
			secretsUnreadable = boot.SecretsUnreadable
			if !boot.SecretsExists {
				oldSecrets = nil
			}
			if err == nil {
				liveSHA := facts.RawHash(factsRes.Stdout)
				if !hasCF || liveSHA != cf.RawSHA256 {
					facts.SaveCache(m.Target(), opts.SSHConfig, factsRes.Stdout, liveSHA)
				}
				if liveSHA != expectedSHA {
					specHit = false
					sbs.ClearSpecCache()
				}
			}
		}
	} else {
		f, err = facts.Collect(ctx, t, m.Name, m.Cockpit, m.Tags)
	}
	if err != nil {
		setError(mr.res, err)
		return
	}
	t.SetOS(f.OS)
	if l, ok := t.(*transport.Local); ok {
		l.Shell = f.Shell
	}
	mr.res.Facts = &f
	mr.env = &Env{T: t, Facts: f, Machine: m, Project: opts.Project, Secrets: secretList, Diff: opts.Diff}
	// Hide the old values of the secrets file on the machine before any script runs.
	if !oldSecretsKnown {
		data, ok, err := t.ReadFile(ctx, mr.env.Home(secretsFile), false)
		if err != nil {
			setError(mr.res, err)
			return
		}
		if ok {
			oldSecrets = data
		}
	}
	old, oldErr := secrets.Parse(oldSecrets)
	var oldValues []string
	for _, s := range old {
		oldValues = append(oldValues, s.Value)
	}
	addSecrets(oldValues, output.Known{Paths: []string{f.Home}, Names: []string{f.User, f.Hostname}})
	if secretsUnreadable {
		setError(mr.res, fmt.Errorf("FAM cannot read ~/%s on this machine, so it cannot hide the old secrets in the output: it is not a regular file, or the user has no permission. Remove it, then run FAM again", secretsFile))
		return
	}
	if oldErr != nil {
		setError(mr.res, fmt.Errorf("FAM cannot read the old secrets in ~/%s on this machine, so it cannot hide them in the output: %w. Remove the file, then run FAM again", secretsFile, oldErr))
		return
	}

	// Read the record of the bundles while Pkl runs, to save a round trip.
	record := func() (*bundleRecord, error) { return nil, nil }
	if opts.Mode == ModePlan || opts.Mode == ModeApply {
		record = readRecord(ctx, mr.env)
		defer record()
	}

	// 3. Evaluate Pkl for this machine (or reuse the verified speculative evaluation).
	var spec *config.Spec
	var sects []Section
	var verify []VerifySpec
	if specHit && specSpec != nil && specSects != nil {
		spec = specSpec
		specEnv.Facts = f
		mr.env = specEnv
		sects, verify = specSects, specVerify
		if opts.Mode == ModePlan || opts.Mode == ModeApply {
			mr.res.Warnings = append(mr.res.Warnings, missingSecrets(spec, secretList)...)
		}
		mr.spec = spec
		mr.sects, mr.verify = sects, verify
	} else {
		mr.p.Stage("evaluating the config")
		spec, err = evalSpec(f.Properties())
		if err != nil {
			setError(mr.res, err)
			return
		}
		if opts.Mode == ModePlan || opts.Mode == ModeApply {
			mr.res.Warnings = append(mr.res.Warnings, missingSecrets(spec, secretList)...)
		}
		mr.spec = spec
		mr.p.Stage("preparing the tasks")
		sects, verify, err = buildSections(ctx, mr.env, spec, false)
		if err != nil {
			mr.res.ErrorKind = "config"
			setError(mr.res, err)
			return
		}
		mr.sects, mr.verify = sects, verify
	}

	if opts.Mode == ModePlan || opts.Mode == ModeApply {
		if mr.record, err = record(); err != nil {
			setError(mr.res, err)
			return
		}
		addRemovals(mr)
	}

	defer mr.warnStays()
	switch opts.Mode {
	case ModePlan:
		planMachine(ctx, mr)
	case ModeApply:
		applyMachine(ctx, mr)
	case ModeVerify:
		// A script does not need the skill sources, so FAM does not wait for GitHub first.
		mr.p.Count("verifying", len(mr.verify))
		wait, stop := startVerify(ctx, mr, mr.p)
		defer stop()
		if err := resolveAllSkills(ctx, mr.sects); err != nil {
			mr.res.ErrorKind = "config"
			setError(mr.res, err)
			return
		}
		mr.res.Status = "ok"
		for _, s := range mr.sects {
			recordSkippedSection(mr.res, s)
		}
		verifyMachineWithCache(ctx, mr, wait())
	}
}

func taskResult(t Task, st Status, detail string, err error) output.TaskResult {
	tr := output.TaskResult{Group: t.Group(), Kind: t.Kind(), Name: t.Name(), Status: string(st), Detail: detail, Remove: removes(t)}
	if err != nil {
		tr.Error = err.Error()
	}
	return tr
}

// removes is true when the change of a task removes something from the machine.
func removes(t Task) bool {
	switch t := t.(type) {
	case *FileTask:
		return t.Absent
	case *SymlinkTask:
		return t.Absent
	case *MergeTask:
		return t.Absent
	case *ServiceTask:
		return t.Absent
	case *LingerTask:
		return t.Absent
	case *PackageTask:
		return t.Absent
	case *GitHubReleaseTask:
		return t.Absent
	case *ScriptTask:
		return t.Uninstall
	case *OwnedRemoveTask, *SkillRemoveTask, *SkillPruneTask:
		return true
	}
	return false
}

// check runs the check of one task and classifies its error.
func check(ctx context.Context, env *Env, t Task) (Check, error) {
	o := removalOf(t)
	if o != nil {
		*o = orphan{}
	}
	c, err := t.Check(ctx, env)
	if o != nil && err != nil && !transport.IsConnError(err) && ctx.Err() == nil {
		o.keep = true
		return o.leave("FAM cannot check it: " + strings.TrimSuffix(err.Error(), ".") + ". FAM tries again on the next apply"), nil
	}
	if err != nil {
		var ce *CheckError
		if errors.As(err, &ce) && ce.Conflict {
			return Check{Status: Conflict}, err
		}
		return Check{Status: Error}, err
	}
	return c, nil
}

// parallelCommands is the number of direct SSH checks or verify shells that run at the same time
// on one machine. Staying well below OpenSSH's default MaxSessions (10) leaves room for the
// persistent wire session and asynchronous PTY session teardown on sshd.
const parallelCommands = 5

// checked is the result of one check of checkAll.
type checked struct {
	c   Check
	err error
	// ran is false when FAM did not start the check after a connection error of another check.
	ran bool
	// reads is what the check read on the machine. readsKnown is false when FAM cannot compare it.
	reads      []transport.SpecReq
	readsKnown bool
}

// checkAll runs the checks of tasks at the same time and returns the results in the order of
// tasks. After a connection error it starts no new checks, and lets the running checks end:
// a check can wait for a download that other machines share. FAM starts the checks in order, so
// a check that did not start comes after a check with a connection error. connErr is the first
// connection error. rp shows the progress; it can be nil.
func maxCheckConcurrency(t transport.Transport) int {
	if cp, ok := t.(transport.ConcurrencyProvider); ok {
		if n := cp.MaxConcurrency(); n > 0 {
			return n
		}
	}
	return parallelCommands
}

func checkAll(ctx context.Context, env *Env, ts []Task, rp *running) (out []checked, connErr error) {
	out = make([]checked, len(ts))
	prevCache := env.mgrCache
	env.mgrCache = newManagerCache(ts)
	defer func() { env.mgrCache = prevCache }()
	var wg sync.WaitGroup
	if env.T.Kind() == "ssh" && !env.changed.Load() {
		// Do not wait for the first task that needs the answers: that is one more network wait.
		for _, l := range env.layouts {
			wg.Add(1)
			go func() { defer wg.Done(); l.run(ctx, env) }()
		}
	}
	var mu sync.Mutex
	var stop atomic.Bool
	sem := make(chan struct{}, maxCheckConcurrency(env.T))
	for i, t := range ts {
		sem <- struct{}{}
		if stop.Load() {
			<-sem
			break
		}
		wg.Add(1)
		rp.begin(i, taskLabel(t))
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			var rec transport.ReadRecorder
			c, err := check(transport.WithReadRecorder(ctx, &rec), env, t)
			// A detail can be a part of the full output of a script: keep only a copy of the
			// detail, so that the output does not stay in memory.
			c.Detail = strings.Clone(c.Detail)
			var sle *skillLoadError
			if err != nil && !transport.IsConnError(err) && !errors.As(err, &sle) {
				// Keep only the message (an ExitError holds all output of the script): all
				// results stay in memory until the last check ends.
				err = &CheckError{Conflict: c.Status == Conflict, Msg: err.Error()}
			}
			res := checked{c: c, err: err, ran: true}
			res.reads, res.readsKnown = rec.Reads()
			mu.Lock()
			out[i] = res
			if transport.IsConnError(err) {
				stop.Store(true)
				if connErr == nil {
					connErr = err
				}
			}
			mu.Unlock()
			rp.end(i)
		}()
	}
	wg.Wait()
	return out, connErr
}

// running shows the progress of steps that run at the same time: the number of finished steps,
// and the step that runs for the longest time, so that a slow step has its own name.
type running struct {
	mu    sync.Mutex
	p     *progress.Machine
	done  int
	steps map[int]runningStep
	// index, when it is not zero, is the step number to show, in place of the count.
	index int
}

type runningStep struct {
	label string
	at    time.Time
}

func newRunning(p *progress.Machine) *running {
	return &running{p: p, steps: map[int]runningStep{}}
}

func (r *running) begin(id int, label string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.steps[id] = runningStep{label: label, at: time.Now()}
	r.show()
}

func (r *running) end(id int) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.steps, id)
	r.done++
	r.show()
}

// show names the oldest running step. The caller holds the lock.
func (r *running) show() {
	var oldest runningStep
	for _, st := range r.steps {
		if oldest.at.IsZero() || st.at.Before(oldest.at) {
			oldest = st
		}
	}
	i := r.done
	if r.index > 0 {
		i = r.index
	}
	r.p.TaskSince(i, oldest.label, oldest.at)
}

// recordSkippedSection reports an unsupported bundle in every output format.
func recordSkippedSection(r *output.MachineResult, s Section) bool {
	if s.SkipReason == "" {
		return false
	}
	r.Tasks = append(r.Tasks, output.TaskResult{Group: s.Name, Kind: "bundle", Name: strings.TrimPrefix(s.Name, "bundle "), Status: string(Skipped), Detail: s.SkipReason})
	r.Counts.Add(string(Skipped))
	return true
}

// clearSpecCache ends the use of the check results that came with the first connection.
func clearSpecCache(env *Env) {
	if sbs, ok := env.T.(transport.SpecBootstrapper); ok {
		sbs.ClearSpecCache()
	}
}

// 4. Plan: run every check. The checks run at the same time.
func planMachine(ctx context.Context, mr *machineRun) {
	defer clearSpecCache(mr.env)
	r := mr.res
	r.Status = "ok"
	mr.p.Count("checking", countTasks(mr.sects, true))
	var ts []Task
	for _, s := range mr.sects {
		if s.SkipReason == "" {
			ts = append(ts, s.Tasks...)
		}
	}
	results, connErr := checkAll(ctx, mr.env, ts, newRunning(mr.p))
	if err := resolveAllSkills(ctx, mr.sects); err != nil {
		r.ErrorKind = "config"
		setError(r, err)
		return
	}
	i := 0
	for _, s := range mr.sects {
		if recordSkippedSection(r, s) {
			continue
		}
		for _, t := range s.Tasks {
			res := results[i]
			i++
			if !res.ran {
				setError(r, connErr)
				return
			}
			tr := taskResult(t, res.c.Status, res.c.Detail, res.err)
			tr.Diff = res.c.Diff
			r.Tasks = append(r.Tasks, tr)
			r.Counts.Add(string(res.c.Status))
			if transport.IsConnError(res.err) {
				setError(r, res.err)
				return
			}
		}
	}
	switch {
	case r.Counts.Conflict > 0:
		r.Status = "conflict"
	case r.Counts.Error > 0:
		r.Status = "error"
		r.ErrorKind = "task"
		r.Error = fmt.Sprintf("%d checks failed", r.Counts.Error)
	case r.Counts.Change > 0:
		r.Status = "changes"
	}
}

// 5-6. Apply: plan first, stop on a conflict, then check, apply, and check again for each task.
func applyMachine(ctx context.Context, mr *machineRun) {
	r := mr.res
	env := mr.env
	// The plan stops with a conflict before any change. The checks run at the same time.
	mr.p.Count("checking", countTasks(mr.sects, false))
	var all []Task
	for _, s := range mr.sects {
		all = append(all, s.Tasks...)
	}
	// The check of a remote skill waits for GitHub. When all other checks are satisfied, probably
	// nothing changes, and FAM starts the verify scripts before GitHub answers. gateUpdates keeps
	// their results only while nothing changes.
	var ready, waiting []Task
	for _, t := range all {
		if st, ok := t.(*SkillTask); ok && !st.loaded() {
			waiting = append(waiting, t)
		} else {
			ready = append(ready, t)
		}
	}
	checks := make(map[Task]checked, len(all))
	results, connErr := checkAll(ctx, env, ready, newRunning(mr.p))
	if mr.update {
		readMethods(ctx, env, ready) // The answers came with the first connection.
	}
	satisfied := connErr == nil
	for i, t := range ready {
		checks[t] = results[i]
		satisfied = satisfied && results[i].err == nil && results[i].c.Status == Satisfied
	}
	var early func() map[int][2]shellRun
	// The updates also do not wait for GitHub, when the skills are on the machine: these skills can
	// have no conflict. The loop checks them after the updates.
	if len(waiting) > 0 && satisfied && mr.update && skillsManaged(ctx, env, waiting) {
		l := newApplyLoop(mr, checks)
		for _, t := range waiting {
			l.satisfied[t] = true
			l.first[t] = checked{c: Check{Status: Satisfied}, ran: true}
		}
		clearSpecCache(env)
		l.run(ctx, nil)
		return
	}
	if len(waiting) > 0 && connErr == nil {
		if satisfied && !mr.update {
			wait, stop := startVerify(ctx, mr, nil)
			defer stop()
			early = wait
		}
		results, connErr = checkAll(ctx, env, waiting, newRunning(mr.p))
		for i, t := range waiting {
			checks[t] = results[i]
		}
	}
	clearSpecCache(env)
	if err := resolveAllSkills(ctx, mr.sects); err != nil {
		r.ErrorKind = "config"
		setError(r, err)
		return
	}
	// pre holds the result of this check for each task. The apply loop uses it while no task
	// before has changed the machine, so that a task that needs nothing costs one check, not two.
	pre := make(map[Task]checked, len(all))
	for _, t := range all {
		res := checks[t]
		if !res.ran {
			setError(r, connErr)
			return
		}
		if transport.IsConnError(res.err) {
			setError(r, res.err)
			return
		}
		pre[t] = res
		if res.c.Status == Conflict {
			r.Tasks = append(r.Tasks, taskResult(t, Conflict, "", res.err))
			r.Counts.Add(string(Conflict))
		}
	}
	if r.Counts.Conflict > 0 {
		r.Status = "conflict"
		r.Error = "the plan has conflicts. FAM changed nothing on this machine"
		r.ErrorKind = "task"
		return
	}
	// Start downloading any unsatisfied GitHubRelease assets in parallel with update gates and earlier apply tasks.
	defer prefetchReleases(ctx, env, all, pre)()
	var preVerify map[int][2]shellRun
	if !mr.update {
		var err error
		preVerify, err = gateUpdates(ctx, mr, pre, early)
		if err != nil {
			setError(r, err)
			return
		}
	}
	if early != nil {
		early() // No script runs while FAM changes the machine.
	}
	newApplyLoop(mr, pre).run(ctx, preVerify)
}

// mayChangeShellEnv reports whether mutating t could alter shell startup files or environment
// exports inherited by subsequent remote commands.
func mayChangeShellEnv(t Task) bool {
	isEnvPath := func(p string) bool {
		clean := path.Clean(strings.ReplaceAll(p, "\\", "/"))
		base := path.Base(clean)
		if strings.HasPrefix(base, ".bash") || strings.HasPrefix(base, ".zsh") ||
			base == ".profile" || base == ".shrc" || base == ".env" || base == "environment" {
			return true
		}
		return strings.Contains(clean, "/.config/fam/") || strings.Contains(clean, "/.ssh/") ||
			strings.HasPrefix(clean, "/etc/profile") || strings.HasPrefix(clean, "/etc/bash") ||
			strings.HasPrefix(clean, "/etc/zsh") || clean == "/etc/environment"
	}
	switch x := t.(type) {
	case *ScriptTask, *PackageTask, *SshdEnvTask, *OwnedRemoveTask:
		return true
	case *FileTask:
		return isEnvPath(x.Path)
	case *SymlinkTask:
		return isEnvPath(x.Path)
	case *BlockTask:
		return isEnvPath(x.Path)
	case *MergeTask:
		return isEnvPath(x.Path)
	}
	return false
}

// restoreBlocks checks the FAM blocks of the shell startup files again after all other tasks.
// An installer that runs later in the same apply (for example the Vite+ installer) can append
// its own lines after a block that must stay at the end of the file. FAM puts the block back,
// so that the next plan is satisfied. It returns true when a block fails. saveLast writes the
// last record of the bundles.
func restoreBlocks(ctx context.Context, env *Env, mr *machineRun, index map[Task]int, saveLast func()) bool {
	r := mr.res
	var blocks []Task
	for _, s := range mr.sects {
		for _, t := range s.Tasks {
			if _, ok := t.(*BlockTask); !ok {
				continue
			}
			if _, ok := index[t]; ok {
				blocks = append(blocks, t)
			}
		}
	}
	// The checks of the blocks run at the same time. Most blocks are still in place. FAM writes the
	// last record while they run, to save a round trip.
	saved := make(chan struct{})
	go func() { defer close(saved); saveLast() }()
	results, connErr := checkAll(ctx, env, blocks, nil)
	<-saved
	if r.Status == "error" {
		return true
	}
	if connErr != nil {
		// Change no file after a connection error. Report the first block that lost it.
		for k, t := range blocks {
			if res := results[k]; transport.IsConnError(res.err) {
				i := index[t]
				prev := r.Tasks[i].Status
				r.Tasks[i] = taskResult(t, Failed, "check failed", res.err)
				r.Counts.Move(prev, string(Failed))
				setError(r, res.err)
				return true
			}
		}
		setError(r, connErr)
		return true
	}
	// A block with a satisfied result needs nothing. Each other block checks again right before
	// FAM writes it, as before. After FAM writes one block, the results of the other blocks can be
	// old (two startup files can be one file, a link), so each next block checks again.
	wrote := false
	for k, t := range blocks {
		res := results[k]
		if !wrote && res.err == nil && res.c.Status == Satisfied {
			continue
		}
		st, detail, err, _ := applyTask(ctx, env, t, nil)
		if st == Unchanged {
			continue
		}
		wrote = true
		if st == Changed {
			detail += " (again: a later task changed the file)"
		}
		i := index[t]
		prev := r.Tasks[i].Status
		r.Tasks[i] = taskResult(t, st, detail, err)
		r.Counts.Move(prev, string(st))
		if transport.IsConnError(err) {
			setError(r, err)
		}
		if st == Failed || err != nil {
			return true
		}
	}
	return false
}

// touch tells how a task may have changed the machine.
type touch int

const (
	touchNone   touch = iota
	touchApply        // an apply, or a failure
	touchUpdate       // an update script ran
)

// applyTask runs check, apply, and check again. pre is a current, satisfied check result of
// this task; FAM uses it instead of a new check when it is not nil.
func applyTask(ctx context.Context, env *Env, t Task, pre *checked) (st Status, detail string, err error, tc touch) {
	var c Check
	if pre != nil {
		c, err = pre.c, pre.err
	} else {
		c, err = check(ctx, env, t)
	}
	if err != nil {
		if c.Status == Conflict {
			return Conflict, "", err, touchNone
		}
		// Never run apply after an error.
		return Failed, "check failed", err, touchNone
	}
	if c.Status == Satisfied {
		u, ok := t.(Updater)
		if !ok {
			return Unchanged, "", nil, touchNone
		}
		// A lost connection gives "", and the update then reports the connection error.
		before, _ := u.Before(ctx, env)
		if u.Updates() {
			env.markChanging(ctx)
		}
		up, err := u.Update(ctx, env, before)
		if err != nil {
			return Failed, "update failed", err, touchApply
		}
		if !up.Ran {
			return Unchanged, up.Detail, nil, touchNone
		}
		diff := up.Diff
		if !up.Checked {
			if c2, err := check(ctx, env, t); err != nil {
				return Failed, "check after update failed", err, touchApply
			} else if c2.Status != Satisfied {
				diff = c2.Detail
			}
		}
		if diff != "" {
			return Failed, up.Detail, fmt.Errorf("the check finds a difference after the update: %s", diff), touchApply
		}
		if up.Changed {
			return Changed, up.Detail, nil, touchUpdate
		}
		return Unchanged, up.Detail, nil, touchUpdate
	}
	env.markChanging(ctx)
	detail, err = t.Apply(ctx, env)
	var ce *CheckError
	if errors.As(err, &ce) && ce.Conflict {
		return Conflict, "", err, touchNone // Apply stopped before it wrote anything.
	}
	if err != nil {
		return Failed, c.Detail, err, touchApply
	}
	// Refresh the persistent worker before post-apply Check only for ScriptTask/PackageTask,
	// whose Apply may have updated shell startup files that their post-apply check relies on.
	switch t.(type) {
	case *ScriptTask, *PackageTask:
		if sr, ok := env.T.(transport.SessionRefresher); ok {
			if rerr := sr.RefreshSessionIfNeeded(ctx); rerr != nil {
				return Failed, "check after apply failed", rerr, touchApply
			}
		}
	}
	c2, err := check(ctx, env, t)
	if err != nil {
		return Failed, "check after apply failed", err, touchApply
	}
	if c2.Status != Satisfied {
		msg := "the check still finds a difference after apply"
		if c2.Detail != "" {
			msg += ": " + c2.Detail
		}
		return Failed, c.Detail, errors.New(msg), touchApply
	}
	switch detail {
	case "", "written", "linked", "copied", "applied", "configured", "removed", "merged", "no change":
		detail = c.Detail
	default:
		if c.Detail != "" && !strings.Contains(detail, c.Detail) {
			detail = c.Detail + ": " + detail
		}
	}
	return Changed, detail, nil, touchApply
}

// countTasks counts the tasks of the sections. withoutSkipped leaves out the skipped sections.
func countTasks(sects []Section, withoutSkipped bool) int {
	n := 0
	for _, s := range sects {
		if withoutSkipped && s.SkipReason != "" {
			continue
		}
		n += len(s.Tasks)
	}
	return n
}

// taskLabel is the name of a task in the progress lines.
func taskLabel(t Task) string {
	return t.Group() + " › " + t.Kind() + " " + t.Name()
}
