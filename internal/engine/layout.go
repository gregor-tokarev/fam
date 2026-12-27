package engine

import (
	"context"
	"fmt"
	"path"
	"strconv"
	"strings"
	"sync"

	"github.com/gregor-tokarev/fam/internal/transport"
)

// layout looks at the folders above the paths of all tasks with one script for each machine (and one
// with sudo, when tasks use it), so that
// these checks need no network wait for each task. The script goes with the other checks, before FAM
// changes anything.
type layout struct {
	index  map[layoutPath]int
	script string
	sudo   bool
	once   sync.Once
	bad    map[int]string // the path above that is not a folder
	same   map[int]bool
	err    error
}

// layoutPath is a path that a task creates. target is the target of a link, or "".
type layoutPath struct {
	path, target string
	sudo         bool
}

// layoutTask is a task that needs folders above its path.
type layoutTask interface {
	layoutPath(env *Env) (p layoutPath, ok bool)
}

func (t *SkillTask) layoutPath(env *Env) (layoutPath, bool) {
	return layoutPath{path: t.dir(env)}, true
}

func (t *SkillLinkTask) layoutPath(env *Env) (layoutPath, bool) {
	return layoutPath{path: env.Home(".claude/skills/" + t.Name_)}, true
}

func (t *ManagedFileTask) layoutPath(env *Env) (layoutPath, bool) {
	return layoutPath{path: env.Path(t.Path)}, true
}

func (t *FileTask) layoutPath(env *Env) (layoutPath, bool) {
	return layoutPath{path: env.Path(t.Path), sudo: t.sudo}, t.CheckParent
}

func (t *SymlinkTask) layoutPath(env *Env) (layoutPath, bool) {
	return layoutPath{env.Path(t.Path), env.Path(t.Target), t.sudo}, !t.Absent
}

// layoutFunctions print "<number> bad <path>" for a path above $2 that is not a folder, for example a
// file, or a link to a file or to a missing place, and "<number> same" for two paths of one folder.
const layoutFunctions = `above() {
  d=$2
  while [ -n "$d" ]; do
    if { [ -e "$d" ] || [ -L "$d" ]; } && [ ! -d "$d" ]; then printf '%s bad %s\n' "$1" "$d"; return; fi
    d=${d%/*}
  done
}
same() { if [ "$2" -ef "$3" ]; then echo "$1 same"; fi; }
`

func newLayout(env *Env, sects []Section, sudo bool) *layout {
	l := &layout{sudo: sudo, index: map[layoutPath]int{}}
	var b strings.Builder
	dirs := map[layoutPath]int{} // tasks with the same folders share one answer
	for _, s := range sects {
		if s.SkipReason != "" {
			continue
		}
		for _, t := range s.Tasks {
			lt, ok := t.(layoutTask)
			if !ok {
				continue
			}
			p, ok := lt.layoutPath(env)
			if !ok || p.sudo != sudo {
				continue
			}
			d := layoutPath{path: path.Dir(p.path)}
			if p.target != "" && path.Base(p.path) == path.Base(p.target) {
				d.target = path.Dir(p.target)
			}
			n, ok := dirs[d]
			if !ok {
				n = len(dirs)
				dirs[d] = n
				fmt.Fprintf(&b, "above %d %s\n", n, transport.Quote(d.path))
				if d.target != "" {
					fmt.Fprintf(&b, "same %d %s %s\n", n, transport.Quote(d.path), transport.Quote(d.target))
				}
			}
			l.index[p] = n
		}
	}
	if b.Len() > 0 {
		l.script = layoutFunctions + b.String() + "exit 0"
	}
	return l
}

func (l *layout) run(ctx context.Context, env *Env) {
	l.once.Do(func() {
		if l.script == "" {
			return
		}
		r, err := env.ShOK(ctx, l.script, l.sudo, "look at the folders of the tasks")
		if err != nil {
			l.err = err
			return
		}
		l.bad, l.same = map[int]string{}, map[int]bool{}
		for _, line := range strings.Split(string(r.Stdout), "\n") {
			f := strings.SplitN(line, " ", 3)
			n, err := strconv.Atoi(f[0])
			switch {
			case err != nil || len(f) < 2:
			case f[1] == "same":
				l.same[n] = true
			case f[1] == "bad" && len(f) == 3:
				l.bad[n] = f[2]
			}
		}
	})
}

// layoutProblem returns a conflict when FAM cannot create a missing path, because something above it
// is not a folder, or when a link would replace its own target, because the folder of one is a link
// to the folder of the other (for example ~/.claude to ~/.agents). The folders can change after this
// answer, so the write of a link looks again.
func (e *Env) layoutProblem(ctx context.Context, t layoutTask) error {
	p, _ := t.layoutPath(e)
	l := e.layouts[p.sudo]
	if _, ok := l.lookup(p); !ok {
		l = newLayout(e, []Section{{Tasks: []Task{t.(Task)}}}, p.sudo)
	}
	n, ok := l.lookup(p)
	if !ok {
		return nil
	}
	l.run(ctx, e)
	if l.err != nil {
		return l.err
	}
	if bad := l.bad[n]; bad != "" {
		return conflict(fmt.Sprintf("%s is not a folder and does not lead to one. FAM needs a folder there. Replace or remove it", bad))
	}
	if l.same[n] {
		return sameFolderConflict(p.path, p.target)
	}
	return nil
}

// sameFolderConflict is the error of a link that would replace its own target.
func sameFolderConflict(p, target string) error {
	return conflict(fmt.Sprintf("%s and %s are the same folder, because one is a link to the other. FAM needs %s as a link to %s. Make them two separate folders", path.Dir(p), path.Dir(target), p, target))
}

// setLayouts prepares the scripts for the tasks of a machine.
func (e *Env) setLayouts(sects []Section) {
	e.layouts = map[bool]*layout{false: newLayout(e, sects, false), true: newLayout(e, sects, true)}
}

func (l *layout) lookup(p layoutPath) (int, bool) {
	if l == nil {
		return 0, false
	}
	n, ok := l.index[p]
	return n, ok
}
