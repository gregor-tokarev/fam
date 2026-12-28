package engine

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/user"
	"path"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/gregor-tokarev/fam/internal/config"
	"github.com/gregor-tokarev/fam/internal/facts"
	"github.com/gregor-tokarev/fam/internal/infisical"
	"github.com/gregor-tokarev/fam/internal/output"
	"github.com/gregor-tokarev/fam/internal/schema"
	"github.com/gregor-tokarev/fam/internal/secrets"
)

// Problem is a static project diagnostic. Pkl holds the original evaluator diagnostic.
type Problem struct {
	Severity string `json:"severity"`
	File     string `json:"file,omitempty"`
	Line     int    `json:"line,omitempty"`
	Message  string `json:"message"`
	Pkl      string `json:"pkl,omitempty"`
}
type CheckResult struct {
	OK       bool             `json:"ok"`
	Problems []Problem        `json:"problems"`
	Errors   int              `json:"errors"`
	Warnings int              `json:"warnings"`
	Machines []config.Machine `json:"machines"`
}

var pklPosition = regexp.MustCompile(`(?m)^[ \t]*(\d+) \|[^\n]*\n[^\n]*\nat [^\n]*\((file:[^\n)]+)\)`)

// CheckProject validates local inputs. It runs no task, shell command, SSH, download, or write.
// Representative facts cover Linux and macOS branches. Remote facts remain a plan concern.
func CheckProject(ctx context.Context, project *Project) (result CheckResult) {
	result.Problems = []Problem{}
	result.Machines = []config.Machine{}
	seen := map[string]bool{}
	home, _ := os.UserHomeDir()
	known := output.Known{Paths: []string{home, project.Base}}
	redactor := output.NewRedactor(nil, known)
	addProblem := func(p Problem) {
		key := fmt.Sprintf("%s:%s:%d:%s", p.Severity, p.File, p.Line, p.Message)
		if seen[key] {
			return
		}
		seen[key] = true
		result.Problems = append(result.Problems, p)
		if p.Severity == "error" {
			result.Errors++
		} else {
			result.Warnings++
		}
	}
	add := func(severity, file string, err error) {
		if err == nil {
			return
		}
		p := Problem{Severity: severity, File: file, Message: redactor.String(err.Error())}
		var ee *config.EvalError
		if errors.As(err, &ee) {
			p.File = ee.Path
			p.Pkl = redactor.String(ee.Err.Error())
			if m := pklPosition.FindStringSubmatch(ee.Err.Error()); len(m) > 0 {
				p.File = m[2]
				if u, e := url.Parse(p.File); e == nil && u.Scheme == "file" {
					p.File = u.Path
				}
				p.File = redactor.Detail(p.File)
				p.Line, _ = strconv.Atoi(m[1])
			}
			// Keep the complete Pkl diagnostic separately and preserve its message in text output.
			msg := strings.TrimSpace(p.Pkl)
			msg = strings.TrimPrefix(msg, "–– Pkl Error ––")
			if i := strings.Index(msg, "\n\n"); i >= 0 {
				msg = msg[:i]
			}
			p.Message = strings.Join(strings.Fields(msg), " ")
			if h := ee.Hint(); h != "" {
				p.Message = strings.TrimSuffix(p.Message, ".") + ". " + h
			}
		}
		addProblem(p)
	}
	defer func() { result.OK = result.Errors == 0 }()
	pkg, err := schema.Current()
	if err != nil {
		add("error", "", err)
		return
	}
	pin, err := schema.ProjectPin(project.Base)
	if err != nil {
		add("warning", project.Base+"/PklProject", err)
	} else if pin != pkg.Version {
		add("warning", project.Base+"/PklProject", fmt.Errorf("project pins FAM %s, this binary is %s. Run `fam migrate`", pin, pkg.Version))
	}
	if err := schema.Check(project.Base, pkg); err != nil {
		add("warning", project.Base+"/PklProject.deps.json", err)
	}
	ev, err := config.NewReadOnlyEvaluator(ctx, project.Base, project.ConfigPath)
	if err != nil {
		add("error", project.ConfigPath, err)
		return
	}
	defer ev.Close()
	f := facts.Reference()
	machines, sec, err := ev.Init(ctx, f.Properties())
	if err != nil {
		// Fall back to separate reads so a broken secrets block still reports machines.
		var merr error
		machines, merr = ev.MachineList(ctx, f.Properties())
		if merr != nil {
			add("error", project.ConfigPath, merr)
			return
		}
		sec, err = ev.Secrets(ctx, f.Properties())
	}
	result.Machines = machines
	add("error", "", checkProject(project))
	var list []secrets.Secret
	secretsOK := err == nil
	secretsUnknown := false
	if err != nil {
		add("error", project.ConfigPath, err)
	} else if sec != nil {
		// Check never calls Infisical: it uses the cache of the last plan or apply. It never runs
		// the secrets command either.
		src, err := loadSecrets(ctx, sec, project.Base, false, true)
		redactor = output.NewRedactor(src.values(), known)
		list = src.List
		secretsOK = err == nil
		switch {
		case errors.Is(err, infisical.ErrNoCache):
			add("warning", project.ConfigPath, fmt.Errorf("%v. Check does not call Infisical, so it does not compare the required secret names. Run `fam plan` once", err))
		case errors.Is(err, errCommandOffline):
			secretsUnknown = true
		case err != nil:
			add("error", sourceFile(sec, project.ConfigPath), err)
		}
	}
	if len(machines) == 0 {
		add("error", project.ConfigPath, fmt.Errorf("the config has no machines"))
		machines = []config.Machine{{Name: "check", Cockpit: true}}
	}
	type evalJob struct {
		m      config.Machine
		osName string
	}
	var jobs []evalJob
	for _, m := range machines {
		for _, osName := range []string{"linux", "darwin"} {
			jobs = append(jobs, evalJob{m: m, osName: osName})
		}
	}
	type evalOut struct {
		errs    []error
		warns   []string
		bundles []shown
		// needsSecrets is true when a bundle needs a secret and check does not know the names.
		needsSecrets bool
	}
	outs := make([]evalOut, len(jobs))
	var wg sync.WaitGroup
	for idx, job := range jobs {
		idx, job := idx, job
		wg.Add(1)
		go func() {
			defer wg.Done()
			var errs []error
			jf := facts.Reference()
			jf.Machine = job.m.Name
			jf.Cockpit = job.m.Cockpit
			jf.Tags = job.m.Tags
			if job.osName == "darwin" {
				jf.OS = "darwin"
				jf.Distro = "macos"
				jf.DistroVersion = "15"
				jf.Arch = "arm64"
				jf.Libc = ""
				jf.Init = "launchd"
				jf.Home = "/Users/fam"
				jf.Shell = "/bin/zsh"
			}
			cfg, err := ev.Eval(ctx, jf.Properties())
			if err != nil {
				outs[idx].errs = []error{err}
				return
			}
			if problems := config.ValidationErrors(cfg); len(problems) > 0 {
				outs[idx].errs = problems
				return
			}
			spec, err := config.Resolve(cfg, job.m.Name)
			if err != nil {
				outs[idx].errs = []error{err}
				return
			}
			for _, u := range spec.Bundles {
				outs[idx].bundles = append(outs[idx].bundles, shown{"a bundle name", u.Bundle.Name})
			}
			if secretsOK {
				missing := missingSecrets(spec, list)
				if sec == nil {
					// The project has no secrets yet, for example after `fam import`: the tools can
					// have their own login on the machine.
					outs[idx].warns, missing = missing, nil
				}
				for _, message := range missing {
					errs = append(errs, errors.New(message))
				}
			}
			outs[idx].needsSecrets = secretsUnknown && len(missingSecrets(spec, nil)) > 0
			env := &Env{Facts: jf, Machine: job.m, Project: project, Secrets: list}
			if _, _, err := buildSections(ctx, env, spec, true); err != nil {
				errs = append(errs, err)
			}
			outs[idx].errs = errs
		}()
	}
	wg.Wait()
	text := shownPaths(project, home, "")
	if u, err := user.Current(); err == nil {
		text = append(text, shown{"a user name", u.Username})
	}
	for _, m := range result.Machines {
		var f *facts.Facts
		if m.IsCockpit() {
			// Only the facts that need no command.
			f = &facts.Facts{Home: home, OS: runtime.GOOS, Arch: runtime.GOARCH, Shell: os.Getenv("SHELL")}
			f.Hostname, _ = os.Hostname()
		}
		text = append(text, shownFacts(m, f)...)
	}
	for _, o := range outs {
		text = append(text, o.bundles...)
	}
	for _, message := range shownSecrets(list, redactor, text) {
		addProblem(Problem{Severity: "warning", File: project.ConfigPath, Message: message})
	}
	for _, o := range outs {
		if o.needsSecrets {
			add("warning", project.ConfigPath, fmt.Errorf("%w, so it does not compare the required secret names. `fam plan` compares them", errCommandOffline))
		}
		for _, message := range o.warns {
			add("warning", project.ConfigPath, errors.New(message))
		}
		for _, err := range o.errs {
			add("error", project.ConfigPath, err)
		}
	}
	return
}

