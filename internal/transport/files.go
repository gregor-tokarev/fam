package transport

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// FileInfo describes a path on a machine.
type FileInfo struct {
	Exists bool
	// Type is "file", "dir", "link", or "other".
	Type string
	// Mode is the permission bits, for example 0o644.
	Mode os.FileMode
	// SHA256 is the content digest of a regular file.
	SHA256 string
	// Target is the target of a symbolic link.
	Target string
	// Size and Data are the content of a regular file. Only StatContent sets them, and only for a
	// file with another digest than it wants. Data stays nil when Size is more than MaxContent.
	Size int64
	Data []byte

	// Only ReadFileInfo sets the fields below. For a link, Mode is then the mode of Real.

	// Leads is what a link leads to, after all links: "file", "unreadable" (a file), "dir", "other",
	// "missing", or "loop".
	Leads string
	// Real is the file at the end of the links, without links in its path.
	Real string
	// Blocked tells why FAM cannot write Real with the same mode and owner: "file" (no write
	// access), "dir" (no write access to its folder), or "owner" (of another user or group).
	Blocked string
	// Outside is true when Real is not in ReadOpts.Home.
	Outside bool
	// Peer is the first of ReadOpts.Peers that leads to the same file, or is the same path.
	Peer string
}

// MaxContent is the size of the largest file that StatContent reads.
const MaxContent = 256 * 1024

// files implements the file operations with shell commands, so SSH and local behave the same.
type files struct {
	run func(ctx context.Context, c Cmd) (Result, error)
	os  string
}

// SetOS selects OS-specific commands. FAM calls it after fact collection.
func (f *files) SetOS(goos string) { f.os = goos }

func (f *files) modeCmd(p string) string {
	return f.statCmd("%a", "%Lp", p)
}

func (f *files) statCmd(gnu, bsd, p string) string {
	if f.os == "darwin" {
		return "stat -f " + Quote(bsd) + " " + p
	}
	return "stat -c " + Quote(gnu) + " " + p
}

// SHA256Cmd returns the command that prints the SHA-256 of stdin.
func (f *files) SHA256Cmd() string {
	if f.os == "darwin" {
		return "shasum -a 256"
	}
	return "sha256sum"
}

// ReadFile reads a regular file. exists is false when the path does not exist.
func (f *files) ReadFile(ctx context.Context, path string, sudo bool) (data []byte, exists bool, err error) {
	q := Quote(path)
	script := fmt.Sprintf(`if [ -f %[1]s ]; then exec cat -- %[1]s; elif [ -e %[1]s ] || [ -L %[1]s ]; then exit 4; fi
d=$(dirname -- %[1]s)
while [ ! -e "$d" ] && [ "$d" != / ]; do d=$(dirname -- "$d"); done
if [ -d "$d" ] && [ ! -x "$d" ]; then echo "cannot look into $d: permission denied" >&2; exit 5; fi
exit 3`, q)
	r, err := f.run(ctx, Cmd{Script: script, Sudo: sudo, Label: "read " + path, Secret: true})
	if err != nil {
		return nil, false, err
	}
	switch r.Code {
	case 0:
		return r.Stdout, true, nil
	case 3:
		return nil, false, nil
	case 4:
		return nil, true, fmt.Errorf("%s exists and is not a regular file", path)
	default:
		return nil, false, fmt.Errorf("read %s: exit code %d: %s", path, r.Code, r.Err())
	}
}

// ReadOpts are paths that ReadFileInfo compares with the file, after it follows all links.
type ReadOpts struct {
	// Home sets FileInfo.Outside. "" compares nothing.
	Home string
	// Peers sets FileInfo.Peer.
	Peers []string
}

// linkFunctions follow links in a POSIX shell: `readlink -f` is not on each macOS version.
// real sets f to the file at the end of the links of $1, without links in its path. Its exit code
// is 2 for a loop, and 1 for a folder that does not exist or that FAM cannot see.
const linkFunctions = `real() {
  f=$1; n=0
  while [ -L "$f" ]; do
    n=$((n+1)); [ $n -le 40 ] || return 2
    l=$(readlink -- "$f") || return 1
    case $l in /*) f=$l ;; *) f=$(dirname -- "$f")/$l ;; esac
  done
  d=$(cd -P -- "$(dirname -- "$f")" 2>/dev/null && pwd -P) || return 1
  f=${d%/}/$(basename -- "$f")
}
`

