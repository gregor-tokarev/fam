# FAM Secret Sources, Templates, Conflicts, and Operations

## Infisical (`config.pkl`)

```pkl
secrets {
  infisical {
    siteUrl = "https://app.infisical.com" // HTTPS, or http:// on localhost/127.0.0.1 only
    projectId = "<id>"; environment = "prod"
    path = "/"; recursive = false; includeImports = true // defaults
    credentials = "/abs/path/infisical.env" // optional, omit for env
    cache = 5.min // default, 0.s disables cache
  }
}
```
- `credentials`: mode `0600`, outside `--base`, not `~/.config/fam/secrets.env`. Vars: `INFISICAL_UNIVERSAL_AUTH_CLIENT_ID` + `INFISICAL_UNIVERSAL_AUTH_CLIENT_SECRET`, or `INFISICAL_TOKEN`.
- `fam check` reads cache only (never calls Infisical, warns if uncached -> run `fam plan`). `--refresh-secrets` bypasses cache. 5xx/429/network falls back to cache with warning. 4xx stops.

## Command and Environment Secrets (`config.pkl`)

Set exactly one source. `command` prints `NAME="value"` lines. Each value must be in quotes (`"` with `\"` `\\` `\$` escapes, or `'`) and on one line. One element for each argument, no shell (`~`, `$X`, `|` do nothing), runs in `--base`, no terminal or input, 60 s limit. Never put a secret in an argument.

```pkl
// 1Password. secrets.env.tpl: GH_TOKEN="{{ op://vault/item/field }}" (safe in Git). Keep the quotes and --strict
secrets { command { "op"; "inject"; "--strict"; "-i"; "secrets.env.tpl" } }
// Doppler. secrets.env.tpl: GH_TOKEN={{printf "%q" .GH_TOKEN}} (safe in Git)
secrets { command { "doppler"; "secrets"; "substitute"; "secrets.env.tpl"; "--project"; "p"; "--config"; "prd" } }
// sops. plain.env: GH_TOKEN="value". Encrypt: sops encrypt --age <public key> ~/plain.env > secrets.env (safe in Git)
secrets { command { "sops"; "decrypt"; "secrets.env" } }
// CI: names of variables in the environment of fam
secrets { environment { "GH_TOKEN"; "OPENAI_API_KEY" } }
```
- Sign in first: `OP_SERVICE_ACCOUNT_TOKEN`; `doppler login` or `DOPPLER_TOKEN`; the age key in `~/.config/sops/age/keys.txt` or `SOPS_AGE_KEY_FILE`.
- `op --strict` fails on values with quotes, `\`, `$`, `` ` ``, `<`, or a new line. Never use `doppler secrets download`: it puts `DOPPLER_PROJECT` and `DOPPLER_CONFIG` into every shell, which changes `doppler run`.
- No cache, `--refresh-secrets` does nothing. A failure shows the exit code or line number, never the output: ask the user to run the command.
- `fam check` never runs the command (warns when bundles have `requiredSecrets`, `fam plan` compares them). For `environment` it compares the names and needs no values.
- `environment` stops in a shell that loaded FAM's `env.sh` (`FAM_ENV_LOADED`), because the values can be old. Use it in CI.

## Instruction Templates (`instructions/`)

Both `instructions/AGENTS.md` and `instructions/CLAUDE.md` use Go `text/template` with `missingkey=error` (unknown fields abort FAM):
- `.Machine`: `.Name`, `.Cockpit`, `.Tags`, `.Address`, `.User`
- `.Facts`: `.OS`, `.Distro`, `.DistroVersion`, `.Arch`, `.CPUs`, `.Home`, `.User`, `.Hostname`, `.Init`, `.Shell`, `.Machine`, `.Cockpit`, `.Tags`
- `.Agent` and `.Facts.Libc` do NOT exist. Hand-edited remote files auto-backup as `*.fam-backup-<ts>`.

## Adoption Conflicts and Agent Paths

FAM halts before writing on conflicts:
- **Unmanaged skill** (`~/.agents/skills/<n>` without `.fam-managed`, files not the same as the config; the same files are taken over): move/delete via SSH or rename skill.
- **Legacy `skills/`**: FAM no longer auto-copies `skills/`. Use `new fam.AgentSkill { source = "../skills/<n>" }` in a bundle or `state = "absent"`.
- **Antigravity `~/.gemini/config/skills` dir**: FAM symlinks it to `~/.agents/skills`. Move needed skills into a bundle and remove the real dir via SSH.
- **Unmanaged `GitHubRelease` binary**: `~/.local/bin/<bin>` without `~/.local/state/fam/releases/<bin>.json`. Delete binary.
- **Agent paths**: `claude` (`~/.claude/{settings.json,CLAUDE.md,skills/<n>}`), `codex` (`~/.codex/{config.toml,AGENTS.md}`), `antigravity` (`~/.gemini/antigravity-cli/settings.json`, `~/.gemini/{AGENTS.md,config/skills}`), `gemini` (`~/.gemini/{settings.json,AGENTS.md}`, needs npm), `opencode` (`~/.config/opencode/{opencode.json,AGENTS.md}`).

## Deleted Bundles

Apply records what it made in `~/.local/state/fam/bundles.json` on each machine. When the config no longer lists a bundle, FAM removes only what it made and what nobody changed since (SHA-256). Stays, with a warning: scripts, custom `uninstall`, items that were there before FAM or before this record, and changed files. `state = "absent"` removes those too, also when they belong to the user. A task deleted from a listed bundle stays: set `state = "absent"` on it. One project per machine: a second project removes the bundles of the first.

## Platform and Logs

- **Arch/Alpine Bash**: without `SSH_SOURCE_BASHRC`, FAM writes `~/.ssh/environment` (`BASH_ENV`) and `/etc/ssh/sshd_config.d/50-fam-bash-env.conf` (sudo) and reconnects.
- **Install cockpit**: `curl -fsSL https://raw.githubusercontent.com/gregor-tokarev/fam/main/install.sh | sh`.
- **Run logs**: `~/.local/state/fam/runs/<run-id>.jsonl`.
