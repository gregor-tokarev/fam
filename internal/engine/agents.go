package engine

import (
	"fmt"
	"strings"

	"github.com/gregor-tokarev/fam/internal/config"
	"github.com/gregor-tokarev/fam/internal/transport"
)

// agentDef holds the paths and the official install and update methods of one agent.
//
// Claude Code: https://code.claude.com/docs/en/setup — native installer into ~/.local/bin,
// `claude update`, `claude install <version>`; Homebrew installs update with
// `brew upgrade --cask claude-code`; npm installs with `npm install -g @anthropic-ai/claude-code@latest`.
// DISABLE_AUTOUPDATER=1 in the settings env keeps a pinned version.
//
// Codex: https://developers.openai.com/codex/cli — standalone installer into ~/.local/bin; the same
// command updates it; `--release <version>` pins it. Homebrew: `brew upgrade --cask codex`;
// npm: `npm install -g @openai/codex@latest`.
//
// Antigravity CLI: https://antigravity.google/product/antigravity-cli — installer into
// ~/.local/bin/agy, which updates itself, and `agy update`. Homebrew: `brew upgrade --cask
// antigravity-cli`. The installer gives only the latest version, so FAM cannot pin one.
//
// Gemini CLI: https://github.com/google-gemini/gemini-cli — `npm install -g @google/gemini-cli`
// (Node.js 20 or later), the same command with a version updates or pins it.
//
// OpenCode: https://opencode.ai/docs/ — installer into ~/.opencode/bin, `--version <version>` pins
// it. `opencode upgrade [version]` finds the install method itself (installer, npm, Homebrew, …).
type agentDef struct {
	binary     string
	settings   string
	format     string
	install    func(version string) string
	update     func(version string) string
	versionCmd string
	// path is a PATH entry for an agent that does not install into ~/.local/bin. It comes first in
	// PATH, so that another copy does not hide a pinned version.
	path string
	// afterBundles is true when the agent needs a program that a bundle can install (Node.js).
	afterBundles bool
	// settingsBase are settings that the agent always needs. The user settings win.
	settingsBase func() *omap
	// pinSettings are settings that keep a pinned version (no automatic update).
	pinSettings func(version string) *omap
	// noPin is true when the official installer gives only the latest version.
	noPin bool
	// links are the links that let the agent find the instructions and the skills, when the
	// instructions section does not make them for every machine.
	links []agentLink
	// skills is a folder of the agent for skills of the user, relative to the home folder. The agent
	// also reads ~/.agents/skills. Only `fam import` uses it.
	skills string
}

// agentLink is a link from a path of the agent to a file or folder that FAM manages.
type agentLink struct {
	path, target string
}

// download runs an installer script only after a complete download. `curl … | sh` would
// run an empty script with exit code 0 when the download fails.
func download(url, runner, args string) string {
	return fmt.Sprintf(`t=$(mktemp "${TMPDIR:-/tmp}/fam-installer.XXXXXX") || exit 1
if ! curl -fsSL %s -o "$t"; then rm -f "$t"; echo "download of %s failed" >&2; exit 1; fi
%s "$t"%s; rc=$?; rm -f "$t"; exit $rc`, transport.Quote(url), url, runner, args)
}

// installMethod finds how the binary was installed: npm (any node_modules path, also under
// Homebrew), a Homebrew cask (with its name, for example claude-code@latest), a Homebrew
// formula, an OS package (apk, dpkg, rpm: the signed Anthropic repositories), or the native installer.
func installMethod(bin string) string {
	return fmt.Sprintf(`p=$(command -v %[1]s); r=$(readlink -f "$p" 2>/dev/null || echo "$p")
cask=$(printf '%%s\n' "$r" | sed -n 's|.*/Caskroom/\([^/]*\)/.*|\1|p')
formula=$(printf '%%s\n' "$r" | sed -n 's|.*/Cellar/\([^/]*\)/.*|\1|p')
case "$r" in
  */node_modules/*) m=npm ;;
  *) if [ -n "$cask" ]; then m=cask; elif [ -n "$formula" ]; then m=formula
     elif case "$r" in "$HOME"/*) true ;; *) false ;; esac; then m=native # no OS package is in a home folder
     elif command -v apk >/dev/null 2>&1 && apk info --who-owns "$r" >/dev/null 2>&1; then m=apk
     elif command -v dpkg >/dev/null 2>&1 && dpkg -S "$r" >/dev/null 2>&1; then m=dpkg
     elif command -v rpm >/dev/null 2>&1 && rpm -qf "$r" >/dev/null 2>&1; then m=rpm
     else m=native; fi ;;
esac`, bin)
}