// ReadFileInfo reads a regular file and its FileInfo in a single command. For a link that leads to
// something else, data is nil and FileInfo.Leads tells what it is.
func (f *files) ReadFileInfo(ctx context.Context, path string, sudo bool, opts ReadOpts) (data []byte, info FileInfo, err error) {
	var peers strings.Builder
	for i, q := range opts.Peers {
		fmt.Fprintf(&peers, "peer %d %s\n", i, Quote(q))
	}
	script := linkFunctions + fmt.Sprintf(`p=%[1]s; h=%[2]s
peer() {
  # Two names of one file are not enough: a hard link becomes a separate file when FAM writes it.
  if [ -z "$same" ] && [ "$2" -ef "$p" ] && real "$2" && [ "$f" = "$r" ]; then same=$1; echo "peer=$1"; fi
}
meta() {
  m=$(%[3]s) || exit 5
  printf 'mode=%%s\n' "$m"
  same=
  %[5]s
  echo data=
  exec cat -- "$p"
}
if [ -L "$p" ]; then
  echo type=link
  printf 'target=%%s\n' "$(readlink -- "$p")"
  c=0; real "$p" || c=$?
  if [ $c = 2 ]; then echo leads=loop; exit 0; fi
  if [ $c != 0 ] || [ ! -e "$p" ]; then echo leads=missing; exit 0; fi
  if [ -d "$p" ]; then echo leads=dir; exit 0; fi
  if [ ! -f "$p" ]; then echo leads=other; exit 0; fi
  if [ ! -r "$p" ]; then echo leads=unreadable; exit 0; fi
  r=$f
  echo leads=file
  printf 'real=%%s\n' "$r"
  if [ -n "$h" ]; then
    h=$(cd -P -- "$h" && pwd -P) || exit 5
    case $r in "${h%%/}"/*) ;; *) echo outside=yes ;; esac
  fi
  u=$(id -u)
  o=$(%[4]s) || exit 5
  if [ ! -w "$r" ]; then echo blocked=file
  elif [ ! -w "$d" ] || [ ! -x "$d" ]; then echo blocked=dir
  elif [ "$u" != 0 ]; then
    if [ "${o%%%% *}" != "$u" ]; then echo blocked=owner
    else case " $(id -G) " in *" ${o#* } "*) ;; *) echo blocked=owner ;; esac
    fi
  fi
  meta
elif [ -f "$p" ]; then
  echo type=file
  %[6]s
  meta
elif [ -e "$p" ]; then
  exit 4
fi
d=$(dirname -- "$p")
while [ ! -e "$d" ] && [ "$d" != / ]; do d=$(dirname -- "$d"); done
if [ -d "$d" ] && [ ! -x "$d" ]; then echo "cannot look into $d: permission denied" >&2; exit 5; fi
exit 3`, Quote(path), Quote(opts.Home), f.statCmd("%a", "%Lp", `"$r"`), f.statCmd("%u %g", "%u %g", `"$r"`),
		strings.ReplaceAll(strings.TrimSpace(peers.String()+":"), "\n", "\n  "),
		map[bool]string{true: `real "$p" || exit 5; r=$f`, false: "r=$p"}[len(opts.Peers) > 0])
	r, err := f.run(ctx, Cmd{Script: script, Sudo: sudo, Label: "read " + path, Secret: true})
	if err != nil {
		return nil, FileInfo{}, err
	}
	switch r.Code {
	case 0:
		return parseFileInfo(path, r.Stdout, opts)
	case 3:
		return nil, FileInfo{}, nil
	case 4:
		return nil, FileInfo{Exists: true}, notRegular(path)
	default:
		return nil, FileInfo{}, fmt.Errorf("read %s: exit code %d: %s", path, r.Code, r.Err())
	}
}

func parseFileInfo(path string, out []byte, opts ReadOpts) (data []byte, fi FileInfo, err error) {
	fi.Exists = true
	for {
		line, rest, _ := bytes.Cut(out, []byte("\n"))
		k, v, ok := strings.Cut(string(line), "=")
		if !ok {
			break
		}
		out = rest
		switch k {
		case "type":
			fi.Type = v
		case "target":
			fi.Target = v
		case "leads":
			fi.Leads = v
		case "real":
			fi.Real = v
		case "blocked":
			fi.Blocked = v
		case "outside":
			fi.Outside = true
		case "mode":
			if n, err := strconv.ParseUint(strings.TrimSpace(v), 8, 32); err == nil {
				fi.Mode = os.FileMode(n)
			}
		case "peer":
			if n, err := strconv.Atoi(v); err == nil && n >= 0 && n < len(opts.Peers) {
				fi.Peer = opts.Peers[n]
			}
		case "data":
			return append([]byte{}, out...), fi, nil
		}
	}
	if fi.Type != "link" || fi.Leads == "" || fi.Leads == "file" {
		return nil, FileInfo{}, fmt.Errorf("read %s: malformed metadata", path)
	}
	return nil, fi, nil
}

