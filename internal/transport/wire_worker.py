# Embedded persistent SSH worker for FAM (Python 3.6+).
#
# Architecture rule: this worker is strictly a dumb remote primitive helper
# (stat, read, write, symlink, skill_check, skill_write, exec, batch, warm_bootstrap).
# All FAM task semantics, conflict rules, block merging, and user-facing error text
# live exclusively in Go (internal/engine/).
#
# Cross-references for the two protocol formats that must agree with Go:
#   - skill digest format (`<sha256> <relpath> <true|false>` sorted + sha256):
#     internal/engine/skills.go (SkillSource.digest / remoteDigest) and internal/transport/local.go (localSkillCheck).
#   - login shells (LOGIN_ENV below) reproduce what sshd starts for a command:
#     internal/transport/login_shell.go builds the command strings.
#   - facts raw digest (sha256 of stdout with trailing CR/LF stripped):
#     internal/transport/ssh_bootstrap.go (RawFactsSHA) and internal/facts/cache.go (RawHash).

import base64
import concurrent.futures
import contextlib
try:
    import fcntl
except ImportError:
    fcntl = None
import hashlib
import io
import json
import os
try:
    import pwd
except ImportError:
    pwd = None
import re
import select
import shutil
import signal
import socket
import stat
import subprocess
import sys
import tarfile
import tempfile
import threading
import time
import zlib

FACTS_RAW = os.environ.pop("FAM_FACTS_RAW", "")
FACTS_SHA = hashlib.sha256(FACTS_RAW.rstrip("\r\n").encode("utf-8")).hexdigest() if FACTS_RAW else ""
SPEC_B64 = os.environ.pop("FAM_SPEC_B64", "")
LOGIN_PID = os.environ.pop("FAM_LOGIN_PID", "")
SH_ENV_B64 = os.environ.pop("FAM_SH_ENV", "")


def _collect_env_watch_paths():
    home = os.path.expanduser("~")
    paths = [
        os.path.join(home, ".bashrc"),
        os.path.join(home, ".bash_profile"),
        os.path.join(home, ".bash_login"),
        os.path.join(home, ".profile"),
        os.path.join(home, ".zshenv"),
        os.path.join(home, ".zshrc"),
        os.path.join(home, ".config", "fam"),
        os.path.join(home, ".config", "fam", "env.sh"),
        os.path.join(home, ".config", "fam", "secrets.env"),
        "/etc/environment",
        "/etc/profile",
        "/etc/profile.d",
    ]
    # Also watch files explicitly sourced by startup scripts (e.g. ~/.bashrc sourcing ~/.my_env).
    extra = set()
    src_re = re.compile(
        r'(?:^|[;&|])[ \t]*(?:\.|source)[ \t]+["\']?((?:~|\$HOME|\$\{HOME\}|/)[^"\'\s;&|]+)',
        re.MULTILINE,
    )
    for rc in paths[:6]:
        try:
            with open(rc, "r", encoding="utf-8", errors="ignore") as f:
                txt = f.read(65536)
            for m in src_re.finditer(txt):
                raw = m.group(1)
                if raw.startswith("~/"):
                    raw = os.path.join(home, raw[2:])
                elif raw.startswith("$HOME/"):
                    raw = os.path.join(home, raw[6:])
                elif raw.startswith("${HOME}/"):
                    raw = os.path.join(home, raw[8:])
                extra.add(raw)
        except OSError:
            pass
    for p in sorted(extra):
        if p not in paths:
            paths.append(p)
    return paths


ENV_WATCH_PATHS = _collect_env_watch_paths()
# sshd and PAM read these files, not the shell: only a new SSH session sees a change.
SESSION_WATCH_PATHS = [
    "/etc/environment",
    os.path.expanduser("~/.ssh/environment"),
    os.path.expanduser("~/.pam_environment"),
]
# Only a new SSH connection sees a change of these files (login, groups, limits).
CONN_WATCH_PATHS = SESSION_WATCH_PATHS + [
    "/etc/passwd",
    "/etc/group",
    "/etc/ssh/sshd_config",
    "/etc/ssh/sshd_config.d",
    "/etc/pam.d",
    "/etc/security",
    "/etc/security/limits.conf",
    "/etc/security/limits.d",
    os.path.expanduser("~/.ssh/rc"),
]


def _snapshot_conn():
    # With the files in the folders: an edit in place does not change the folder.
    paths = list(CONN_WATCH_PATHS)
    for d in CONN_WATCH_PATHS:
        try:
            paths += [os.path.join(d, n) for n in sorted(os.listdir(d))]
        except OSError:
            pass
    return paths, _snapshot_files(paths)


def _snapshot_files(watch):
    # Record both lstat (symlink itself) and stat (resolved target) so edits through a symlinked
    # startup file (e.g. ~/.bashrc -> ~/dotfiles/bashrc) invalidate warm sessions immediately.
    snap = []
    for p in watch:
        try:
            lst = os.lstat(p)
            lmeta = (lst.st_mtime_ns, lst.st_size, lst.st_ino)
        except OSError:
            lmeta = None
        try:
            st = os.stat(p)
            smeta = (st.st_mtime_ns, st.st_size, st.st_ino)
        except OSError:
            smeta = None
        snap.append((lmeta, smeta))
    return tuple(snap)


ENV_SNAPSHOT = _snapshot_files(ENV_WATCH_PATHS)
SESSION_SNAPSHOT = _snapshot_files(SESSION_WATCH_PATHS)
CONN_SNAPSHOT = _snapshot_conn()


def _read_login_env():
    # The environment that sshd gave to the login shell, before any startup file ran. The launch
    # script exports the PID of that shell, and the shell stays alive as our ancestor.
    # Returns None when it is not available (no /proc, or the shell replaced itself).
    try:
        pid = int(LOGIN_PID)
        with open("/proc/%d/cmdline" % pid, "rb") as f:
            argv = f.read().split(b"\0")
        if len(argv) < 3 or argv[1] != b"-c" or b"FAM_LOGIN_PID" not in argv[2]:
            return None
        with open("/proc/%d/environ" % pid, "rb") as f:
            raw = f.read()
    except (OSError, ValueError):
        return None
    env = _parse_environ(raw)
    return env if env.get(b"HOME") and _login_shell_of(env) else None


def _parse_environ(raw):
    env = {}
    for kv in raw.split(b"\0"):
        k, eq, v = kv.partition(b"=")
        if k and eq:
            env[k] = v
    return env


def _login_shell_of(env):
    sh = env.get(b"SHELL")
    if not sh and pwd is not None:
        try:
            sh = os.fsencode(pwd.getpwuid(os.getuid()).pw_shell)
        except KeyError:
            sh = b""
    return sh


LOGIN_ENV = _read_login_env()
LOGIN_SHELL = _login_shell_of(LOGIN_ENV) if LOGIN_ENV else b""
# Bash also reads ~/.bashrc when stdin is a socket, so login shells get the stdin type of sshd.
try:
    STDIN_IS_SOCKET = stat.S_ISSOCK(os.fstat(0).st_mode)
except OSError:
    STDIN_IS_SOCKET = False
# The environment of commands. None is the environment of this process.
WORK_ENV = None
RELOAD_FAILED = False
ENV_LOCK = threading.Lock()