// installMethodTools gives the program that updates an agent for each method of installMethod. A
// native install updates itself.
var installMethodTools = map[string]string{"npm": "npm", "cask": "brew", "formula": "brew", "apk": "apk", "dpkg": "dpkg", "rpm": "rpm"}

var agentDefs = map[string]agentDef{
	"claude": {
		binary:   "claude",
		settings: "~/.claude/settings.json",
		format:   "json",
		install: func(v string) string {
			if v != "" {
				return download("https://claude.ai/install.sh", "bash", " "+transport.Quote(v))
			}
			return download("https://claude.ai/install.sh", "bash", "")
		},
		update: func(v string) string {
			if v != "" {
				return fmt.Sprintf(`cur=$(claude --version 2>/dev/null | awk '{print $1}'); [ "$cur" = %[1]s ] || claude install %[1]s`, transport.Quote(v))
			}
			return installMethod("claude") + `
case "$m" in
  cask) brew upgrade --cask "$cask" ;;
  formula) brew upgrade "$formula" ;;
  npm) npm install -g @anthropic-ai/claude-code@latest ;;
  apk) echo "FAM-ROOT: apk update && apk upgrade claude-code"; exit 42 ;;
  dpkg) echo "FAM-ROOT: apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --only-upgrade claude-code"; exit 42 ;;
  rpm) echo "FAM-ROOT: dnf upgrade -y claude-code"; exit 42 ;;
  *) claude update ;;
esac`
		},
		versionCmd: "claude --version",
		pinSettings: func(string) *omap {
			env := newOmap()
			env.set("DISABLE_AUTOUPDATER", "1")
			m := newOmap()
			m.set("env", env)
			return m
		},
	},
	"codex": {
		binary:   "codex",
		settings: "~/.codex/config.toml",
		format:   "toml",
		install: func(v string) string {
			args := ""
			if v != "" {
				args = " --release " + transport.Quote(v)
			}
			return "CODEX_NON_INTERACTIVE=1; export CODEX_NON_INTERACTIVE\n" + download("https://chatgpt.com/codex/install.sh", "sh", args)
		},
		update: func(v string) string {
			if v != "" {
				// Always run the installer with the pinned release: it also resets the update
				// settings of an earlier standalone install. The version does not change, so the
				// result stays "unchanged".
				return "CODEX_NON_INTERACTIVE=1; export CODEX_NON_INTERACTIVE\n" + download("https://chatgpt.com/codex/install.sh", "sh", " --release "+transport.Quote(v))
			}
			// The official update method of the standalone install is the install command again.
			return installMethod("codex") + `
case "$m" in
  cask) brew upgrade --cask "$cask" ;;
  formula) brew upgrade "$formula" ;;
  npm) npm install -g @openai/codex@latest ;;
  *) CODEX_NON_INTERACTIVE=1; export CODEX_NON_INTERACTIVE
` + download("https://chatgpt.com/codex/install.sh", "sh", "") + ` ;;
esac`
		},
		versionCmd: "codex --version",
		pinSettings: func(string) *omap {
			m := newOmap()
			m.set("check_for_update_on_startup", false)
			return m
		},
	},
	"antigravity": {
		binary:   "agy",
		settings: "~/.gemini/antigravity-cli/settings.json",
		format:   "json",
		install: func(string) string {
			return download("https://antigravity.google/cli/install.sh", "bash", "")
		},
		// The Homebrew cask installs a wrapper script, not a link into the Caskroom, so
		// installMethod cannot find it.
		update: func(string) string {
			return `if command -v brew >/dev/null 2>&1 && brew list --cask antigravity-cli >/dev/null 2>&1; then
  brew upgrade --cask antigravity-cli
else
  agy update
fi`
		},
		versionCmd: "agy --version",
		noPin:      true,
		links: []agentLink{
			// agy reads ~/.gemini/AGENTS.md and ~/.gemini/GEMINI.md. Gemini CLI also reads
			// GEMINI.md, so FAM uses AGENTS.md.
			{path: "~/.gemini/AGENTS.md", target: "~/.agents/AGENTS.md"},
			// The global skills folder of the Antigravity CLI and app.
			{path: "~/.gemini/config/skills", target: "~/" + agentsSkills},
		},
	},
	"gemini": {
		binary:       "gemini",
		settings:     "~/.gemini/settings.json",
		format:       "json-comments",
		afterBundles: true,
		install:      geminiInstall,
		update:       geminiInstall,
		versionCmd:   "gemini --version",
		// Gemini CLI reads only GEMINI.md by default, and it writes its memories to the first name.
		// With AGENTS.md as the second name, it reads the link that the Antigravity CLI also uses,
		// and it never writes to the instructions of the fleet.
		settingsBase: func() *omap {
			context := newOmap()
			context.set("fileName", []any{"GEMINI.md", "AGENTS.md"})
			m := newOmap()
			m.set("context", context)
			return m
		},
		pinSettings: func(string) *omap {
			general := newOmap()
			general.set("enableAutoUpdate", false)
			m := newOmap()
			m.set("general", general)
			return m
		},
		// Gemini CLI reads ~/.agents/skills.
		links:  []agentLink{{path: "~/.gemini/AGENTS.md", target: "~/.agents/AGENTS.md"}},
		skills: ".gemini/skills",
	},
	"opencode": {
		binary:   "opencode",
		settings: "~/.config/opencode/opencode.json",
		format:   "jsonc",
		path:     "~/.opencode/bin",
		install: func(v string) string {
			args := " --no-modify-path"
			if v != "" {
				args += " --version " + transport.Quote(v)
			}
			return download("https://opencode.ai/v2/install", "bash", args)
		},
		// installMethod only tells FAM which package manager the update uses.
		update: func(v string) string {
			if v != "" {
				v = " " + transport.Quote(v)
			}
			return installMethod("opencode") + "\nopencode upgrade" + v
		},
		versionCmd: "opencode --version",
		// In OpenCode 2, `update` wins over the old name. OpenCode 1 knows only the old name.
		pinSettings: func(v string) *omap {
			m := newOmap()
			if v = strings.TrimPrefix(v, "v"); strings.HasPrefix(v, "1.") || strings.HasPrefix(v, "0.") {
				m.set("autoupdate", false)
			} else {
				m.set("update", "disable")
			}
			return m
		},
		// OpenCode reads ~/.agents/skills. Without this link it reads ~/.claude/CLAUDE.md.
		links:  []agentLink{{path: "~/.config/opencode/AGENTS.md", target: "~/.agents/AGENTS.md"}},
		skills: ".config/opencode/skills",
	},
}

