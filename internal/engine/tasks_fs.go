package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/gregor-tokarev/fam/internal/transport"
)

func sha(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func parseMode(s string, def os.FileMode) os.FileMode {
	if s == "" {
		return def
	}
	n, err := strconv.ParseUint(s, 8, 32)
	if err != nil {
		return def
	}
	return os.FileMode(n)
}

// FileTask is a file with a fixed content.
type FileTask struct {
	base
	Path    string
	Content []byte
	Mode    os.FileMode
	Absent  bool
	// Label replaces the path in output.
	Label string
	// Secret hides the content from output.
	Secret bool
	// CheckParent makes a parent that is not a folder a conflict in the plan.
	CheckParent bool
	units       []Unit
	// wrote is true when the last check that found a difference found another content.
	wrote bool
	// wantSHA is the content that a removal with orphan expects.
	wantSHA string
}

// Kind implements Task.
func (t *FileTask) Kind() string { return "file" }

// Name implements Task.
func (t *FileTask) Name() string {
	if t.Label != "" {
		return t.Label
	}
	return t.Path
}

// Restarts implements Restarter.
func (t *FileTask) Restarts() []Unit { return t.units }

func (t *FileTask) specReqs(env *Env) []transport.SpecReq {
	return []transport.SpecReq{env.specStat(t.sudo, env.Path(t.Path), t.want())}
}

func (t *FileTask) want() string {
	if t.Absent {
		return removed
	}
	return sha(t.Content)
}

// Check implements Task.
func (t *FileTask) Check(ctx context.Context, env *Env) (Check, error) {
	p := env.Path(t.Path)
	fi, err := env.stat(ctx, p, t.sudo, t.want())
	if err != nil {
		return Check{}, err
	}
	if t.Absent {
		switch {
		case !fi.Exists:
			return Check{Status: Satisfied}, nil
		case t.orphan != nil && (fi.Type != "file" || fi.SHA256 != t.wantSHA):
			return t.orphan.leave("it is not the file that FAM wrote"), nil
		case fi.Type == "file" || fi.Type == "link":
			return Check{Status: Change, Detail: "remove", Diff: env.statDiff(p, fi, nil)}, nil
		default:
			return Check{}, fmt.Errorf("%s is a %s, not a file. FAM does not remove it", p, fi.Type)
		}
	}
	switch {
	case !fi.Exists:
		if t.CheckParent {
			if err := env.parentProblem(ctx, p, t.sudo); err != nil {
				return Check{}, err
			}
		}
		t.wrote = true
		return Check{
			Status: Change,
			Detail: "create",
			Plan:   writePrimPlan(p, t.Content, t.Mode, t.sudo, t.Secret, true, "", "file"),
			Diff:   env.statDiff(p, fi, t.Content),
		}, nil
	case fi.Type != "file":
		return Check{}, fmt.Errorf("%s is a %s, not a regular file", p, fi.Type)
	}
	var diffs []string
	if fi.SHA256 != sha(t.Content) {
		diffs = append(diffs, "content differs")
	}
	if fi.Mode.Perm() != t.Mode.Perm() {
		diffs = append(diffs, fmt.Sprintf("mode %04o -> %04o", fi.Mode.Perm(), t.Mode.Perm()))
	}
	if len(diffs) == 0 {
		return Check{Status: Satisfied}, nil
	}
	t.wrote = fi.SHA256 != sha(t.Content)
	plan := writePrimPlan(p, t.Content, t.Mode, t.sudo, t.Secret, false, fi.SHA256, "file")
	plan.ifMode(fi)
	return Check{Status: Change, Detail: strings.Join(diffs, ", "), Plan: plan, Diff: env.statDiff(p, fi, t.Content)}, nil
}

// Apply implements Task.
func (t *FileTask) Apply(ctx context.Context, env *Env) (string, error) {
	p := env.Path(t.Path)
	if t.Absent {
		_, err := env.ShOK(ctx, "rm -f -- "+transport.Quote(p), t.sudo, "remove "+p)
		return "removed", sudoHint(err, t.sudo, "file")
	}
	if err := env.T.WriteFile(ctx, p, t.Content, t.Mode, t.sudo); err != nil {
		return "", sudoHint(err, t.sudo, "file")
	}
	return "written", nil
}

// SymlinkTask is a symbolic link.
type SymlinkTask struct {
	base
	Path   string
	Target string
	Absent bool
	// Backup saves a regular file at Path next to it before FAM replaces it with the link.
	Backup bool
	units  []Unit
}

// Kind implements Task.
func (t *SymlinkTask) Kind() string { return "symlink" }

// Name implements Task.
func (t *SymlinkTask) Name() string { return t.Path + " -> " + t.Target }

// Restarts implements Restarter.
func (t *SymlinkTask) Restarts() []Unit { return t.units }

func (t *SymlinkTask) specReqs(env *Env) []transport.SpecReq {
	return []transport.SpecReq{specStat(t.sudo, env.Path(t.Path))}
}

// Check implements Task.
func (t *SymlinkTask) Check(ctx context.Context, env *Env) (Check, error) {
	p, target := env.Path(t.Path), env.Path(t.Target)
	fi, err := env.T.Stat(ctx, p, t.sudo)
	if err != nil {
		return Check{}, err
	}
	if t.Absent {
		switch {
		case !fi.Exists:
			return Check{Status: Satisfied}, nil
		case t.orphan != nil && (fi.Type != "link" || fi.Target != target):
			return t.orphan.leave("it is not the link that FAM made"), nil
		case fi.Type == "link":
			return Check{Status: Change, Detail: "remove link"}, nil
		default:
			return Check{}, fmt.Errorf("%s is a %s, not a link. FAM does not remove it", p, fi.Type)
		}
	}
	if fi.Type == "link" && fi.Target == target {
		return Check{Status: Satisfied}, nil
	}
	if err := t.linkProblem(ctx, env, p, target); err != nil {
		return Check{}, err
	}
	switch {
	case !fi.Exists:
		return Check{
			Status: Change,
			Detail: "create link",
			Plan: &PrimPlan{
				Op:         transport.PrimOp{Op: "symlink", Label: "link " + p, Path: p, Target: target, Sudo: t.sudo, IfMissing: true},
				TargetPath: p,
				WantTarget: target,
				SudoKind:   "symlink",
			},
		}, nil
	case fi.Type == "link":
		oldTarget := fi.Target
		return Check{
			Status: Change,
			Detail: "link points to " + fi.Target,
			Plan: &PrimPlan{
				Op:         transport.PrimOp{Op: "symlink", Label: "link " + p, Path: p, Target: target, Sudo: t.sudo, IfLinkTarget: &oldTarget},
				TargetPath: p,
				WantTarget: target,
				SudoKind:   "symlink",
			},
		}, nil
	case fi.Type == "file" && t.Backup:
		return Check{Status: Change, Detail: "replace the file with a link (FAM saves a copy)"}, nil
	default:
		return Check{}, fmt.Errorf("%s is a %s, not a link. FAM does not replace it", p, fi.Type)
	}
}

// Apply implements Task.
func (t *SymlinkTask) Apply(ctx context.Context, env *Env) (string, error) {
	p, target := env.Path(t.Path), env.Path(t.Target)
	qp := transport.Quote(p)
	if t.Absent {
		_, err := env.ShOK(ctx, fmt.Sprintf("[ -L %[1]s ] && rm -f -- %[1]s || true", qp), t.sudo, "remove link "+p)
		return "removed", sudoHint(err, t.sudo, "symlink")
	}
	script := fmt.Sprintf(`set -e
p=%[1]s
mkdir -p -- "$(dirname -- "$p")"
if [ -f "$p" ] && [ ! -L "$p" ]; then
  if [ %[3]s = yes ]; then %[4]s; cp -p -- "$p" "$b"; else echo "$p is a file" >&2; exit 1; fi
fi
if [ -L "$p" ] || [ -f "$p" ]; then rm -f -- "$p"; fi
ln -s -- %[2]s "$p"`, qp, transport.Quote(target), yesNo(t.Backup), backupName)
	_, err := env.ShOK(ctx, script, t.sudo, "link "+p)
	return "linked", sudoHint(err, t.sudo, "symlink")
}

// backupName sets b to a new name for a copy of $p. It never names an existing copy.
const backupName = `b="$p.fam-backup-$(date +%Y%m%d%H%M%S)"; while [ -e "$b" ] || [ -L "$b" ]; do b="$b-1"; done`

// linkProblem returns a conflict when the link would replace its own target, because the folder of
// one is a link to the folder of the other (for example ~/.claude to ~/.agents).
func (t *SymlinkTask) linkProblem(ctx context.Context, env *Env, p, target string) error {
	if err := env.parentProblem(ctx, p, t.sudo); err != nil {
		return sudoHint(err, t.sudo, "symlink")
	}
	if path.Base(p) != path.Base(target) {
		return nil
	}
	dir, want := path.Dir(p), path.Dir(target)
	r, err := env.ShOK(ctx, fmt.Sprintf(`if [ %s -ef %s ]; then echo same; fi`, transport.Quote(dir), transport.Quote(want)), t.sudo, "compare "+p)
	if err != nil {
		return sudoHint(err, t.sudo, "symlink")
	}
	if r.Out() == "same" {
		return conflict(fmt.Sprintf("%s and %s are the same folder, because one is a link to the other. FAM needs %s as a link to %s. Make them two separate folders", dir, want, p, target))
	}
	return nil
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}
