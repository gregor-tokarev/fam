package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/gregor-tokarev/fam/internal/engine"
	"github.com/gregor-tokarev/fam/internal/facts"
	"github.com/gregor-tokarev/fam/internal/output"
	"github.com/gregor-tokarev/fam/internal/pklbin"
	"github.com/gregor-tokarev/fam/internal/project"
	"github.com/gregor-tokarev/fam/internal/stdlib"
	"github.com/gregor-tokarev/fam/internal/transport"
	"github.com/spf13/cobra"
)

// importReport is the result of `fam import`. It has names only, no content of files.
type importReport struct {
	Base         string                `json:"base"`
	Machine      string                `json:"machine"`
	Agents       []string              `json:"agents"`
	Bundles      []engine.ImportBundle `json:"bundles"`
	Skills       []string              `json:"skills"`
	Instructions []string              `json:"instructions"`
	Gaps         []engine.ImportGap    `json:"notImported"`
	Effects      []string              `json:"firstApply"`
	Managed      engine.ImportManaged  `json:"managed"`
	Files        []string              `json:"files"`
}

func importCmd(o *Options) *cobra.Command {
	return &cobra.Command{
		Use:   "import [dir]",
		Short: "Create a project that describes this machine as it is. Change nothing on the machine.",
		Example: `  fam import my-fleet   # in my-fleet, created when missing
  fam import            # in the current folder, which must be empty`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 {
				if cmd.Flags().Changed("base") {
					return fmt.Errorf("use the folder %s or --base, not both", args[0])
				}
				o.Base = args[0]
			}
			if err := o.resolve(); err != nil {
				return err
			}
			if err := project.CheckEmpty(o.Base); err != nil {
				return err
			}
			rep := newReporter(o.JSON || o.TOON)
			defer rep.Stop()
			// Show the download of the pinned pkl on the first run of FAM.
			if _, err := pklbin.Path(cmd.Context(), progressWriter(rep)); err != nil {
				return err
			}
			rep.Step("reading this machine")
			im, err := engine.ScanMachine(cmd.Context(), importCandidates)
			if err != nil {
				return err
			}
			files, err := project.Import(o.Base, im)
			if err != nil {
				return err
			}
			rep.Stop()
			r := importReport{Base: o.Base, Machine: im.Machine, Agents: append([]string{}, im.Agents...), Bundles: append([]engine.ImportBundle{}, im.Bundles...),
				Skills: []string{}, Instructions: []string{}, Gaps: append([]engine.ImportGap{}, im.Gaps...), Effects: append([]string{}, im.Effects...), Managed: im.Managed, Files: files}
			for _, s := range im.Skills {
				r.Skills = append(r.Skills, s.Name)
			}
			if im.Shared != "" {
				r.Instructions = append(r.Instructions, "AGENTS.md (every agent)")
			}
			if im.Claude != "" {
				r.Instructions = append(r.Instructions, "CLAUDE.md (only Claude)")
			}
			return output.WriteValue(cmd.OutOrStdout(), r, o.format(), func() { writeImport(cmd.OutOrStdout(), r) })
		},
	}
}

// importCandidates returns the standard bundles. Languages come first: tools of other groups can
// need them on a new machine.
func importCandidates(ctx context.Context, f facts.Facts) ([]engine.ImportCandidate, error) {
	groups, err := stdlib.Read(ctx, f)
	if err != nil {
		return nil, err
	}
	var first, rest []engine.ImportCandidate
	for _, g := range groups {
		for _, e := range g.Bundles {
			c := engine.ImportCandidate{Call: "std." + g.Name + "." + e.Name + "()", Bundle: e.Bundle}
			if g.Name == "languages" {
				first = append(first, c)
			} else {
				rest = append(rest, c)
			}
		}
	}
	return append(first, rest...), nil
}

func writeImport(w io.Writer, r importReport) {
	fmt.Fprintf(w, "Created a FAM project for %s in %s. Nothing on the machine changed.\n\nFound:\n", r.Machine, r.Base)
	var calls, wanted []string
	for _, b := range r.Bundles {
		calls = append(calls, b.Call)
		wanted = append(wanted, b.Secrets...)
	}
	for _, row := range []struct {
		name  string
		items []string
	}{{"agents", r.Agents}, {"bundles", calls}, {"skills", r.Skills}, {"instructions", r.Instructions}} {
		items := joinNames(row.items)
		if items == "" {
			items = "none"
		}
		fmt.Fprintf(w, "  %-13s %s\n", row.name, items)
	}
	fmt.Fprintln(w, "\nNot in the project:")
	for _, g := range r.Gaps {
		fmt.Fprintf(w, "  %s: %s\n", g.Name, g.Reason)
	}
	fmt.Fprintln(w, "  FAM did not look for: other packages, services, shell files, MCP servers, and subagents.")
	if len(wanted) > 0 {
		fmt.Fprintf(w, "\nThe bundles want these secrets: %s. FAM read no values. See `secrets` in config.pkl.\n", joinNames(wanted))
	}
	if len(r.Effects) > 0 {
		fmt.Fprintln(w, "\nThe first `fam apply` changes these things that you made:")
		for _, e := range r.Effects {
			fmt.Fprintf(w, "  It %s.\n", e)
		}
	}
	if m := r.Managed; m.Found {
		fmt.Fprintln(w, "\nWarning: another FAM project already manages this machine. Keep using that project.")
		fmt.Fprintln(w, "Do not apply the new project here, unless you want it to replace the other one. The first `fam apply`:")
		if len(m.Bundles) > 0 {
			fmt.Fprintf(w, "  removes what FAM installed for these bundles of the other project (files, links, settings, packages, services): %s\n", joinNames(m.Bundles))
		}
		if len(m.Left) > 0 {
			fmt.Fprintf(w, "  leaves what is on the machine for these bundles, because FAM cannot tell that it made it: %s\n", joinNames(m.Left))
		}
		if len(m.Shared) > 0 {
			fmt.Fprintf(w, "  takes over these bundles, because the new project also has them: %s\n", joinNames(m.Shared))
		}
		if len(m.Skills) > 0 {
			fmt.Fprintf(w, "  removes these skills of the other project: %s\n", joinNames(m.Skills))
		}
		if m.Secrets {
			fmt.Fprintln(w, "  removes ~/.config/fam/secrets.env, because the new project has no `secrets`")
		}
		fmt.Fprintln(w, "  replaces the variables and the instructions of the other project")
		fmt.Fprintln(w, "`fam plan` shows each removal and changes nothing.")
	}
	fmt.Fprintln(w, "\nLook at the files before you publish or share this project: FAM finds only common forms of secrets.")
	cd := ""
	if cwd, err := os.Getwd(); err != nil || cwd != r.Base {
		dir := r.Base
		if rel, err := filepath.Rel(cwd, r.Base); err == nil && !strings.HasPrefix(rel, "..") {
			dir = rel
		}
		cd = "cd " + transport.Quote(dir) + " && "
	}
	fmt.Fprintf(w, "\nNext: %sfam check && fam plan\n", cd)
	fmt.Fprintln(w, "The plan changes nothing. It lists every change of an apply, also the files that FAM adds for itself.")
}
