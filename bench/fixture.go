package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const cockpitMachinesPkl = `amends "@fam/Machines.pkl"

machines {
  ["cockpit"] {
    cockpit = true
    tags { "bench" }
  }
}
`

func sshMachinesPkl(user string, aliases []string) string {
	var b strings.Builder
	b.WriteString("amends \"@fam/Machines.pkl\"\n\nmachines {\n")
	for i, alias := range aliases {
		fmt.Fprintf(&b, "  [\"worker%d\"] {\n    tags { \"bench\" }\n    address = %q\n    user = %q\n  }\n", i+1, alias, user)
	}
	b.WriteString("}\n")
	return b.String()
}

// writeFleetFixture turns the project in dir into one with the shape of a real fleet: 8 bundles
// with packages, scripts, files, skills, and verify scripts, and no reconnect script. The install
// commands take no time, so the result of a row without updates is the time of FAM itself.
func writeFleetFixture(dir string) error {
	var imports strings.Builder
	for i := 1; i <= 8; i++ {
		fmt.Fprintf(&imports, "  import(\"bundles/fleet%d/bundle.pkl\")\n", i)
		b := strings.ReplaceAll(fleetBundlePkl, "NN", fmt.Sprint(i))
		files := map[string]string{"bundle.pkl": b}
		for _, s := range []string{"a", "b"} {
			name := fmt.Sprintf("fleet%d-%s", i, s)
			files[name+"/SKILL.md"] = "---\nname: " + name + "\ndescription: Benchmark skill.\n---\n\n" + strings.Repeat("Benchmark text.\n", 100)
		}
		for rel, content := range files {
			p := filepath.Join(dir, "bundles", fmt.Sprintf("fleet%d", i), rel)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				return err
			}
		}
	}
	p := filepath.Join(dir, "config.pkl")
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	out := strings.Replace(string(b), "bundles {\n", "bundles {\n"+imports.String(), 1)
	if err := os.WriteFile(p, []byte(out), 0o644); err != nil {
		return err
	}
	tag := filepath.Join(dir, "bundles", "bench-tag.pkl")
	if b, err = os.ReadFile(tag); err != nil {
		return err
	}
	return os.WriteFile(tag, []byte(strings.Replace(string(b), `event = "reconnect"`, `event = "fresh_shell"`, 1)), 0o644)
}

const fleetBundlePkl = `amends "@fam/Bundle.pkl"
import "@fam/tasks.pkl" as fam

name = "fleetNN"

tasks {
  new fam.Package {
    binary = "fleet-toolNN"
    install = #"""
      mkdir -p "$HOME/.local/bin"
      printf '#!/bin/sh\necho "fleet-toolNN 1.0.0"\n' > "$HOME/.local/bin/fleet-toolNN"
      chmod 0755 "$HOME/.local/bin/fleet-toolNN"
      """#
    update = "sleep 0.3" // A real update waits for a server, also when it finds nothing new.
    uninstall = #"rm -f "$HOME/.local/bin/fleet-toolNN""#
  }
  new fam.File {
    path = "~/.config/fleet/NN.conf"
    content = "value = NN\n"
  }
  new fam.Script {
    name = "state NN"
    check = #"[ -f "$HOME/.local/share/fleet/NN" ] && exit 0 || exit 100"#
    apply = #"mkdir -p "$HOME/.local/share/fleet" && touch "$HOME/.local/share/fleet/NN""#
  }
  new fam.Script {
    name = "cache NN"
    creates = "~/.local/share/fleet/cacheNN"
    apply = #"mkdir -p "$HOME/.local/share/fleet" && touch "$HOME/.local/share/fleet/cacheNN""#
  }
  new fam.AgentSkill { source = "fleetNN-a" }
  new fam.AgentSkill { source = "fleetNN-b" }
}

verify {
  new { name = "tool NN"; event = "fresh_shell"; script = "fleet-toolNN --version | grep -q 1.0.0" }
  new { name = "state NN"; event = "fresh_shell"; script = #"test -f "$HOME/.local/share/fleet/NN""# }
  new { name = "config NN"; event = "fresh_shell"; script = #"grep -q NN "$HOME/.config/fleet/NN.conf""# }
}
`