OUT_LOCK = threading.Lock()
LOGIN_PARALLEL = max(8, min(32, (os.cpu_count() or 2) * 2))
EXEC_SEM = threading.Semaphore(max(8, min(16, (os.cpu_count() or 2) * 4)))
STOP_EVT = threading.Event()
ACTIVE_LOCK = threading.Lock()
CANCEL_EVTS = {}
ACTIVE_PROCS = {}


def kill_proc(p):
    try:
        os.killpg(p.pid, signal.SIGKILL)
    except OSError:
        try:
            p.kill()
        except OSError:
            pass


def is_canceled(cancel_evt):
    return STOP_EVT.is_set() or (cancel_evt is not None and cancel_evt.is_set())


def register_proc(rid, p):
    if rid is None:
        return
    with ACTIVE_LOCK:
        ACTIVE_PROCS.setdefault(rid, set()).add(p)


def unregister_proc(rid, p):
    if rid is None:
        return
    with ACTIVE_LOCK:
        s = ACTIVE_PROCS.get(rid)
        if s is not None:
            s.discard(p)
            if not s:
                ACTIVE_PROCS.pop(rid, None)


def cancel_request(rid):
    if rid is None:
        return
    with ACTIVE_LOCK:
        ev = CANCEL_EVTS.get(rid)
        if ev is not None:
            ev.set()
        procs = list(ACTIVE_PROCS.get(rid, ()))
    for p in procs:
        kill_proc(p)


def cancel_all():
    STOP_EVT.set()
    with ACTIVE_LOCK:
        for ev in CANCEL_EVTS.values():
            ev.set()
        procs = [p for s in ACTIVE_PROCS.values() for p in s]
    for p in procs:
        kill_proc(p)


# Single-source helpers shared by both in-process calls and `sudo -n python3 -B -c` subprocesses.
STAT_HELPER_SRC = """
import base64, hashlib, json, os, stat, sys
def stat_one(p, want="", limit=0):
    try:
        st = os.lstat(p)
    except (FileNotFoundError, NotADirectoryError):
        return {"exists": False}
    except OSError as e:
        return {"err": f"stat {p}: {e}"}
    m = st.st_mode
    if stat.S_ISLNK(m):
        try:
            return {"exists": True, "type": "link", "target": os.readlink(p)}
        except OSError as e:
            return {"err": f"stat {p}: {e}"}
    if stat.S_ISDIR(m):
        return {"exists": True, "type": "dir", "mode": stat.S_IMODE(m)}
    if stat.S_ISREG(m):
        try:
            h = hashlib.sha256()
            size, data = 0, []
            with open(p, "rb") as f:
                while True:
                    b = f.read(65536)
                    if not b:
                        break
                    h.update(b)
                    size += len(b)
                    if want and size <= limit:
                        data.append(b)
            res = {"exists": True, "type": "file", "mode": stat.S_IMODE(m), "sha256": h.hexdigest()}
            if want and want != h.hexdigest():
                res["size"] = size
                if size <= limit:
                    res["data_b64"] = base64.b64encode(b"".join(data)).decode("ascii")
                    res["content"] = True
            return res
        except OSError as e:
            return {"err": f"stat {p}: {e}"}
    return {"exists": True, "type": "other"}
"""

READ_HELPER_SRC = """
import base64, errno, hashlib, json, os, stat, sys
def link_facts(p, home):
    # The same facts as the script of ReadFileInfo in internal/transport/files.go. Go decides.
    res = {"exists": True, "type": "link", "target": os.readlink(p)}
    try:
        st = os.stat(p)
    except OSError as e:
        res.update(not_regular=True, leads="loop" if e.errno == errno.ELOOP else "missing")
        return res
    if not stat.S_ISREG(st.st_mode):
        res.update(not_regular=True, leads="dir" if stat.S_ISDIR(st.st_mode) else "other")
        return res
    if not os.access(p, os.R_OK):
        res.update(not_regular=True, leads="unreadable")
        return res
    real = os.path.realpath(p)
    res.update(leads="file", real=real)
    if home and not real.startswith(os.path.realpath(home).rstrip("/") + "/"):
        res["outside"] = True
    uid = os.geteuid()
    if not os.access(real, os.W_OK):
        res["blocked"] = "file"
    elif not os.access(os.path.dirname(real), os.W_OK | os.X_OK):
        res["blocked"] = "dir"
    elif uid != 0 and (st.st_uid != uid or st.st_gid not in [os.getegid()] + os.getgroups()):
        res["blocked"] = "owner"
    return res
def read_one(p, home="", peers=()):
    link = {}
    try:
        if os.path.islink(p):
            link = link_facts(p, home)
            if link.get("not_regular"):
                return link
        st = os.stat(p)
    except (FileNotFoundError, NotADirectoryError):
        return {"exists": False}
    except OSError as e:
        return {"err": f"read {p}: {e}"}
    if not stat.S_ISREG(st.st_mode):
        return {"exists": True, "not_regular": True}
    try:
        with open(p, "rb") as f:
            data = f.read()
    except OSError as e:
        return {"err": f"read {p}: {e}"}
    res = {
        "exists": True,
        "type": "file",
        "mode": stat.S_IMODE(st.st_mode),
        "sha256": hashlib.sha256(data).hexdigest(),
        "data_b64": base64.b64encode(data).decode("ascii"),
    }
    res.update(link)
    for q in peers:
        # Not os.path.samefile: a hard link becomes a separate file when FAM writes it.
        if os.path.realpath(q) == os.path.realpath(p):
            res["peer"] = q
            break
    return res
"""

SUDO_WRITE_PY = """
import os, shutil, sys, tempfile
stage, dst, mode = sys.argv[1], sys.argv[2], int(sys.argv[3])
tmp = None
try:
    d = os.path.dirname(dst) or "."
    os.makedirs(d, exist_ok=True)
    fd, tmp = tempfile.mkstemp(prefix=".fam-tmp.", dir=d)
    try:
        with open(stage, "rb") as src, os.fdopen(fd, "wb") as out:
            shutil.copyfileobj(src, out)
    except Exception:
        try:
            os.close(fd)
        except OSError:
            pass
        raise
    os.chmod(tmp, mode)
    os.replace(tmp, dst)
    tmp = None
finally:
    if tmp:
        try:
            os.unlink(tmp)
        except OSError:
            pass
    try:
        os.unlink(stage)
    except OSError:
        pass
"""

SUDO_SYMLINK_PY = """
import os, sys, tempfile
dst, target, mode = sys.argv[1], sys.argv[2], sys.argv[3]
d = os.path.dirname(dst) or "."
os.makedirs(d, exist_ok=True)
t = os.path.dirname(target)
if os.path.basename(dst) == os.path.basename(target) and os.path.isdir(t) and os.path.samefile(d, t):
    sys.exit(44)  # like replaces_itself
if mode == "create":
    os.symlink(target, dst)
else:
    tmp = None
    try:
        fd, tmp = tempfile.mkstemp(prefix=".fam-lnk.", dir=d)
        os.close(fd)
        os.unlink(tmp)
        os.symlink(target, tmp)
        os.replace(tmp, dst)
        tmp = None
    finally:
        if tmp:
            try:
                os.unlink(tmp)
            except OSError:
                pass
"""

_NS = {}
exec(STAT_HELPER_SRC, _NS)
exec(READ_HELPER_SRC, _NS)
stat_one = _NS["stat_one"]
read_one = _NS["read_one"]

