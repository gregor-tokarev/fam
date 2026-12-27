package transport

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// LoginCheck is one script that runs in new login shells of the user.
type LoginCheck struct {
	Script  string
	Label   string
	Timeout time.Duration
	// Interactive also runs the script in an interactive shell with a terminal, at the same time.
	Interactive bool
	// StopOnFail runs the interactive shell after the first shell, and only when that one passes.
	StopOnFail bool
	// NewConnection means that the script must see a connection that is newer than the last change.
	NewConnection bool
}

// LoginShellRunner is implemented by transports that can start many login shells in one round trip.
type LoginShellRunner interface {
	// RunLoginShells runs all shells of the checks at the same time, and the NewConnection checks after them, one
	// at a time. It calls onResult for each shell that ran (0 without a terminal, 1 with one), from
	// one goroutine. A shell without a result did not run: the caller runs it over its own SSH
	// session. err is only a lost connection or a canceled context.
	RunLoginShells(ctx context.Context, checks []LoginCheck, onResult func(check, shell int, r Result, err error)) error
}

// ConnTracker is implemented by transports that know whether their connection is newer than the
// last change that FAM made on the machine.
type ConnTracker interface {
	// MarkChanged tells that FAM is about to change the machine. The connection is then older than
	// the change until the next Reconnect.
	MarkChanged(ctx context.Context)
}

// shellTerm is the terminal type of an interactive verify shell, as on the cockpit. Nothing answers
// on the terminal of FAM: with another type, some programs (for example gh) ask it for its colors
// and wait 5 seconds for the answer.
const shellTerm = "dumb"

// loginCommand is the command that sshd gives to the login shell for a LoginShell script.
func loginCommand(script string, interactive bool) string {
	if interactive {
		return `exec "$SHELL" -i -c ` + Quote(script)
	}
	return script
}

// ttyOutput turns the line ends of a terminal into plain ones.
func ttyOutput(b []byte) []byte { return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n")) }

// LoginItem is one LoginCheck on the wire.
type LoginItem struct {
	Key        string `json:"key"`
	Plain      string `json:"plain"`
	TTY        string `json:"tty,omitempty"`
	TimeoutMS  int64  `json:"timeout_ms,omitempty"`
	StopOnFail bool   `json:"stop_on_fail,omitempty"`
	NewConn    bool   `json:"new_conn,omitempty"`
}

// MarkChanged implements ConnTracker.
func (s *SSH) MarkChanged(ctx context.Context) {
	s.wireMu.Lock()
	known := s.connChanged
	s.connChanged = true
	pooled, key, sock := s.pooled, s.pinnedKey, s.controlSock
	s.wireMu.Unlock()
	if !known && pooled && s.Pool != nil {
		// The next fam command can get the same connection from the pool.
		s.Pool.MarkChanged(ctx, key, sock)
	}
}

// ConnChanged reports whether FAM changed the machine after this connection was opened.
func (s *SSH) ConnChanged() bool {
	s.wireMu.Lock()
	defer s.wireMu.Unlock()
	return s.connChanged
}

// MarkChangedIfSock is MarkChanged for the daemon: it ignores a client of an older connection.
func (s *SSH) MarkChangedIfSock(sock string) {
	s.wireMu.Lock()
	defer s.wireMu.Unlock()
	if s.controlSock == sock {
		s.connChanged = true
	}
}

// MarkEnvChanged implements PrimBatcher.
func (s *SSH) MarkEnvChanged() {
	s.wireMu.Lock()
	defer s.wireMu.Unlock()
	s.envChanged = true
}

// ReloadsShellEnv reports whether the worker loads changed shell startup files itself.
func (s *SSH) ReloadsShellEnv() bool {
	w := s.getWire()
	return w != nil && w.LoginShells()
}

// RunLoginShells implements LoginShellRunner with the persistent worker.
func (s *SSH) RunLoginShells(ctx context.Context, checks []LoginCheck, onResult func(check, shell int, r Result, err error)) error {
	s.wireMu.Lock()
	w, hasPy3, changed := s.wire, s.hasPy3, s.connChanged
	s.wireMu.Unlock()
	if w == nil && hasPy3 {
		// After Reconnect: open the new connection now, with its worker.
		if _, err := s.directAttachArgs(ctx); err != nil {
			return err
		}
		s.wireMu.Lock()
		w, changed = s.wire, s.connChanged
		s.wireMu.Unlock()
	}
	if w == nil || !w.LoginShells() {
		return nil
	}
	var items []LoginItem
	for i, c := range checks {
		if c.NewConnection && changed {
			continue
		}
		it := LoginItem{Key: strconv.Itoa(i), Plain: loginCommand(c.Script, false), TimeoutMS: c.Timeout.Milliseconds(), StopOnFail: c.StopOnFail, NewConn: c.NewConnection}
		if c.Interactive {
			it.TTY = loginCommand(c.Script, true)
		}
		items = append(items, it)
	}
	if len(items) == 0 {
		return nil
	}
	err := w.CallStream(ctx, WireReq{Op: "login_shells", Items: items, Term: shellTerm}, func(resp WireResp) {
		key, shell, _ := strings.Cut(resp.SpecKey, ":")
		i, aerr := strconv.Atoi(key)
		if aerr != nil || i < 0 || i >= len(checks) || resp.SpecResp == nil {
			return
		}
		c := Cmd{Script: checks[i].Script, LoginShell: true, Interactive: shell == "tty", Timeout: checks[i].Timeout, Label: checks[i].Label}
		sr := *resp.SpecResp
		out, _ := base64.StdEncoding.DecodeString(sr.StdoutB64)
		errOut, _ := base64.StdEncoding.DecodeString(sr.StderrB64)
		r := Result{Stdout: out, Stderr: errOut, Code: sr.Code, Duration: time.Duration(sr.DurationMS) * time.Millisecond}
		k := 0
		if c.Interactive {
			r.Stdout, k = ttyOutput(r.Stdout), 1
		}
		var rerr error
		switch {
		case sr.TimedOut:
			rerr = fmt.Errorf("command on %s stopped after the timeout: %w", s.Machine, context.DeadlineExceeded)
		case sr.Err != "":
			rerr = errors.New(sr.Err)
		}
		s.observe(c, r, rerr)
		onResult(i, k, r, rerr)
	})
	if err != nil && !IsConnError(err) && ctx.Err() == nil {
		// The worker could not run the rest: the caller uses SSH sessions.
		return nil
	}
	return err
}
