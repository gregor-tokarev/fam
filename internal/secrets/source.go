package secrets

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

// commandTimeout is the time that the secrets command has.
const commandTimeout = 60 * time.Second

// maxOutput is the size of the output that FAM accepts from the secrets command.
const maxOutput = 1 << 20

var errTooMuchOutput = errors.New("too much output")

// limitedOutput keeps the output of the command, and calls stop when it is larger than maxOutput.
// The buffer is not embedded: io.Copy would use its ReadFrom and not this Write.
type limitedOutput struct {
	buf  bytes.Buffer
	stop func()
}

func (o *limitedOutput) Write(p []byte) (int, error) {
	if o.buf.Len()+len(p) > maxOutput {
		o.stop()
		return 0, errTooMuchOutput
	}
	return o.buf.Write(p)
}

// CheckCommand stops on a command without a program.
func CheckCommand(argv []string) error {
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return errors.New("the first element of the secrets command is empty. It must be the program")
	}
	return nil
}

// FromCommand runs argv in dir, without a shell, and reads the `NAME="value"` lines that it prints.
// Errors name only the program: the arguments, stdout, and stderr can contain a secret.
func FromCommand(ctx context.Context, argv []string, dir string) ([]Secret, error) {
	if err := CheckCommand(argv); err != nil {
		return nil, err
	}
	name := argv[0]
	// The signals of the terminal do not reach the command in its own session: FAM stops it.
	signals := []os.Signal{os.Interrupt, syscall.SIGTERM}
	// With nohup, FAM continues when the terminal closes.
	if !signal.Ignored(syscall.SIGHUP) {
		signals = append(signals, syscall.SIGHUP)
	}
	sigCtx, stop := signal.NotifyContext(ctx, signals...)
	defer stop()
	outCtx, stopOutput := context.WithCancelCause(sigCtx)
	defer stopOutput(nil)
	ctx, cancel := context.WithTimeout(outCtx, commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, argv[1:]...)
	cmd.Dir = dir
	// The command gets its own session. It is also a process group, so FAM can stop the children.
	// It has no terminal, so a command that opens /dev/tty to ask for input fails at once.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	stdout := &limitedOutput{stop: func() { stopOutput(errTooMuchOutput) }}
	cmd.Stdout = stdout
	err := cmd.Run()
	if ctx.Err() != nil && cmd.Process != nil {
		// cmd.Cancel does not run when the command has already ended. Its children can still run.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	var exit *exec.ExitError
	switch {
	case sigCtx.Err() != nil:
		return nil, fmt.Errorf("FAM was interrupted and stopped the secrets command %s", name)
	case context.Cause(ctx) == errTooMuchOutput:
		return nil, fmt.Errorf("the secrets command %s printed more than 1 MiB, so FAM stopped it. It must print only NAME=\"value\" lines", name)
	case err != nil && ctx.Err() == context.DeadlineExceeded:
		return nil, fmt.Errorf("the secrets command %s did not end in %s. It has no terminal and cannot ask for input: sign in before you run FAM", name, commandTimeout)
	case errors.As(err, &exit) && exit.ExitCode() >= 0:
		return nil, fmt.Errorf("the secrets command %s failed with exit code %d. FAM hides its output, because it can contain secrets. Run the command yourself in the project folder to see the error. If it works there, it probably asks for input: FAM gives it no terminal", name, exit.ExitCode())
	case errors.Is(err, exec.ErrWaitDelay):
		return nil, fmt.Errorf("the secrets command %s ended, but a process that it started in the background still holds its output. Send the output of that process to /dev/null", name)
	case err != nil:
		return nil, fmt.Errorf("the secrets command %s: %w", name, err)
	}
	list, err := parse(stdout.buf.Bytes(), quoted)
	if err != nil {
		return nil, fmt.Errorf("the output of the secrets command %s: %w", name, err)
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("the secrets command %s printed no secrets. It must print NAME=\"value\" lines", name)
	}
	return list, nil
}

// FromEnvironment reads the variables in names. An empty variable counts as missing: CI systems
// set an unknown secret to an empty value. With namesOnly, FAM does not read the variables.
func FromEnvironment(names []string, lookup func(string) (string, bool), namesOnly bool) ([]Secret, error) {
	var out []Secret
	var missing []string
	seen := map[string]bool{}
	for i, name := range names {
		if !ValidName(name) {
			// Do not show it: it can be NAME=value by mistake.
			return nil, fmt.Errorf("entry %d of the secrets environment is not a valid variable name. List only names, without values", i+1)
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		if namesOnly {
			out = append(out, Secret{Name: name})
			continue
		}
		v, _ := lookup(name)
		if v == "" {
			missing = append(missing, name)
		}
		if !SafeValue(v) {
			return nil, fmt.Errorf("the value of the environment variable %s contains a control character or a new line. FAM cannot write it safely", name)
		}
		out = append(out, Secret{Name: name, Value: v})
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("the secrets need environment variables that are not set or are empty: %s", strings.Join(missing, ", "))
	}
	return out, nil
}