func notRegular(path string) error {
	return fmt.Errorf("%s exists and is not a regular file", path)
}

// regular makes ReadFile fail for a link that does not lead to a regular file.
func regular(path string, fi FileInfo, err error) error {
	if err == nil && fi.Leads != "" && fi.Leads != "file" {
		return notRegular(path)
	}
	return err
}

// WriteLinked writes data to the file that the link path leads to. fi is the result of
// ReadFileInfo. The link stays, and the file keeps its mode and owner. Like WriteFile, it writes a
// temporary file in the same directory, then renames it. After an error, nothing changed.
func (f *files) WriteLinked(ctx context.Context, path string, fi FileInfo, data []byte, sudo bool) error {
	script := func(source string) string {
		return fmt.Sprintf(`set -e
s=%[4]s; t=
trap '[ -z "$t$s" ] || rm -f -- ${t:+"$t"} ${s:+"$s"}' EXIT
p=%[1]s; f=%[2]s
if [ ! -L "$p" ] || [ ! -f "$f" ] || [ -L "$f" ] || [ ! "$p" -ef "$f" ]; then
  echo "the link leads to another file now. FAM changed nothing" >&2; exit 1
fi
t=$(mktemp "$(dirname -- "$f")/.fam-tmp.XXXXXX")
cp -p -- "$f" "$t"
cat ${s:+-- "$s"} > "$t"
if [ "$(%[3]s "$t")" != "$(%[3]s "$f")" ]; then
  echo "FAM cannot keep the mode and the owner of $f. FAM changed nothing" >&2; exit 1
fi
mv -f -- "$t" "$f"
t=`, Quote(path), Quote(fi.Real), strings.TrimSpace(f.statCmd("%a %u %g", "%Lp %u %g", "")), source)
	}
	label := "write " + path + " (" + fi.Real + ")"
	if !sudo {
		r, err := f.run(ctx, Cmd{Script: script(""), Stdin: data, Label: label})
		if err == nil && r.Code != 0 {
			err = fmt.Errorf("write %s: exit code %d: %s", path, r.Code, r.Err())
		}
		return err
	}
	return f.withStage(ctx, path, data, func(stage string) (Result, error) {
		return f.run(ctx, Cmd{Script: script(Quote(stage)), Sudo: true, Label: label})
	})
}

// WriteFile writes data to path atomically: a temporary file in the same directory, then a rename.
// It creates the parent directories.
func (f *files) WriteFile(ctx context.Context, path string, data []byte, mode os.FileMode, sudo bool) error {
	q := Quote(path)
	m := fmt.Sprintf("%04o", mode.Perm())
	if !sudo {
		script := fmt.Sprintf(`set -e
p=%[1]s
d=$(dirname -- "$p")
mkdir -p -- "$d"
t=$(mktemp "$d/.fam-tmp.XXXXXX")
trap 'rm -f -- "$t"' EXIT
cat > "$t"
chmod %[2]s "$t"
mv -f -- "$t" "$p"
trap - EXIT`, q, m)
		r, err := f.run(ctx, Cmd{Script: script, Stdin: data, Label: "write " + path})
		if err != nil {
			return err
		}
		if r.Code != 0 {
			return fmt.Errorf("write %s: exit code %d: %s", path, r.Code, r.Err())
		}
		return nil
	}
	return f.withStage(ctx, path, data, func(stage string) (Result, error) {
		return f.run(ctx, Cmd{Sudo: true, Label: "write " + path, Script: fmt.Sprintf(`set -e
s=%[3]s
trap 'rm -f -- "$s"' EXIT
p=%[1]s
d=$(dirname -- "$p")
mkdir -p -- "$d"
t=$(mktemp "$d/.fam-tmp.XXXXXX")
cat -- "$s" > "$t"
chmod %[2]s "$t"
mv -f -- "$t" "$p"`, q, m, Quote(stage))})
	})
}