// missingSecrets supplies the same names-only diagnostics to check, plan, and apply.
func missingSecrets(spec *config.Spec, list []secrets.Secret) []string {
	supplied := map[string]bool{}
	for _, secret := range list {
		supplied[secret.Name] = true
	}
	var messages []string
	for _, u := range spec.Bundles {
		if u.State != "present" || u.Skipped() {
			continue
		}
		seen := map[string]bool{}
		for _, name := range u.Bundle.RequiredSecrets {
			if !supplied[name] && !seen[name] {
				messages = append(messages, fmt.Sprintf("bundle %s needs secret %s, but the config secrets do not supply it", u.Bundle.Name, name))
				seen[name] = true
			}
		}
	}
	return messages
}

// shown is text that FAM shows as it is, also when it contains a secret. kind names the field.
type shown struct{ kind, text string }

// shownFacts are the facts of a machine that FAM shows. f can be nil.
func shownFacts(m config.Machine, f *facts.Facts) []shown {
	out := []shown{{"a machine name", m.Name}}
	if !m.IsCockpit() {
		out = append(out, shown{"an SSH target", m.Target()}, shown{"a user name", m.User})
	}
	for _, t := range m.Tags {
		out = append(out, shown{"a tag", t})
	}
	if f != nil {
		out = append(out, shown{"a user name", f.User}, shown{"a hostname", f.Hostname}, shown{"a shell", f.Shell})
		for _, t := range []string{f.OS, f.Distro, f.DistroVersion, f.Arch, f.Libc, f.Init} {
			out = append(out, shown{"a system fact", t})
		}
		if f.CPUs > 0 {
			out = append(out, shown{"a system fact", strconv.Itoa(f.CPUs)})
		}
		out = append(out, shownPath("a home directory", f.Home)...)
	}
	return out
}

