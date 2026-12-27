package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/gregor-tokarev/fam/internal/engine"
	"github.com/gregor-tokarev/fam/internal/output"
	"github.com/gregor-tokarev/fam/internal/progress"
	"github.com/gregor-tokarev/fam/internal/runlog"
	"github.com/gregor-tokarev/fam/internal/sudo"
)

// addRunCommands adds plan, apply, and verify.
func addRunCommands(root *cobra.Command, opts *Options) {
	pf := root.PersistentFlags()
	pf.StringVar(&opts.InstructionsDir, "instructions", "", "instructions directory (default <base>/instructions)")
	for _, c := range []struct {
		mode  engine.Mode
		short string
	}{
		{engine.ModePlan, "Show the changes. Change nothing."},
		{engine.ModeApply, "Apply the changes and verify. There is no confirmation prompt."},
		{engine.ModeVerify, "Run the verify scripts only"},
	} {
		mode := c.mode
		cmd := &cobra.Command{
			Use:   string(mode),
			Short: c.short,
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, _ []string) error {
				return runMode(cmd, opts, mode)
			},
		}
		cmd.Flags().BoolVar(&opts.NoProgress, "no-progress", false, "do not show the progress on stderr")
		cmd.Flags().BoolVar(&opts.RefreshSecrets, "refresh-secrets", false, "read the secrets from Infisical, also when the cache is fresh")
		cmd.Flags().BoolVar(&opts.Verbose, "verbose", false, "show every task and check, not only the changes and the problems")
		if mode == engine.ModeApply {
			cmd.Flags().BoolVar(&opts.Update, "update", false, "run the update command of each package, also when the verify scripts of its bundle pass")
		}
		root.AddCommand(cmd)
	}
}

func runMode(cmd *cobra.Command, opts *Options, mode engine.Mode) error {
	if err := opts.resolve(); err != nil {
		return err
	}
	proj := &engine.Project{Base: opts.Base, ConfigPath: opts.Config, InstructionsDir: opts.InstructionsDir}
	if proj.InstructionsDir == "" {
		proj.InstructionsDir = filepath.Join(opts.Base, "instructions")
	}
	src := &sudo.Source{PasswordFile: opts.SudoPasswordFile}
	var rep *progress.Reporter
	if !opts.NoProgress {
		rep = newReporter(opts.JSON || opts.TOON)
		defer rep.Stop()
	}
	sudoPassword := func(ctx context.Context) ([]byte, error) {
		// The password prompt must not mix with the live lines.
		resume := rep.Pause()
		defer resume()
		return src.Password(ctx)
	}
	runID := time.Now().UTC().Format("20060102T150405Z") + fmt.Sprintf("-%s-%d", mode, os.Getpid())
	eo := engine.Options{
		Mode:           mode,
		Project:        proj,
		Machines:       opts.Machines,
		Serial:         opts.Serial,
		SSHConfig:      opts.SSHConfig,
		SudoPassword:   sudoPassword,
		Progress:       progressWriter(rep),
		Reporter:       rep,
		RunID:          runID,
		RefreshSecrets: opts.RefreshSecrets,
		Update:         opts.Update,
		Diff:           mode == engine.ModePlan && !opts.JSON && !opts.TOON,
	}
	log, logErr := runlog.Open(runID)
	if logErr == nil {
		defer func() {
			if err := log.Close(); err != nil {
				fmt.Fprintf(os.Stderr, "fam: the run log %s is not complete: %v\n", log.Path(), err)
			}
		}()
		eo.Observer = log.Observer()
		eo.LogDir = filepath.Dir(log.Path())
		eo.OnRedactor = log.SetRedactor
	} else {
		fmt.Fprintf(os.Stderr, "fam: no run log: %v\n", logErr)
	}
	res := engine.Run(cmd.Context(), eo)
	rep.Stop()
	if logErr == nil {
		res.LogFile = log.Path()
		log.Result(res)
	}
	format := output.Text
	switch {
	case opts.JSON:
		format = output.JSON
	case opts.TOON:
		format = output.TOON
	}
	out := cmd.OutOrStdout()
	if format == output.Text && !opts.Verbose {
		output.WriteShort(out, res, useColor())
	} else if err := output.Write(out, res, format, useColor()); err != nil {
		return err
	}
	if !res.OK {
		return ExitError{Code: 1}
	}
	return nil
}

// useColor is true when stdout is a terminal that shows colors.
func useColor() bool {
	return term.IsTerminal(int(os.Stdout.Fd())) && os.Getenv("TERM") != "dumb" && os.Getenv("NO_COLOR") == ""
}

// newReporter shows live lines when stderr is a terminal, and plain lines in other cases.
// With JSON or TOON output and no terminal, it returns nil: a program reads the output, and
// often reads stderr together with stdout.
func newReporter(machineOutput bool) *progress.Reporter {
	fd := int(os.Stderr.Fd())
	tty := term.IsTerminal(fd)
	if machineOutput && !tty {
		return nil
	}
	live := tty && os.Getenv("TERM") != "dumb" && os.Getenv("CI") == ""
	return progress.New(os.Stderr, live, func() (int, int) {
		w, h, err := term.GetSize(fd)
		if err != nil {
			return 0, 0
		}
		return w, h
	})
}

func progressWriter(rep *progress.Reporter) io.Writer {
	// --no-progress also hides the download messages.
	if rep == nil {
		return io.Discard
	}
	return rep
}