SUDO_STAT_CLI = STAT_HELPER_SRC + "\nprint(json.dumps(stat_one(sys.argv[1], sys.argv[2], int(sys.argv[3]))))\n"
SUDO_READ_CLI = READ_HELPER_SRC + "\nprint(json.dumps(read_one(sys.argv[1], sys.argv[2], sys.argv[3:])))\n"


def send(obj):
    line = (json.dumps(obj, separators=(",", ":")) + "\n").encode("utf-8")
    with OUT_LOCK:
        sys.stdout.buffer.write(line)
        sys.stdout.buffer.flush()


def sudo_hint(msg, sudo):
    if sudo and ("a password is required" in msg or "a terminal is required" in msg):
        return msg + " (FAM runs `sudo -n` on workers: give the SSH user passwordless sudo, or remove `sudo = true`)"
    return msg


def run_subproc(cmd, stdin_bytes=b"", timeout_ms=0, env=None, rid=None, cancel_evt=None, stdin=None, cwd=None, executable=None):
    t0 = time.monotonic()
    if is_canceled(cancel_evt):
        return -1, b"", b"", 0, False
    p = subprocess.Popen(
        cmd,
        stdin=stdin if stdin is not None else (subprocess.PIPE if stdin_bytes else subprocess.DEVNULL),
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        env=env,
        cwd=cwd,
        executable=executable,
        start_new_session=True,
    )
    register_proc(rid, p)
    if is_canceled(cancel_evt):
        kill_proc(p)
    timeout = (timeout_ms / 1000.0) if timeout_ms and timeout_ms > 0 else None
    timed_out = False
    try:
        out, err = p.communicate(input=stdin_bytes if stdin_bytes else None, timeout=timeout)
        code = p.returncode
    except subprocess.TimeoutExpired:
        timed_out = True
        kill_proc(p)
        try:
            out, err = p.communicate(timeout=5)
        except Exception:
            out, err = b"", b""
        code = -1
    finally:
        unregister_proc(rid, p)
    dur_ms = int((time.monotonic() - t0) * 1000)
    return code, out, err, dur_ms, timed_out


@contextlib.contextmanager
def _closed_stdin():
    # stdin at end of file, with the same type (pipe or socket) that sshd uses.
    if STDIN_IS_SOCKET:
        a, b = socket.socketpair()
        a.close()
        try:
            yield b.fileno()
        finally:
            b.close()
        return
    r, w = os.pipe()
    os.close(w)
    try:
        yield r
    finally:
        os.close(r)


# Makes the terminal on stdin the controlling terminal, then becomes the shell. Python ignores
# SIGPIPE and SIGXFSZ, and can add the variables of PYTHON_ADDS to its environment: undo that, so
# that the shell starts as under sshd.
PYTHON_ADDS = (b"LC_CTYPE", b"__CF_USER_TEXT_ENCODING")
TTY_HELPER_PY = """
import fcntl, os, signal, sys, termios
fcntl.ioctl(0, termios.TIOCSCTTY, 0)
for n in ("SIGPIPE", "SIGXFSZ"):
    if hasattr(signal, n):
        signal.signal(getattr(signal, n), signal.SIG_DFL)
env = dict(os.environb)
for n in sys.argv[1].split():
    env.pop(os.fsencode(n), None)
a = [os.fsencode(x) for x in sys.argv[2:]]
os.execve(a[0], [os.path.basename(a[0]), b"-c", a[1]], env)
"""


SETSID_LOCK = threading.Lock()
SETSID = None


def _setsid():
    # `setsid -c` (util-linux, BusyBox) does the same as TTY_HELPER_PY and starts faster.
    # Returns "" when this machine does not have it.
    global SETSID
    with SETSID_LOCK:
        if SETSID is None:
            SETSID = ""
            exe = shutil.which("setsid")
            if exe:
                master, slave = os.openpty()
                try:
                    if subprocess.call([exe, "-c", "true"], stdin=slave, stdout=slave, stderr=slave) == 0:
                        SETSID = exe
                except OSError:
                    pass
                finally:
                    os.close(slave)
                    os.close(master)
        return SETSID


def login_env_for(command):
    env = dict(LOGIN_ENV)
    if b"SSH_ORIGINAL_COMMAND" in env:
        env[b"SSH_ORIGINAL_COMMAND"] = command
    return env


def run_login(command, timeout_ms=0, rid=None, cancel_evt=None):
    # Like `ssh -T host command`: a new login shell in the environment of sshd.
    command = command.encode("utf-8", "surrogateescape")
    env = login_env_for(command)
    with _closed_stdin() as fd:
        return run_subproc(
            [os.path.basename(LOGIN_SHELL), b"-c", command],
            executable=LOGIN_SHELL,
            env=env,
            cwd=env[b"HOME"],
            stdin=fd,
            timeout_ms=timeout_ms,
            rid=rid,
            cancel_evt=cancel_evt,
        )


def run_login_tty(command, term, timeout_ms=0, rid=None, cancel_evt=None):
    # Like `ssh -tt host command`: the same shell on a new terminal.
    t0 = time.monotonic()
    if is_canceled(cancel_evt):
        return -1, b"", b"", 0, False
    command = command.encode("utf-8", "surrogateescape")
    env = login_env_for(command)
    master, slave = os.openpty()
    try:
        env[b"SSH_TTY"] = os.fsencode(os.ttyname(slave))
        env[b"TERM"] = os.fsencode(term)
        setsid = _setsid()
        if setsid:
            argv = [setsid, "-c", LOGIN_SHELL, "-c", command]
        else:
            drop = b" ".join(n for n in PYTHON_ADDS if n not in env)
            argv = [sys.executable, "-I", "-S", "-c", TTY_HELPER_PY, drop, LOGIN_SHELL, command]
        p = subprocess.Popen(
            argv,
            stdin=slave,
            stdout=slave,
            stderr=slave,
            env=env,
            cwd=env[b"HOME"],
            start_new_session=not setsid,
        )
    except Exception:
        os.close(master)
        raise
    finally:
        os.close(slave)
    register_proc(rid, p)
    out = []
    timed_out = False
    deadline = t0 + timeout_ms / 1000.0 if timeout_ms and timeout_ms > 0 else None
    try:
        if is_canceled(cancel_evt):
            kill_proc(p)
        while True:
            if deadline is not None and time.monotonic() > deadline:
                timed_out = True
                kill_proc(p)
                break
            # Read the exit status first: output from before the exit is then still in the buffer.
            ended = p.poll() is not None
            ready, _, _ = select.select([master], [], [], 0 if ended else 0.05)
            if ready:
                try:
                    b = os.read(master, 65536)
                except OSError:
                    b = b""
                if b:
                    out.append(b)
                    continue
                break
            if ended:
                break
        # The terminal can close a moment before the shell ends.
        try:
            p.wait(timeout=None if deadline is None else max(0.1, deadline - time.monotonic()))
        except subprocess.TimeoutExpired:
            timed_out = True
            kill_proc(p)
            p.wait()
    finally:
        os.close(master)
        unregister_proc(rid, p)
    code = -1 if timed_out else p.returncode
    return code, b"".join(out), b"", int((time.monotonic() - t0) * 1000), timed_out