// agentPackages are the packages that install the program of an agent, by program. The name of the
// program is often not the name of the package.
var agentPackages = map[string][]string{
	"claude":   {"@anthropic-ai/claude-code", "claude-code"},
	"codex":    {"@openai/codex"},
	"agy":      {"antigravity-cli"},
	"gemini":   {"@google/gemini-cli", "gemini-cli"},
	"opencode": {"opencode-ai"},
}

func geminiInstall(v string) string {
	if v == "" {
		v = "latest"
	}
	// npm does not replace the program of the Homebrew formula, which Homebrew disabled in December 2026.
	return `p=$(command -v gemini); case "$(readlink -f "$p" 2>/dev/null || readlink "$p")" in
  */Cellar/gemini-cli/*) echo "Homebrew installed Gemini CLI, and its formula gets no updates. Run: brew uninstall gemini-cli. Then run fam apply again." >&2; exit 1 ;;
esac
npm install -g ` + transport.Quote("@google/gemini-cli@"+v)
}

// agentsSections returns the agents that install before the bundles and those that install after them.
func agentsSections(env *Env, spec *config.Spec) (before, after Section, err error) {
	before, after = Section{Name: "agents"}, Section{Name: "agents"}
	linked := map[string]bool{}
	for _, a := range spec.Agents {
		def, ok := agentDefs[a.Name]
		if !ok {
			continue
		}
		sec := &before
		if def.afterBundles {
			sec = &after
		}
		g := base{group: "agent " + a.Name}
		v := ""
		if a.Agent.Version != nil {
			v = *a.Agent.Version
		}
		if v != "" && def.noPin {
			return before, after, fmt.Errorf("agent %s: FAM cannot pin a version, because its installer gives only the latest version. Remove `version`", a.Name)
		}
		pt := &PackageTask{base: g, Binary: def.binary, Install: def.install(v), UpdateSh: def.update(v), VersionCmd: def.versionCmd, Pin: v, Dir: def.path}
		if strings.HasPrefix(pt.UpdateSh, installMethod(def.binary)) {
			pt.MethodSh = installMethod(def.binary) + "\nprintf '%s\\n' \"$m\""
		}
		sec.Tasks = append(sec.Tasks, pt)
		settings := newOmap()
		vals, err := fromPkl(a.Agent.Settings)
		if err != nil {
			return before, after, fmt.Errorf("the settings of agent %s: %w", a.Name, err)
		}
		switch m := vals.(type) {
		case *omap:
			settings = m
		case nil:
		default:
			return before, after, fmt.Errorf("the settings of agent %s must be keys and values (settings { key = value }), not a list or a single value", a.Name)
		}
		// The settings of FAM: a pinned version must not update itself. The user settings win.
		own := newOmap()
		var changed []string
		if def.settingsBase != nil {
			mergeInto(own, def.settingsBase(), "", &changed)
		}
		if v != "" && def.pinSettings != nil {
			mergeInto(own, def.pinSettings(v), "", &changed)
		}
		mergeInto(own, settings, "", &changed)
		settings = own
		if len(settings.keys) > 0 {
			sec.Tasks = append(sec.Tasks, &MergeTask{base: g, Path: def.settings, Format: def.format, Values: settings, Mode: 0o644, Label: def.settings + " (settings)"})
		}
		for _, l := range def.links {
			if linked[l.path] {
				continue // Gemini CLI and the Antigravity CLI share ~/.gemini/AGENTS.md
			}
			linked[l.path] = true
			sec.Tasks = append(sec.Tasks, &SymlinkTask{base: g, Path: l.path, Target: l.target, Backup: true})
		}
	}
	return before, after, nil
}