// writeFixture populates a benchmark FAM project inside dir and writes its
// secrets source file outside the project, inside home.
func writeFixture(dir, home, machinesPkl string) error {
	secretsPath := filepath.Join(home, ".secrets", "bench.env")
	if err := os.MkdirAll(filepath.Dir(secretsPath), 0o700); err != nil {
		return err
	}
	secretsData := "# Benchmark secrets\nFAM_BENCH_TOKEN=bench-token-0123456789\nFAM_BENCH_ENDPOINT=https://bench.invalid\n"
	if err := os.WriteFile(secretsPath, []byte(secretsData), 0o600); err != nil {
		return err
	}
	if err := os.Chmod(secretsPath, 0o600); err != nil {
		return err
	}

	files := map[string]string{
		"machines.pkl": machinesPkl,
		"agents.pkl": `amends "@fam/Agents.pkl"

agents {}
`,
		"config.pkl": `amends "@fam/Config.pkl"

bundles {
  import("bundles/tools/bundle.pkl")
  import("bundles/config-files.pkl")
}

machines = import("machines.pkl").machines
agents = import("agents.pkl").agents

secrets {
  delivery = "copy-file"
  file = "~/.secrets/bench.env"
}

tags {
  ["bench"] {
    bundles {
      import("bundles/bench-tag.pkl")
    }
  }
}
`,
		"bundles/tools/bundle.pkl": `amends "@fam/Bundle.pkl"
import "@fam/tasks.pkl" as fam

name = "tools"

env {
  ["FAM_BENCH_ENV"] = "bench-ok"
}

requiredSecrets {
  "FAM_BENCH_TOKEN"
}

tasks {
  new fam.File {
    path = "~/.local/bin/fam-bench-tool"
    content = read("fam-bench-tool.sh").text
    mode = "0755"
  }
  new fam.Symlink {
    path = "~/.local/bin/fam-bench-link"
    target = "~/.local/bin/fam-bench-tool"
  }
  new fam.AgentSkill {
    source = "tool-skill"
  }
  new fam.Package {
    binary = "fam-bench-pkg"
    install = #"""
      mkdir -p "$HOME/.local/bin"
      printf '#!/bin/sh\necho "fam-bench-pkg 1.0.0"\n' > "$HOME/.local/bin/fam-bench-pkg"
      chmod 0755 "$HOME/.local/bin/fam-bench-pkg"
      """#
    update = "true"
    uninstall = #"rm -f "$HOME/.local/bin/fam-bench-pkg""#
  }
}

verify {
  new { name = "tool runs"; event = "fresh_shell"; script = #"fam-bench-tool | grep -q 'env=bench-ok'"# }
  new { name = "secret loaded"; event = "fresh_shell"; script = #"test -n "$FAM_BENCH_TOKEN""# }
  new { name = "pkg version"; event = "fresh_shell"; script = #"fam-bench-pkg --version | grep -q '1.0.0'"# }
}
`,
		"bundles/tools/fam-bench-tool.sh": "#!/bin/sh\necho \"fam-bench-tool env=${FAM_BENCH_ENV:-unset}\"\n",
		"bundles/tools/tool-skill/SKILL.md": "---\nname: tool-skill\ndescription: Benchmark skill for FAM tool bundle.\n---\n\nRun `fam-bench-tool`.\n",
		"bundles/tools/tool-skill/scripts/helper.sh": "#!/bin/sh\nfam-bench-tool\n",
		"bundles/config-files.pkl": `amends "@fam/Bundle.pkl"
import "@fam/tasks.pkl" as fam
import "@fam/facts.pkl"

name = "config-files"

tasks {
  new fam.Merge {
    path = "~/.config/fam-bench/settings.json"
    format = "json"
    values {
      os = facts.os
      cpus = facts.cpus
      nested {
        enabled = true
        level = 2
      }
    }
  }
  new fam.Merge {
    path = "~/.config/fam-bench/settings.toml"
    format = "toml"
    values {
      host {
        arch = facts.arch
        distro = facts.distro
      }
    }
  }
  new fam.File {
    path = "~/.config/fam-bench/notes.txt"
    content = "benchmark config file\n"
  }
  new fam.Script {
    name = "marker creates"
    creates = "~/.local/share/fam-bench/created"
    apply = #"mkdir -p "$HOME/.local/share/fam-bench" && touch "$HOME/.local/share/fam-bench/created""#
  }
  new fam.Script {
    name = "marker state"
    check = #"[ -f "$HOME/.local/share/fam-bench/state" ] && [ "$(cat "$HOME/.local/share/fam-bench/state")" = "ready" ] && exit 0 || exit 100"#
    apply = #"mkdir -p "$HOME/.local/share/fam-bench" && printf 'ready\n' > "$HOME/.local/share/fam-bench/state""#
  }
}

verify {
  new { name = "merged configs"; event = "fresh_shell"; script = #"test -f "$HOME/.config/fam-bench/settings.json" && test -f "$HOME/.config/fam-bench/settings.toml""# }
  new { name = "script markers"; event = "fresh_shell"; script = #"test -f "$HOME/.local/share/fam-bench/created" && test -f "$HOME/.local/share/fam-bench/state""# }
}
`,
		"bundles/bench-tag.pkl": `amends "@fam/Bundle.pkl"
import "@fam/tasks.pkl" as fam

name = "bench-tag"

tasks {
  new fam.File {
    path = "~/.local/share/fam-bench/tag-marker"
    content = "bench\n"
  }
  new fam.AgentSkill {
    source = "../skills/bench-skill"
  }
}

verify {
  new { name = "tag marker after reconnect"; event = "reconnect"; script = #"test -f "$HOME/.local/share/fam-bench/tag-marker" && test "$FAM_BENCH_ENV" = bench-ok"# }
}
`,
		"skills/bench-skill/SKILL.md": "---\nname: bench-skill\ndescription: Benchmark skill from tag bundle.\n---\n\nBenchmark tag skill.\n",
		"instructions/AGENTS.md":      "# Machine {{ .Machine.Name }}\n\nOS: {{ .Facts.OS }} {{ .Facts.Distro }} {{ .Facts.Arch }} ({{ .Facts.CPUs }} CPUs).\n",
		"instructions/CLAUDE.md":      "Claude benchmark instructions for {{ .Machine.Name }}.\n",
	}

	for rel, content := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if strings.HasSuffix(rel, ".sh") {
			mode = 0o755
		}
		if err := os.WriteFile(p, []byte(content), mode); err != nil {
			return err
		}
	}
	return nil
}