# Variables that sshd sets for a session. The shell sets the rest.
SSHD_NAMES = (b"USER", b"LOGNAME", b"HOME", b"SHELL", b"MAIL", b"TMPDIR", b"SSH_CLIENT", b"SSH_CONNECTION", b"SSH_ORIGINAL_COMMAND")
# Variables that are different in each shell or command.
VOLATILE = re.compile(rb"(_|SHLVL|PWD|OLDPWD|SSH_ORIGINAL_COMMAND|FAM_LOGIN_PID)=")


def rebuild_login_env():
    # macOS hides the environment of the login shell. Build it from the variables of sshd, start a
    # login shell with it, and compare that shell with the real one, which gave us SH_ENV_B64.
    # Without an exact match there is no LOGIN_ENV, and the client uses SSH sessions.
    global LOGIN_ENV, LOGIN_SHELL
    raw = base64.b64decode(SH_ENV_B64)
    values = _parse_environ(raw)
    env = {k: values[k] for k in SSHD_NAMES if k in values}
    env[b"PATH"] = b"/usr/bin:/bin:/usr/sbin:/sbin"
    if not env.get(b"HOME") or not _login_shell_of(env):
        return
    want = sorted(r for r in raw.split(b"\0") if r and not VOLATILE.match(r))
    mark = b"\0FAM-ENV\0"
    LOGIN_SHELL = _login_shell_of(env)
    for _ in range(2):
        LOGIN_ENV = env
        code, out, _, _, _ = run_login("sh -c 'printf \"\\0FAM-ENV\\0\"; exec env -0'", timeout_ms=20000)
        if code != 0 or mark not in out:
            break
        raw = out[out.rindex(mark) + len(mark):]
        got = sorted(r for r in raw.split(b"\0") if r and not VOLATILE.match(r))
        if got == want:
            return
        # A variable that no startup file sets came with the session (AcceptEnv, a forced command).
        names = _parse_environ(raw)
        env = dict(env)
        env.update({k: v for k, v in values.items() if k not in names and not VOLATILE.match(k + b"=")})
    LOGIN_ENV = None


def refresh_env():
    # When a shell startup file changed, read the environment of a new login shell, so that the
    # next commands see it. Without LOGIN_ENV, the client starts a new worker instead.
    global WORK_ENV, ENV_SNAPSHOT, ENV_WATCH_PATHS, RELOAD_FAILED
    if LOGIN_ENV is None:
        return
    with ENV_LOCK:
        if RELOAD_FAILED or _snapshot_files(ENV_WATCH_PATHS) == ENV_SNAPSHOT:
            return
        paths = _collect_env_watch_paths()
        snap = _snapshot_files(paths)
        mark = b"\0FAM-ENV\0"
        code, out, _, _, _ = run_login("sh -c 'printf \"\\0FAM-ENV\\0\"; [ -r /proc/$$/environ ] && exec cat /proc/$$/environ; exec env -0'", timeout_ms=60000)
        env = _parse_environ(out[out.rindex(mark) + len(mark):]) if code == 0 and mark in out else {}
        if not env.get(b"HOME"):
            RELOAD_FAILED = True
            return
        WORK_ENV, ENV_WATCH_PATHS, ENV_SNAPSHOT = env, paths, snap


def env_stale():
    # True when commands miss a change that this worker cannot load itself.
    if RELOAD_FAILED or _snapshot_files(SESSION_WATCH_PATHS) != SESSION_SNAPSHOT:
        return True
    return LOGIN_ENV is None and _snapshot_files(ENV_WATCH_PATHS) != ENV_SNAPSHOT


def do_stat(req, rid=None, cancel_evt=None):
    p = req["path"]
    want, limit = req.get("want", ""), req.get("limit", 0)
    if req.get("sudo"):
        with EXEC_SEM:
            code, out, err, dur_ms, timed_out = run_subproc(
                ["sudo", "-n", sys.executable, "-B", "-c", SUDO_STAT_CLI, p, want, str(limit)],
                timeout_ms=60000,
                rid=rid,
                cancel_evt=cancel_evt,
            )
        if timed_out:
            return {"err": f"stat {p}: timed out", "duration_ms": dur_ms}
        if code != 0:
            return {"err": sudo_hint(f"stat {p}: exit code {code}: {err.decode('utf-8', 'replace').strip()}", True), "duration_ms": dur_ms}
        res = json.loads(out.decode("utf-8"))
        res["duration_ms"] = dur_ms
        return res
    t0 = time.monotonic()
    res = stat_one(p, want, limit)
    res["duration_ms"] = int((time.monotonic() - t0) * 1000)
    return res


def do_read(req, rid=None, cancel_evt=None):
    p = req["path"]
    home, peers = req.get("home", ""), req.get("peers") or []
    if req.get("sudo"):
        with EXEC_SEM:
            code, out, err, dur_ms, timed_out = run_subproc(
                ["sudo", "-n", sys.executable, "-B", "-c", SUDO_READ_CLI, p, home] + peers,
                timeout_ms=60000,
                rid=rid,
                cancel_evt=cancel_evt,
            )
        if timed_out:
            return {"err": f"read {p}: timed out", "duration_ms": dur_ms}
        if code != 0:
            return {"err": sudo_hint(f"read {p}: exit code {code}: {err.decode('utf-8', 'replace').strip()}", True), "duration_ms": dur_ms}
        res = json.loads(out.decode("utf-8"))
        res["duration_ms"] = dur_ms
        return res
    t0 = time.monotonic()
    res = read_one(p, home, peers)
    res["duration_ms"] = int((time.monotonic() - t0) * 1000)
    return res


def write_bytes(p, data, mode, sudo, rid=None, cancel_evt=None):
    if is_canceled(cancel_evt):
        return "canceled"
    if sudo:
        fd, stage = tempfile.mkstemp(prefix="fam-stage.")
        try:
            with os.fdopen(fd, "wb") as f:
                f.write(data)
        except Exception as e:
            try:
                os.unlink(stage)
            except OSError:
                pass
            return f"stage {p}: {e}"
        if is_canceled(cancel_evt):
            try:
                os.unlink(stage)
            except OSError:
                pass
            return "canceled"
        with EXEC_SEM:
            code, out, err, dur_ms, timed_out = run_subproc(
                ["sudo", "-n", sys.executable, "-B", "-c", SUDO_WRITE_PY, stage, p, str(mode)],
                timeout_ms=120000,
                rid=rid,
                cancel_evt=cancel_evt,
            )
        if code != 0 or timed_out:
            try:
                os.unlink(stage)
            except OSError:
                pass
            if timed_out:
                return f"write {p} with sudo: timed out"
            return sudo_hint(f"write {p} with sudo: exit code {code}: {err.decode('utf-8', 'replace').strip()}", True)
        return ""
    tmp = None
    try:
        d = os.path.dirname(p) or "."
        os.makedirs(d, exist_ok=True)
        fd, tmp = tempfile.mkstemp(prefix=".fam-tmp.", dir=d)
        try:
            with os.fdopen(fd, "wb") as f:
                f.write(data)
        except Exception:
            try:
                os.close(fd)
            except OSError:
                pass
            raise
        os.chmod(tmp, mode)
        if is_canceled(cancel_evt):
            try:
                os.unlink(tmp)
            except OSError:
                pass
            tmp = None
            return "canceled"
        os.replace(tmp, p)
        tmp = None
    except Exception as e:
        if tmp:
            try:
                os.unlink(tmp)
            except OSError:
                pass
        return f"write {p}: {e}"
    return ""


