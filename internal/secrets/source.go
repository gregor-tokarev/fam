package secrets

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// commandTimeout is the time that the secrets command has.
const commandTimeout = 60 * time.Second

// FromCommand runs argv in dir, without a shell, and reads the `NAME=value` lines that it prints.
// Errors name only the program: the arguments, stdout, and stderr can contain a secret.
func FromCommand(ctx context.Context, argv []string, dir string) ([]Secret, error) {
	if len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
		return nil, errors.New("the secrets command has no program")
	}
	name := argv[0]
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, argv[1:]...)
	cmd.Dir = dir
	// The command gets its own process group, so that the timeout also stops its children.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	err := cmd.Run()
	var exit *exec.ExitError
	switch {
	case err != nil && ctx.Err() == context.DeadlineExceeded:
		return nil, fmt.Errorf("the secrets command %s did not end in %s. It cannot ask for input: sign in before you run FAM", name, commandTimeout)
	case errors.As(err, &exit) && exit.ExitCode() >= 0:
		return nil, fmt.Errorf("the secrets command %s failed with exit code %d. FAM hides its output, because it can contain secrets. Run the command yourself in the project folder to see the error", name, exit.ExitCode())
	case err != nil:
		return nil, fmt.Errorf("the secrets command %s: %w", name, err)
	}
	list, err := Parse(stdout.Bytes())
	if err != nil {
		return nil, fmt.Errorf("the output of the secrets command %s: %w", name, err)
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("the secrets command %s printed no secrets. It must print NAME=value lines", name)
	}
	return list, nil
}

// FromEnvironment reads the variables in names. An empty variable counts as missing: CI systems
// set an unknown secret to an empty value. With namesOnly, a missing variable is not an error.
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
		v, _ := lookup(name)
		if v == "" {
			missing = append(missing, name)
		}
		if !SafeValue(v) {
			return nil, fmt.Errorf("the value of the environment variable %s contains a control character or a new line. FAM cannot write it safely", name)
		}
		out = append(out, Secret{Name: name, Value: v})
	}
	if len(missing) > 0 && !namesOnly {
		return nil, fmt.Errorf("the secrets need environment variables that are not set or are empty: %s", strings.Join(missing, ", "))
	}
	return out, nil
}
