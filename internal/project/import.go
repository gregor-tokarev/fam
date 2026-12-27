package project

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/gregor-tokarev/fam/internal/engine"
	"github.com/gregor-tokarev/fam/internal/schema"
)

// CheckEmpty stops when base has files. An import must not mix with files that it did not write.
func CheckEmpty(base string) error {
	entries, err := os.ReadDir(base)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, e := range entries {
		if e.Name() != ".git" {
			return fmt.Errorf("%s is not empty (it has %s). `fam import` writes a new project: give it a new folder, for example `fam import my-fleet`", base, e.Name())
		}
	}
	return nil
}

// Import writes the project that describes what FAM found on this machine. It makes the project in
// a temporary folder, then creates each file in base only when no file has its name.
func Import(base string, im *engine.Import) ([]string, error) {
	tmp, err := os.MkdirTemp("", "fam-import-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	written, err := importTree(tmp, im)
	if err != nil {
		return nil, err
	}
	if err := CheckEmpty(base); err != nil {
		return nil, err
	}
	return written, filepath.WalkDir(tmp, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(tmp, p)
		if err != nil {
			return err
		}
		dst := filepath.Join(base, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fi.Mode().Perm())
		if errors.Is(err, fs.ErrExist) {
			return fmt.Errorf("another program created %s during the import. FAM did not change it, so the project is not complete. Import into a new folder", dst)
		}
		if err != nil {
			return err
		}
		if _, err := f.Write(data); err != nil {
			f.Close()
			return err
		}
		return f.Close()
	})
}

func importTree(base string, im *engine.Import) ([]string, error) {
	files := []struct{ name, text string }{
		{"config.pkl", importConfig(im)},
		{"machines.pkl", strings.Replace(machinesPkl, `["cockpit"]`, fmt.Sprintf("[%q]", im.Machine), 1)},
		{"agents.pkl", agentsPkl(im.Agents)},
		{"instructions/AGENTS.md", im.Shared},
		{".gitignore", ""},
	}
	if im.Claude != "" {
		files = append(files, struct{ name, text string }{"instructions/CLAUDE.md", im.Claude})
	}
	if len(im.Skills) > 0 {
		files = append(files, struct{ name, text string }{"bundles/my-skills.pkl", importSkills(im)})
	}
	var written []string
	for _, f := range files {
		p := filepath.Join(base, f.name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return written, err
		}
		if err := os.WriteFile(p, []byte(f.text), 0o644); err != nil {
			return written, err
		}
		written = append(written, f.name)
	}
	for _, s := range im.Skills {
		if err := s.Write(filepath.Join(base, "skills", s.Name)); err != nil {
			return written, err
		}
		written = append(written, "skills/"+s.Name)
	}
	if err := pinPackage(base); err != nil {
		return written, err
	}
	return append(written, schema.ProjectFile, schema.DepsFile, "AGENTS.md"), nil
}

func importConfig(im *engine.Import) string {
	var b strings.Builder
	b.WriteString("amends \"@fam/Config.pkl\"\nimport \"@fam/std.pkl\"\n\n")
	fmt.Fprintf(&b, "// Bundles for every machine. `fam import` found them on %s.\nbundles {\n", im.Machine)
	names := []string{}
	for _, u := range im.Bundles {
		fmt.Fprintf(&b, "  %s\n", u.Call)
		names = append(names, u.Secrets...)
	}
	if len(im.Skills) > 0 {
		b.WriteString("  import(\"bundles/my-skills.pkl\")\n")
	}
	b.WriteString("}\n\nmachines = import(\"machines.pkl\").machines\nagents = import(\"agents.pkl\").agents\n\n")
	if len(names) > 0 {
		fmt.Fprintf(&b, "// The bundles want these secrets: %s.\n", strings.Join(names, ", "))
	}
	b.WriteString("// Keep the values in a file with mode 0600 outside this project, with NAME=value lines:\n")
	b.WriteString("// secrets { file = \"~/.config/fam-secrets/secrets.env\" }\n\n")
	b.WriteString("// The commented worker in machines.pkl has the tag \"worker\". Its bundles go here.\ntags {\n  [\"worker\"] {}\n}\n")
	return b.String()
}

func importSkills(im *engine.Import) string {
	var b strings.Builder
	fmt.Fprintf(&b, "// The skills that `fam import` copied from %s.\n", im.Machine)
	b.WriteString("amends \"@fam/Bundle.pkl\"\nimport \"@fam/tasks.pkl\" as fam\n\nname = \"" + engine.ImportSkillsBundle + "\"\n\ntasks {\n")
	for _, s := range im.Skills {
		// A folder with the name "skill" would get the name of the bundle.
		name := ""
		if s.Name == "skill" {
			name = "; name = \"skill\""
		}
		fmt.Fprintf(&b, "  new fam.AgentSkill { source = \"../skills/%s\"%s }\n", s.Name, name)
	}
	b.WriteString("}\n")
	return b.String()
}