def do_write(req, rid=None, cancel_evt=None):
    p = req["path"]
    data = base64.b64decode(req.get("data_b64", ""))
    mode = (int(req["mode"]) & 0o777) if req.get("mode") is not None else 0o644
    sudo = bool(req.get("sudo"))
    t0 = time.monotonic()

    # Optional compare-and-swap guard so Go-planned batches abort cleanly if the file drifted.
    if req.get("if_missing") or req.get("if_sha256"):
        cur = do_stat({"path": p, "sudo": sudo}, rid=rid, cancel_evt=cancel_evt)
        if cur.get("err"):
            cur["duration_ms"] = int((time.monotonic() - t0) * 1000)
            return cur
        if req.get("if_missing"):
            if cur.get("exists"):
                return {"stale": True, "duration_ms": int((time.monotonic() - t0) * 1000)}
        else:
            if not cur.get("exists") or cur.get("type") != "file" or cur.get("sha256") != req.get("if_sha256") or req.get("if_mode") not in (None, cur.get("mode")):
                return {"stale": True, "duration_ms": int((time.monotonic() - t0) * 1000)}

    err = write_bytes(p, data, mode, sudo, rid=rid, cancel_evt=cancel_evt)
    if err:
        return {"err": err, "duration_ms": int((time.monotonic() - t0) * 1000)}
    if req.get("verify"):
        st = do_stat({"path": p, "sudo": sudo}, rid=rid, cancel_evt=cancel_evt)
        st["duration_ms"] = int((time.monotonic() - t0) * 1000)
        return st
    return {"duration_ms": int((time.monotonic() - t0) * 1000)}


def replaces_itself(p, target):
    # The folder of one path is a link to the folder of the other. Go then reports the conflict.
    d, t = os.path.dirname(p), os.path.dirname(target)
    return os.path.basename(p) == os.path.basename(target) and os.path.isdir(t) and os.path.samefile(d, t)


def do_symlink(req, rid=None, cancel_evt=None):
    p = req["path"]
    target = req["target"]
    sudo = bool(req.get("sudo"))
    t0 = time.monotonic()
    want_missing = bool(req.get("if_missing"))
    want_link_target = req.get("if_link_target")

    # Symlink primitive requires an explicit CAS guard (missing or known existing symlink target).
    cur = do_stat({"path": p, "sudo": sudo}, rid=rid, cancel_evt=cancel_evt)
    if cur.get("err"):
        cur["duration_ms"] = int((time.monotonic() - t0) * 1000)
        return cur
    if want_missing:
        if cur.get("exists"):
            return {"stale": True, "duration_ms": int((time.monotonic() - t0) * 1000)}
    elif want_link_target is not None:
        if not cur.get("exists") or cur.get("type") != "link" or cur.get("target") != want_link_target:
            return {"stale": True, "duration_ms": int((time.monotonic() - t0) * 1000)}
    else:
        return {"stale": True, "duration_ms": int((time.monotonic() - t0) * 1000)}

    if is_canceled(cancel_evt):
        return {"err": "canceled", "duration_ms": int((time.monotonic() - t0) * 1000)}

    if sudo:
        mode = "create" if want_missing else "replace"
        with EXEC_SEM:
            code, out, err, dur_ms, timed_out = run_subproc(
                ["sudo", "-n", sys.executable, "-B", "-c", SUDO_SYMLINK_PY, p, target, mode],
                timeout_ms=60000,
                rid=rid,
                cancel_evt=cancel_evt,
            )
        if timed_out:
            return {"err": f"link {p}: timed out", "duration_ms": int((time.monotonic() - t0) * 1000)}
        if code != 0:
            if code == 44 or want_missing and b"FileExistsError" in err:
                return {"stale": True, "duration_ms": int((time.monotonic() - t0) * 1000)}
            return {"err": sudo_hint(f"link {p}: exit code {code}: {err.decode('utf-8', 'replace').strip()}", True), "duration_ms": int((time.monotonic() - t0) * 1000)}
    else:
        try:
            d = os.path.dirname(p) or "."
            os.makedirs(d, exist_ok=True)
            if replaces_itself(p, target):
                return {"stale": True, "duration_ms": int((time.monotonic() - t0) * 1000)}
            if want_missing:
                # Direct os.symlink guarantees EEXIST if a concurrent file/FIFO appears.
                os.symlink(target, p)
            else:
                tmp = None
                try:
                    fd, tmp = tempfile.mkstemp(prefix=".fam-lnk.", dir=d)
                    os.close(fd)
                    os.unlink(tmp)
                    os.symlink(target, tmp)
                    os.replace(tmp, p)
                    tmp = None
                finally:
                    if tmp:
                        try:
                            os.unlink(tmp)
                        except OSError:
                            pass
        except FileExistsError:
            return {"stale": True, "duration_ms": int((time.monotonic() - t0) * 1000)}
        except OSError as e:
            return {"err": f"link {p}: {e}", "duration_ms": int((time.monotonic() - t0) * 1000)}

    st = do_stat({"path": p, "sudo": sudo}, rid=rid, cancel_evt=cancel_evt)
    st["duration_ms"] = int((time.monotonic() - t0) * 1000)
    return st


def do_skill_check(req):
    d = req["dir"]
    marker = req["marker"]
    t0 = time.monotonic()
    try:
        st = os.lstat(d)
    except (FileNotFoundError, NotADirectoryError):
        return {"exists": False, "duration_ms": int((time.monotonic() - t0) * 1000)}
    except OSError as e:
        return {"err": f"stat {d}: {e}", "duration_ms": int((time.monotonic() - t0) * 1000)}
    if not stat.S_ISDIR(st.st_mode):
        return {"exists": True, "is_dir": False, "duration_ms": int((time.monotonic() - t0) * 1000)}
    mp = os.path.join(d, marker)
    try:
        os.lstat(mp)
    except (FileNotFoundError, NotADirectoryError):
        return {"exists": True, "is_dir": True, "managed": False, "duration_ms": int((time.monotonic() - t0) * 1000)}
    except OSError as e:
        return {"err": f"stat {mp}: {e}", "duration_ms": int((time.monotonic() - t0) * 1000)}
    lines = []
    marker_bytes = os.fsencode(marker)
    d_bytes = os.fsencode(d)
    try:
        for root, dirs, files in os.walk(d_bytes, followlinks=False):
            for fname in files:
                full = os.path.join(root, fname)
                fst = os.lstat(full)
                if not stat.S_ISREG(fst.st_mode):
                    continue
                rel = os.path.relpath(full, d_bytes)
                if os.sep != "/":
                    rel = rel.replace(os.fsencode(os.sep), b"/")
                if rel == marker_bytes:
                    continue
                h = hashlib.sha256()
                with open(full, "rb") as f:
                    while True:
                        b = f.read(65536)
                        if not b:
                            break
                        h.update(b)
                ex = b"true" if (fst.st_mode & 0o100) else b"false"
                lines.append(h.hexdigest().encode("ascii") + b" " + rel + b" " + ex)
    except OSError as e:
        return {"err": f"digest of {d}: {e}", "duration_ms": int((time.monotonic() - t0) * 1000)}
    lines.sort()
    digest = hashlib.sha256(b"\n".join(lines)).hexdigest()
    return {"exists": True, "is_dir": True, "managed": True, "digest": digest, "duration_ms": int((time.monotonic() - t0) * 1000)}