func agentVerify(name string, skills []string) []VerifySpec {
	def, ok := agentDefs[name]
	if !ok {
		return nil
	}
	return []VerifySpec{
		{Bundle: "agent " + name, Name: def.versionCmd, Event: "fresh_shell", Script: def.versionCmd, Group: "agent " + name, Gate: true},
		// The instructions and skills come from other sections, so this script does not decide
		// the update of the agent.
		{Bundle: "agent " + name, Name: "instructions and skills visible", Event: "fresh_shell", Script: agentPathsScript(name, skills), Group: "agent " + name},
	}
}

// agentPathsScript checks that the agent finds its instructions and each skill of the config
// at its own path.
func agentPathsScript(name string, skills []string) string {
	var b strings.Builder
	switch name {
	case "claude":
		b.WriteString(`test -r "$HOME/.claude/CLAUDE.md" || { echo "no ~/.claude/CLAUDE.md" >&2; exit 1; }` + "\n")
		for _, n := range skills {
			fmt.Fprintf(&b, `test -r "$HOME/.claude/skills/"%[1]s/SKILL.md || { echo "Claude cannot read the skill "%[1]s >&2; exit 1; }`+"\n", transport.Quote(n))
		}
	case "codex":
		b.WriteString(`test -r "$HOME/.codex/AGENTS.md" || { echo "no ~/.codex/AGENTS.md" >&2; exit 1; }` + "\n")
		for _, n := range skills {
			fmt.Fprintf(&b, `test -r "$HOME/.agents/skills/"%[1]s/SKILL.md || { echo "Codex cannot read the skill "%[1]s >&2; exit 1; }`+"\n", transport.Quote(n))
		}
	case "antigravity":
		b.WriteString(`test -r "$HOME/.gemini/AGENTS.md" || { echo "no ~/.gemini/AGENTS.md" >&2; exit 1; }` + "\n")
		for _, n := range skills {
			fmt.Fprintf(&b, `test -r "$HOME/.gemini/config/skills/"%[1]s/SKILL.md || { echo "Antigravity cannot read the skill "%[1]s >&2; exit 1; }`+"\n", transport.Quote(n))
		}
	case "gemini":
		b.WriteString(`test -r "$HOME/.gemini/AGENTS.md" || { echo "no ~/.gemini/AGENTS.md" >&2; exit 1; }` + "\n")
		for _, n := range skills {
			fmt.Fprintf(&b, `test -r "$HOME/.agents/skills/"%[1]s/SKILL.md || { echo "Gemini CLI cannot read the skill "%[1]s >&2; exit 1; }`+"\n", transport.Quote(n))
		}
	case "opencode":
		b.WriteString(`test -r "$HOME/.config/opencode/AGENTS.md" || { echo "no ~/.config/opencode/AGENTS.md" >&2; exit 1; }` + "\n")
		for _, n := range skills {
			fmt.Fprintf(&b, `test -r "$HOME/.agents/skills/"%[1]s/SKILL.md || { echo "OpenCode cannot read the skill "%[1]s >&2; exit 1; }`+"\n", transport.Quote(n))
		}
	default:
		b.WriteString("true\n")
	}
	return b.String()
}