// withStage writes data to a temporary file as the user, because sudo cannot read stdin. write then
// runs with sudo and removes that file.
func (f *files) withStage(ctx context.Context, path string, data []byte, write func(stage string) (Result, error)) error {
	r, err := f.run(ctx, Cmd{Script: `set -e; t=$(mktemp "${TMPDIR:-/tmp}/fam-stage.XXXXXX"); cat > "$t"; echo "$t"`, Stdin: data, Label: "stage " + path})
	if err != nil {
		return err
	}
	if r.Code != 0 {
		return fmt.Errorf("stage %s: exit code %d: %s", path, r.Code, r.Err())
	}
	stage := r.Out()
	r, err = write(stage)
	if err != nil {
		return err
	}
	if r.Code != 0 {
		_, _ = f.run(ctx, Cmd{Script: "rm -f -- " + Quote(stage)})
		return fmt.Errorf("write %s with sudo: exit code %d: %s", path, r.Code, r.Err())
	}
	return nil
}

// Stat returns information about path. It does not follow a symbolic link.
func (f *files) Stat(ctx context.Context, path string, sudo bool) (FileInfo, error) {
	return f.stat(ctx, path, sudo, "")
}

// StatContent is Stat, and in the same command it reads a regular file whose digest is not want.
func (f *files) StatContent(ctx context.Context, path string, sudo bool, want string) (FileInfo, error) {
	return f.stat(ctx, path, sudo, want)
}

func (f *files) stat(ctx context.Context, path string, sudo bool, want string) (FileInfo, error) {
	q := Quote(path)
	content := ""
	if want != "" {
		content = fmt.Sprintf(`
  if [ "${h%%%% *}" != %[1]s ]; then
    s=$(($(wc -c < "$p"))) || exit 5; echo "size=$s"
    if [ "$s" -le %[2]d ]; then echo content=; exec cat -- "$p"; fi
  fi`, Quote(want), MaxContent)
	}
	script := fmt.Sprintf(`p=%[1]s
if [ -L "$p" ]; then echo type=link; printf 'target=%%s\n' "$(readlink -- "$p")"
elif [ -d "$p" ]; then echo type=dir; m=$(%[2]s) || exit 5; echo "mode=$m"
elif [ -f "$p" ]; then echo type=file; m=$(%[2]s) || exit 5; echo "mode=$m"; h=$(%[3]s < "$p") || exit 5; echo "sha256=${h%%%% *}"%[4]s
elif [ -e "$p" ]; then echo type=other
else
  # A path that does not exist, or a path that FAM cannot see: a folder on the way is not searchable.
  d=$(dirname -- "$p")
  while [ ! -e "$d" ] && [ "$d" != / ]; do d=$(dirname -- "$d"); done
  if [ -d "$d" ] && [ ! -x "$d" ]; then echo "cannot look into $d: permission denied" >&2; exit 5; fi
  echo type=none
fi`, q, f.modeCmd(`"$p"`), f.SHA256Cmd(), content)
	r, err := f.run(ctx, Cmd{Script: script, Sudo: sudo, Label: "stat " + path, Secret: want != ""})
	if err != nil {
		return FileInfo{}, err
	}
	if r.Code != 0 {
		return FileInfo{}, fmt.Errorf("stat %s: exit code %d: %s", path, r.Code, r.Err())
	}
	var fi FileInfo
	head := r.Stdout
	if want != "" && bytes.HasPrefix(head, []byte("type=file\n")) {
		var data []byte
		var ok bool
		if head, data, ok = bytes.Cut(head, []byte("\ncontent=\n")); ok {
			fi.Data = append([]byte{}, data...)
		}
	}
	for _, line := range strings.Split(string(head), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		switch k {
		case "type":
			fi.Type = v
		case "target":
			fi.Target = v
		case "sha256":
			fi.SHA256 = v
		case "size":
			fi.Size, _ = strconv.ParseInt(v, 10, 64)
		case "mode":
			n, err := strconv.ParseUint(strings.TrimSpace(v), 8, 32)
			if err == nil {
				fi.Mode = os.FileMode(n)
			}
		}
	}
	if fi.Type == "" {
		return FileInfo{}, fmt.Errorf("stat %s: no result", path)
	}
	fi.Exists = fi.Type != "none"
	if !fi.Exists {
		fi.Type = ""
	}
	return fi, nil
}