SKILL_LOCKS_GUARD = threading.Lock()
SKILL_LOCKS = {}


def _skill_lock_key(d):
    abs_d = os.path.abspath(d)
    parent = os.path.realpath(os.path.dirname(abs_d) or ".")
    return os.path.join(parent, os.path.basename(abs_d))


def _skill_lock(d):
    key = _skill_lock_key(d)
    with SKILL_LOCKS_GUARD:
        lk = SKILL_LOCKS.get(key)
        if lk is None:
            lk = threading.Lock()
            SKILL_LOCKS[key] = lk
        return lk


class _CanceledError(Exception):
    pass


def _ensure_skill_lock_dir():
    # Use a fixed per-user directory under /tmp (independent of TMPDIR and HOME) with strict
    # ownership and non-symlink checks, matching transport.SSH controlDir().
    uid = os.getuid() if hasattr(os, "getuid") else 0
    lock_dir = os.path.join("/tmp", f"fam-skill-locks-{uid}")
    os.makedirs(lock_dir, mode=0o700, exist_ok=True)
    st = os.lstat(lock_dir)
    if not stat.S_ISDIR(st.st_mode) or stat.S_ISLNK(st.st_mode):
        raise RuntimeError(f"skill lock dir {lock_dir} is not a directory")
    if hasattr(os, "getuid") and st.st_uid != uid:
        raise RuntimeError(f"skill lock dir {lock_dir} is not owned by uid {uid}")
    if stat.S_IMODE(st.st_mode) != 0o700:
        os.chmod(lock_dir, 0o700)
    return lock_dir


@contextlib.contextmanager
def _skill_flock(d, cancel_evt=None):
    # Serialize both threads inside this worker AND separate concurrent worker processes targeting
    # the same canonical skill destination, polling for cancellation while waiting on the lock.
    key = _skill_lock_key(d)
    tlk = _skill_lock(d)
    while not tlk.acquire(timeout=0.02):
        if is_canceled(cancel_evt):
            raise _CanceledError()
    try:
        if is_canceled(cancel_evt):
            raise _CanceledError()
        if fcntl is None:
            yield
            return
        lock_dir = _ensure_skill_lock_dir()
        lock_path = os.path.join(lock_dir, hashlib.sha256(key.encode("utf-8", "surrogateescape")).hexdigest() + ".lock")
        fd = os.open(lock_path, os.O_CREAT | os.O_RDWR, 0o600)
        locked = False
        try:
            while True:
                if is_canceled(cancel_evt):
                    raise _CanceledError()
                try:
                    fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                    locked = True
                    break
                except BlockingIOError:
                    time.sleep(0.02)
            yield
        finally:
            if locked:
                try:
                    fcntl.flock(fd, fcntl.LOCK_UN)
                except OSError:
                    pass
            os.close(fd)
    finally:
        tlk.release()


def _check_skill_cas(req, d, marker, t0):
    if req.get("if_missing"):
        if os.path.lexists(d):
            return {"stale": True, "duration_ms": int((time.monotonic() - t0) * 1000)}
    elif req.get("if_digest"):
        cur = do_skill_check({"dir": d, "marker": marker})
        if cur.get("err"):
            cur["duration_ms"] = int((time.monotonic() - t0) * 1000)
            return cur
        if not cur.get("exists") or not cur.get("is_dir") or not cur.get("managed") or cur.get("digest") != req.get("if_digest"):
            return {"stale": True, "duration_ms": int((time.monotonic() - t0) * 1000)}
    return None


def do_skill_write(req, cancel_evt=None):
    d = req["dir"]
    marker = req["marker"]
    tb = base64.b64decode(req.get("tar_b64", ""))
    t0 = time.monotonic()
    parent = os.path.dirname(d) or "."
    has_cas = bool(req.get("if_missing") or req.get("if_digest"))
    tmp = None
    try:
        if is_canceled(cancel_evt):
            return {"err": "canceled", "duration_ms": int((time.monotonic() - t0) * 1000)}
        # Fast-fail before extraction if the destination is already stale.
        cas_fail = _check_skill_cas(req, d, marker, t0)
        if cas_fail is not None:
            return cas_fail
        os.makedirs(parent, exist_ok=True)
        tmp = tempfile.mkdtemp(prefix=".fam-tmp-", dir=parent)
        tmp_abs = os.path.realpath(tmp)
        with tarfile.open(fileobj=io.BytesIO(tb), mode="r:") as tf:
            for m in tf.getmembers():
                if is_canceled(cancel_evt):
                    return {"err": "canceled", "duration_ms": int((time.monotonic() - t0) * 1000)}
                mname = m.name
                if os.path.isabs(mname) or ".." in mname.split("/"):
                    return {"err": f"copy skill: invalid archive path {m.name!r}", "duration_ms": int((time.monotonic() - t0) * 1000)}
                dst = os.path.join(tmp_abs, mname)
                dst_norm = os.path.normpath(dst)
                if os.path.commonpath([tmp_abs, dst_norm]) != tmp_abs:
                    return {"err": f"copy skill: archive path {m.name!r} escapes target directory", "duration_ms": int((time.monotonic() - t0) * 1000)}
                if m.isdir():
                    os.makedirs(dst_norm, mode=0o755, exist_ok=True)
                elif m.isfile():
                    os.makedirs(os.path.dirname(dst_norm), exist_ok=True)
                    src = tf.extractfile(m)
                    with open(dst_norm, "wb") as out:
                        if src is not None:
                            shutil.copyfileobj(src, out)
                    os.chmod(dst_norm, m.mode & 0o777)
        os.chmod(tmp, 0o755)
        if is_canceled(cancel_evt):
            return {"err": "canceled", "duration_ms": int((time.monotonic() - t0) * 1000)}
        # Serialize concurrent threads and separate worker processes targeting the same canonical
        # skill directory across the final CAS recheck, cancellation recheck, swap, and verification.
        with _skill_flock(d, cancel_evt=cancel_evt):
            cas_fail = _check_skill_cas(req, d, marker, t0)
            if cas_fail is not None:
                return cas_fail
            if is_canceled(cancel_evt):
                return {"err": "canceled", "duration_ms": int((time.monotonic() - t0) * 1000)}
            if os.path.lexists(d):
                if os.path.islink(d) or not os.path.isdir(d) or not os.path.isfile(os.path.join(d, marker)):
                    if has_cas:
                        return {"stale": True, "duration_ms": int((time.monotonic() - t0) * 1000)}
                    return {"err": f"copy skill: {d} is not a FAM-managed skill folder", "duration_ms": int((time.monotonic() - t0) * 1000)}
                shutil.rmtree(d)
            os.rename(tmp, d)
            tmp = None
            if req.get("verify"):
                st = do_skill_check({"dir": d, "marker": marker})
                st["duration_ms"] = int((time.monotonic() - t0) * 1000)
                return st
    except _CanceledError:
        return {"err": "canceled", "duration_ms": int((time.monotonic() - t0) * 1000)}
    except Exception as e:
        return {"err": f"copy skill: {e}", "duration_ms": int((time.monotonic() - t0) * 1000)}
    finally:
        if tmp:
            shutil.rmtree(tmp, ignore_errors=True)
    return {"duration_ms": int((time.monotonic() - t0) * 1000)}