// shownPaths are the paths on this computer that FAM shows. logDir can be "". The file name of the
// run log is not in them: its date, time, and process ID match many short values by chance.
func shownPaths(p *Project, home, logDir string) []shown {
	return slices.Concat(shownPath("a home directory", home), shownPath("the project path", p.Base),
		shownPath("the project path", p.ConfigPath), shownPath("the run log path", logDir))
}

// shownPath is a path as it is written, for example in the facts, and in the clean form that
// task details and labels have.
func shownPath(kind, p string) []shown {
	if p == "" {
		return nil
	}
	return []shown{{kind, p}, {kind, path.Clean(p)}}
}

// shownSecrets warns about each secret with a value in text that FAM shows. The warning gives
// the name of the secret and the kind of the text, never the value. A name can contain the value
// of another secret, so FAM hides the values in it. A value that is exactly a user name gives no
// warning: it is a login name, for example of a web service, and not a leak.
func shownSecrets(list []secrets.Secret, rd *output.Redactor, text []shown) []string {
	var messages []string
	for _, s := range list {
		v := strings.TrimSpace(s.Value)
		if v == "" || slices.Contains(text, shown{"a user name", v}) {
			continue
		}
		var kinds []string
		for _, t := range text {
			if strings.Contains(t.text, v) && !slices.Contains(kinds, t.kind) {
				kinds = append(kinds, t.kind)
			}
		}
		if len(kinds) > 0 {
			messages = append(messages, fmt.Sprintf("the value of secret %s is in text that FAM shows as it is: %s. "+
				"FAM hides the value in script output and errors, but not there. If the value is not a secret, move it to the `env` of a bundle. "+
				"If it is a secret, change it and keep it out of that text", rd.String(s.Name), strings.Join(kinds, ", ")))
		}
	}
	return messages
}