def do_exec(req, rid=None, cancel_evt=None):
    script = req["script"]
    stdin_bytes = base64.b64decode(req["stdin_b64"]) if req.get("stdin_b64") else b""
    timeout_ms = int(req.get("timeout_ms", 0))
    cmd = ["sudo", "-n", "sh", "-c", script] if req.get("sudo") else ["sh", "-c", script]
    refresh_env()
    with EXEC_SEM:
        code, out, err, dur_ms, timed_out = run_subproc(cmd, stdin_bytes=stdin_bytes, timeout_ms=timeout_ms, env=WORK_ENV, rid=rid, cancel_evt=cancel_evt)
    res = {
        "code": code,
        "stdout_b64": base64.b64encode(out).decode("ascii"),
        "stderr_b64": base64.b64encode(err).decode("ascii"),
        "duration_ms": dur_ms,
        "timed_out": timed_out,
    }
    # Load a changed environment now: when that fails, the client starts a new session before the
    # next command.
    refresh_env()
    if env_stale():
        res["env_changed"] = True
    return res


def do_write_op(req, rid, cancel_evt):
    res = do_write(req, rid=rid, cancel_evt=cancel_evt)
    refresh_env()
    if env_stale():
        res["env_changed"] = True
    return res


def tagged(res):
    # The tag names the state that a read-only request found. The client sends it back in a
    # "same" operation to ask whether the state is still the same.
    state = {k: v for k, v in res.items() if k not in ("duration_ms", "env_changed")}
    res["tag"] = hashlib.sha256(json.dumps(state, sort_keys=True).encode("utf-8")).hexdigest()[:32]
    return res


def do_login_shells(rid, req, cancel_evt):
    # Runs each item in new login shells, without and with a terminal, at the same time. With
    # stop_on_fail, the shell with a terminal runs after the other one, and only when that one
    # passes. A shell without a result did not run: the client then uses SSH.
    if LOGIN_ENV is None or env_stale():
        send({"id": rid, "done": True, "stale": True})
        return
    # macOS keeps users and groups in a database, not in the watched files.
    conn_same = sys.platform != "darwin" and _snapshot_conn() == CONN_SNAPSHOT

    def run_job(job):
        it, shells = job
        for shell in shells:
            if run_shell(it, shell) != 0:
                return

    def run_shell(it, shell):
        timeout_ms = int(it.get("timeout_ms", 0))
        if is_canceled(cancel_evt):
            return
        try:
            if shell == "tty":
                r = run_login_tty(it[shell], req.get("term", ""), timeout_ms, rid, cancel_evt)
            else:
                r = run_login(it[shell], timeout_ms, rid, cancel_evt)
        except Exception as e:
            send({"id": rid, "spec_key": it["key"] + ":" + shell, "spec_resp": {"err": str(e)}})
            return
        code, out, err, dur_ms, timed_out = r
        if is_canceled(cancel_evt):
            return
        send({"id": rid, "spec_key": it["key"] + ":" + shell, "spec_resp": {
            "code": code if code >= 0 or timed_out else 128 - code,
            "stdout_b64": base64.b64encode(out).decode("ascii"),
            "stderr_b64": base64.b64encode(err).decode("ascii"),
            "duration_ms": dur_ms,
            "timed_out": timed_out,
        }})
        return code

    jobs = []
    for it in req.get("items") or []:
        shells = [shell for shell in ("plain", "tty") if it.get(shell)]
        jobs += [(it, shells)] if it.get("stop_on_fail") else [(it, [shell]) for shell in shells]
    first = [j for j in jobs if not j[0].get("new_conn")]
    if first:
        with concurrent.futures.ThreadPoolExecutor(max_workers=min(LOGIN_PARALLEL, len(first))) as lp:
            list(lp.map(run_job, first))
    if conn_same:
        for j in jobs:
            if j[0].get("new_conn"):
                run_job(j)
    send({"id": rid, "done": True})


def _run_spec_reqs(sub_reqs, rid, cancel_evt, on_item):
    if not sub_reqs:
        return

    def run_one(sr):
        if is_canceled(cancel_evt):
            return None
        fn = SPEC_HANDLERS.get(sr.get("op"))
        if fn is None:
            return {"err": f"disallowed speculative op {sr.get('op')}"}
        try:
            return fn(sr, rid, cancel_evt)
        except Exception as e:
            return {"err": str(e)}

    with concurrent.futures.ThreadPoolExecutor(max_workers=min(24, len(sub_reqs))) as sp:
        futs = {sp.submit(run_one, sr): sr.get("key") for sr in sub_reqs}
        for fut in concurrent.futures.as_completed(futs):
            if is_canceled(cancel_evt):
                break
            skey = futs[fut]
            try:
                res = fut.result()
            except Exception as e:
                res = {"err": str(e)}
            if res is not None:
                on_item(skey, res)


def read_secrets(rel):
    """Returns (data, unreadable). data is None when the file is missing or unreadable."""
    path = os.path.join(os.path.expanduser("~"), rel)
    try:
        os.lstat(path)
    except (FileNotFoundError, NotADirectoryError):
        return None, False
    except OSError:
        return None, True
    if not os.path.isfile(path):
        return None, True
    try:
        with open(path, "rb") as sf:
            return sf.read(), False
    except OSError:
        return None, True


SECRET_NAME_RE = re.compile(rb"[A-Za-z_][A-Za-z0-9_]*\Z")


def secrets_as_written(data):
    """Reports whether each line has the form that secrets.Render writes.

    The cockpit can then parse the file. In another file it possibly cannot, and it must stop
    before a script runs. So the worker runs no speculative check, and the cockpit decides.
    """
    for line in data.split(b"\n"):
        if not line or line.startswith(b"#"):
            continue
        name, eq, value = line.partition(b"=")
        inner = value[1:-1].replace(b"'\\''", b"")
        if (
            not eq
            or len(line) >= 1 << 20
            or not name.startswith(b"export ")
            or not SECRET_NAME_RE.match(name[len(b"export "):])
            or len(value) < 2
            or value[:1] != b"'"
            or value[-1:] != b"'"
            or b"'" in inner
            or re.search(rb"[\x00-\x08\x0a-\x1f\x7f]", inner)
        ):
            return False
    return True


def spec_allowed(data, unreadable):
    return not unreadable and (data is None or secrets_as_written(data))


def do_spec_batch(rid, req, cancel_evt):
    expected = req.get("facts_sha", "")
    rel = req.get("secrets_rel", "")
    if not expected or expected != FACTS_SHA or (rel and not spec_allowed(*read_secrets(rel))):
        send({"id": rid, "done": True, "stale": True})
        return
    _run_spec_reqs(
        req.get("reqs") or [],
        rid,
        cancel_evt,
        lambda skey, res: send({"id": rid, "spec_key": skey, "spec_resp": res}),
    )
    send({"id": rid, "done": True})


def do_warm_bootstrap(rid, req, cancel_evt):
    refresh_env()
    if env_stale():
        return {"env_changed": True}
    facts_script = req.get("facts_script", "")
    secrets_rel = req.get("secrets_rel", "")
    expected_sha = req.get("facts_sha", "")
    sub_reqs = req.get("reqs") or []
    with EXEC_SEM:
        fcode, fout, ferr, fdur, fto = run_subproc(["sh", "-c", facts_script], timeout_ms=120000, env=WORK_ENV, rid=rid, cancel_evt=cancel_evt)
    live_sha = hashlib.sha256(fout.rstrip(b"\r\n")).hexdigest() if fcode == 0 else ""
    sec_data, sec_unreadable = read_secrets(secrets_rel) if secrets_rel else (None, False)
    spec_hit = bool(expected_sha and live_sha == expected_sha and fcode == 0)
    spec_hit = spec_hit and spec_allowed(sec_data, sec_unreadable)
    spec_results = {}
    if spec_hit and sub_reqs:
        _run_spec_reqs(sub_reqs, rid, cancel_evt, lambda skey, res: spec_results.__setitem__(skey, res))
    return {
        "code": fcode,
        "stdout_b64": base64.b64encode(fout).decode("ascii"),
        "stderr_b64": base64.b64encode(ferr).decode("ascii"),
        "duration_ms": fdur,
        "timed_out": fto,
        "exists": sec_data is not None,
        "unreadable": sec_unreadable,
        "data_b64": base64.b64encode(sec_data or b"").decode("ascii"),
        "spec_hit": spec_hit,
        "spec_results": spec_results,
    }


def do_seq(op, rid, cancel_evt):
    # The commands of one task, in order. A step with a code in "ok" continues, a code in "end"
    # completes the task, and any other result stops the batch. Go reads the results.
    out = []
    for st in op.get("steps") or []:
        if is_canceled(cancel_evt):
            return {"steps": out, "stop": True}
        try:
            if st.get("op") == "stat":
                res = do_stat(st, rid=rid, cancel_evt=cancel_evt)
                code = 0 if res.get("exists") else 3
            else:
                res = do_exec(st, rid=rid, cancel_evt=cancel_evt)
                code = -1 if res.get("timed_out") else res["code"]
        except Exception as e:
            res = {"err": str(e)}
        out.append(res)
        # Go reads code 255 as a lost connection, and checks again.
        if res.get("err") or res.get("env_changed") or code == 255:
            return {"steps": out, "stop": True}
        if code in (st.get("end") or []):
            break
        if not st.get("any") and code not in (st.get("ok") or []):
            return {"steps": out, "stop": True}
    return {"steps": out}


def do_same(op, rid, cancel_evt):
    # Reads again what the checks of satisfied tasks read. "stale" when a result is different.
    reqs = op.get("reqs") or []
    got = {}
    _run_spec_reqs(list({r["key"]: r for r in reqs}.values()), rid, cancel_evt, lambda skey, res: got.__setitem__(skey, res.get("tag")))
    return {} if all(got.get(r["key"]) == r["tag"] for r in reqs) else {"stale": True}


def do_batch(rid, req, cancel_evt):
    # Sequential execution of Go-planned operations: dumb primitives (write, symlink,
    # skill_write), the commands of a task (seq), and the reads of satisfied tasks (same).
    # Stops at the first error or CAS mismatch ("stale") so Go owns all conflict/error rules.
    ops = req.get("ops") or []
    for n, op in enumerate(ops):
        if is_canceled(cancel_evt):
            break
        idx = op.get("index", 0)
        kind = op.get("op", "")
        fn = BATCH_HANDLERS.get(kind) or HANDLERS.get(kind)
        if fn is None:
            send({"id": rid, "prim": {"index": idx, "err": f"unknown primitive op {kind}"}})
            break
        try:
            res = fn(op, rid, cancel_evt)
        except Exception as e:
            res = {"err": str(e)}
        res["index"] = idx
        # Load a changed environment where Go would refresh the session, not after each write.
        if op.get("reload") or n + 1 == len(ops) or ops[n + 1].get("op") in ("seq", "same"):
            refresh_env()
        stale_env = env_stale()
        send({"id": rid, "prim": res, "env_changed": stale_env})
        # A write can end without an error and still not have the wanted state.
        missed = any(res.get(k) != v for k, v in (op.get("want") or {}).items())
        if missed or stale_env or res.get("stop") or res.get("stale") or res.get("err") or op.get("stop_after"):
            break
    send({"id": rid, "done": True})


# Strictly read-only handlers allowed inside speculative pre-check batches.
SPEC_HANDLERS = {
    "stat": lambda req, rid, ev: tagged(do_stat(req, rid=rid, cancel_evt=ev)),
    "read": lambda req, rid, ev: tagged(do_read(req, rid=rid, cancel_evt=ev)),
    "skill_check": lambda req, rid, ev: tagged(do_skill_check(req)),
    "exec": lambda req, rid, ev: tagged(do_exec(req, rid=rid, cancel_evt=ev)),
}

# Allowed only inside a batch.
BATCH_HANDLERS = {
    "write": lambda req, rid, ev: do_write(req, rid=rid, cancel_evt=ev),
    "seq": do_seq,
    "same": do_same,
}

HANDLERS = {
    **SPEC_HANDLERS,
    "write": do_write_op,
    "symlink": lambda req, rid, ev: do_symlink(req, rid=rid, cancel_evt=ev),
    "skill_write": lambda req, rid, ev: do_skill_write(req, cancel_evt=ev),
    "warm_bootstrap": lambda req, rid, ev: do_warm_bootstrap(rid, req, ev),
}


STREAM_HANDLERS = {
    "batch": do_batch,
    "spec_batch": do_spec_batch,
    "login_shells": do_login_shells,
}


def handle(req, cancel_evt):
    rid = req.get("id")
    op = req.get("op")
    try:
        if is_canceled(cancel_evt):
            if op in STREAM_HANDLERS:
                send({"id": rid, "done": True})
            return
        if op in STREAM_HANDLERS:
            try:
                STREAM_HANDLERS[op](rid, req, cancel_evt)
            except Exception as e:
                send({"id": rid, "done": True, "err": str(e)})
            return
        fn = HANDLERS.get(op)
        if fn is None:
            send({"id": rid, "err": f"unknown op {op}"})
            return
        try:
            res = fn(req, rid, cancel_evt)
        except Exception as e:
            res = {"err": str(e)}
        res["id"] = rid
        send(res)
    finally:
        with ACTIVE_LOCK:
            CANCEL_EVTS.pop(rid, None)


pool = concurrent.futures.ThreadPoolExecutor(max_workers=24)
if LOGIN_ENV is None and SH_ENV_B64:
    try:
        rebuild_login_env()
    except Exception:
        LOGIN_ENV = None
sys.stdout.write("FAM-WIRE-PY3 login\n" if LOGIN_ENV is not None else "FAM-WIRE-PY3\n")
sys.stdout.flush()
if SPEC_B64:
    try:
        _spec_req = json.loads(zlib.decompress(base64.b64decode(SPEC_B64)).decode("utf-8"))
        _spec_ev = threading.Event()
        with ACTIVE_LOCK:
            CANCEL_EVTS[_spec_req.get("id")] = _spec_ev
        pool.submit(handle, _spec_req, _spec_ev)
    except Exception:
        pass
try:
    for raw in sys.stdin.buffer:
        raw = raw.strip()
        if not raw:
            continue
        req = json.loads(raw.decode("utf-8"))
        op = req.get("op")
        if op == "quit":
            cancel_all()
            break
        if op == "cancel":
            cancel_request(req.get("target_id"))
            continue
        rid = req.get("id")
        ev = threading.Event()
        with ACTIVE_LOCK:
            CANCEL_EVTS[rid] = ev
        pool.submit(handle, req, ev)
finally:
    cancel_all()
    pool.shutdown(wait=False)
