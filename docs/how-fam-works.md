# How FAM works

## Project tools

Use these commands from a project folder. Set `--base <folder>` to select another project.
Set `--config <file>` to select another entrypoint inside that project.
`--json` and `--toon` select structured output for the commands below.

### Start from a machine that is already set up

`fam import [folder]` reads this machine and writes a new project that describes it. The folder must be empty or missing.
It changes no tool, skill, or instruction file. Like `fam plan`, it fills the caches of FAM (the `fam` package, `pkl`, and skills from GitHub).

FAM uses the checks of its own tasks to find things, so what it writes is what `fam plan` finds:

| Found | Written | Rule |
|---|---|---|
| Agent CLIs | `agents.pkl` | The program is on the machine, and FAM can make the links of the agent. |
| Standard bundles | `config.pkl` | Each task of the bundle is satisfied, and its skills are on the machine. For an npm package, FAM also asks Vite+ and Bun, and adds `withManager`. |
| Skills | `skills/` and `bundles/my-skills.pkl` | A folder in `~/.agents/skills` or `~/.claude/skills` that no FAM project manages. Also a folder in `~/.gemini/skills` or `~/.config/opencode/skills`, when the agent is on the machine: FAM copies it to `~/.agents/skills`, and the old folder stays. |
| Instructions | `instructions/` | The text of `~/.codex/AGENTS.md` is shared, or else the text of `~/.gemini/AGENTS.md`, `~/.config/opencode/AGENTS.md`, or `~/.agents/AGENTS.md`. `CLAUDE.md` gets only the text that is not shared. |
| The machine | `machines.pkl` | The cockpit, with its host name. |

The report lists what FAM saw and did not write, with the reason. A path that FAM cannot read is a line in the report, and FAM imports the rest. For example: a tool that another package manager installed, a skill with a link or a Git checkout, or two different skills with one name.
FAM does not look for other packages, services, shell files, MCP servers, and subagents. It cannot import a worker over SSH.

FAM does not read the values in the secrets file, and does not copy or show the settings of the agents. It does not copy `~/.gemini/GEMINI.md`, because Gemini CLI keeps its memories there, also not through a link with another name. It leaves out a skill or an instruction file that has a file name or a text that looks like a secret, and names the file. This is a filter for common forms and is never complete, so look at the new project before you publish or share it. The report gives the secret names that the bundles want.
FAM follows a link to an instruction file only when it leads to a Markdown or text file outside the secrets folders of FAM. So a link to the settings or the login of an agent is not copied.

The report also names what the first apply does to things that you made: the instruction files that become links, a link that leads to another file now (later edits in that file no longer reach the agent), the skill folders that FAM takes over, the settings of Gemini CLI that FAM needs, and the shell files that get a block. When a shell file or a settings file is a link, FAM changes the file that the link leads to, and the link stays (see [Linked files](#linked-files)). Things to fix before the first apply are in the list of what is not in the project: for example a link that is a conflict, because it leads to a missing file, a folder, a file outside the home folder, or a file that FAM cannot write.

FAM creates each file of the project only when no file has its name. When another program creates one during the import, FAM keeps that file and stops.

When another FAM project already manages the machine, keep using that project. Do not apply the new project there, unless you want it to replace the other one: the first apply removes what FAM installed for the bundles of the other project (see [Deleted bundles](#deleted-bundles)). The report names these bundles from the record of the machine. The import leaves out the skills with a `.fam-managed` marker, and the report names those that the apply would remove. When the record is damaged, the report says so, and the import goes on.

### Find standard bundles

`fam std list [group]` lists the embedded catalogue without network access after the pinned Pkl binary is cached.
Each group has a heading. Each bundle has one line: `std.<group>.<name>()  <summary>`.
`fam std show <group>.<name>` shows the full comment, bundle name, required secret names, skills, and verify scripts.
It also shows platform restrictions from representative Linux and macOS facts.
An unknown bundle exits with code `1` and lists the three closest names.
These commands need no project.

### Validate edits

Run `fam check` after each edit, or in CI.
It evaluates the project without SSH, task execution, downloads, or writes.
The pinned Pkl binary must already be cached. The FAM package comes from the binary.
Other remote Pkl dependencies must already be in the package cache.
Use `fam internal pkl-path` once if the pinned Pkl binary is missing.

The check uses representative Ubuntu amd64 and macOS arm64 facts for each machine.
It validates Pkl types, bundle names, tag references, required secret names, local resources, skills, and instruction templates.
It also checks task definitions, the cockpit count, project folders, and the secrets source rules.
It warns when the package pin differs from the binary. Run `fam migrate` to update the pin.
The check cannot validate every condition that depends on remote facts. Run `fam plan` before apply.
It does not download GitHub skills or inspect remote files.

Each problem uses `error|warning <file>:<line> <message>` when FAM knows the position.
FAM omits unknown position fields. The last line is `check: <errors> errors, <warnings> warnings`.
Pkl errors also retain the original diagnostic on stderr, with source lines and the Pkl message.
JSON and TOON include that diagnostic in the `pkl` field instead.
Exit code `0` means no errors. Warnings alone do not fail the check.
A missing required secret is an error. It is a warning in a project without `secrets`.

### Diagnose the environment

`fam doctor` checks the binary version, project pins, editor state, both package caches, and the pinned Pkl binary.
It summarizes `fam check` and runs `true` over SSH on each worker, in parallel.
The cockpit needs no SSH. `--machine` selects machines.
`--ssh-config` and `FAM_SSH_CONFIG` select the SSH configuration, as for plan.
Each line uses `ok|warn|fail <check>: <detail>`.
A warning or failure has a `fix: <command>` line.
The release check times out after three seconds. FAM omits it when offline.
`fam doctor --offline` skips release and SSH checks. A failure gives exit code `1`.
For editor state problems, run `fam migrate`, then restart the editor language server.

## Project guide

`fam new` and `fam migrate` write a guide in the project base as `AGENTS.md`.

FAM owns only the section between `<!-- fam:begin -->` and `<!-- fam:end -->`.
Migration replaces that section and keeps text outside it.
If the file has no markers, FAM appends the section.
The guide explains project edits, bundle discovery, validation, and when to use plan and apply.
`instructions/AGENTS.md` serves a different purpose: FAM installs its content on fleet machines.

## Run order

`fam plan`, `fam apply`, and `fam verify` do these steps:

1. **Validate.** FAM puts its `fam` package into the Pkl cache and checks the version that `PklProject.deps.json` pins (see [The fam package](#the-fam-package)), and that the project has the directories that the config needs. It evaluates only the `machines` mapping and `secrets` (Pkl is lazy, so nothing that depends on the facts of a machine), checks that at most one machine is the cockpit, and reads the secrets from their source (see [Secrets](#secrets)).
2. **Collect facts.** FAM runs one shell script on each machine: over SSH for workers, locally for the cockpit. Machines run in parallel. `--serial` runs them one at a time. Use `--serial` when two machine entries are the same host and their tasks change the same files: a machine can use the result of a check from before another machine changed such a file. FAM stops on a Windows machine.
3. **Evaluate.** FAM evaluates the full config for each machine, with the facts of that machine as the Pkl properties `fam.<name>`, and checks the rules that Pkl cannot check: bundle names and scripts with a check.
4. **Plan.** FAM runs the check of every task. A check changes nothing, so FAM runs up to 8 checks of a machine at the same time over the one SSH connection. The result keeps the order of the tasks. A check must not depend on another check: do not use a lock, a fixed port, or a file that only one check at a time can use.
5. **Apply** (`fam apply` only). FAM stops on a machine with a conflict before it changes anything. Then FAM decides which package updates run (see [Updates](#updates)). Then for each task, in order: check, apply when the check finds a difference, and check again. A task with a satisfied check in step 4 does not check again until a task changes the machine. A task that applies a change always checks right before it. After an apply, each next task checks again before it runs. When FAM comes to a package with an update, it also runs the updates of the next tasks, up to the next task that needs a change (see [Updates](#updates)). A changed skill does not end this group. FAM then checks the tasks of the group again at the same time. Each of these results, also an error, is the check of its task until a task changes the machine. A task that fails stops the tasks after it on that machine. FAM never runs apply after a check error. On a worker with Python 3, FAM sends a run of tasks in one batch. The order and the rules are the same: the machine checks each task right before its change, and stops the batch at the first result that FAM did not expect. FAM then continues with that task alone.
6. **Restart.** At the end of each present bundle, FAM restarts each unit that a changed task names in `restarts` once. FAM does not restart units after a failure, and not for a bundle with `state = "absent"`.
7. **Verify.** FAM runs the verify scripts of the bundles and the agent checks in new shells. All shells of a machine run at the same time, also the two shells of one script: up to 32 on the cockpit, and 8 to 32 on a worker (two for each CPU). On a worker with Python 3, the FAM worker process starts these shells, with the environment that sshd gives to a session, and with a terminal for the interactive shell. macOS hides that environment, so there FAM builds it, and uses it only when a test shell has exactly the variables of the real one. In other cases, each shell is one SSH session: at most 5 scripts at the same time, and the two shells of one script one after the other. FAM starts the scripts before GitHub answers about the skills when all other checks are satisfied. It waits for them before it changes anything, and runs them again after a change. The result keeps the order of the config. The `reconnect` scripts run after them, one at a time, over a connection that is newer than the last change of FAM on the machine. FAM opens a new connection only when the current one is older. A verify script must not depend on another verify script: do not use a fixed port or a shared file in two scripts. A script must also work when it runs two times at the same time.

While the steps run, FAM shows the progress on stderr. On a terminal, each machine has one live line with its step, the number of tasks done, and the current task. The lines go away before FAM writes the result. Without a terminal, FAM writes one line when a step starts and one line for a task that runs for more than 5 seconds. With `--json` or `--toon` and no terminal, FAM writes no progress. `--no-progress` turns the progress off.

The result of `fam apply` shows only what changed, what failed, and what needs attention: one line for each bundle with changes, and the full error of each problem. Machines with the same result share one entry. `fam plan` and `fam verify` do the same: a plan shows what will change (`~`) and what FAM will remove (`-`), and a verify shows the checks that failed. The last line counts the rest. `--verbose` shows every task and every check. The run log always has them.

`fam plan` also shows what each file loses (`-`) and gains (`+`), compared with the file on the machine now:

| Task | What the plan shows |
|---|---|
| `File`, `~/.config/fam/env.sh`, instruction files, unit files of a `Service` | The changed lines, with three unchanged lines around them. A new or removed file shows all its lines. |
| The loader blocks in shell startup files | Only the lines of the block. The rest of such a file is yours, and can hold secrets that FAM does not know. |
| `Merge` | The keys that change, with the old and the new value. When the merge removes comments, the line of the task says so; the diff does not show them. |
| `~/.config/fam/secrets.env` | Only names: added (`+`), removed (`-`), or with a new value (`~`). |

The plan shows at most 20 lines for each file and 200 characters for each line, and says when it cuts lines. `fam plan --verbose` shows all. For a binary file, or a `File`, instruction, or unit file of more than 256 KiB, the plan shows only the sizes. After a cut, the plan gives the number of removed and added lines. When two versions have more than 2000 different lines, FAM stops comparing line by line and says so.

FAM hides the values of the secrets in the config and in the secrets file of the machine. In a diff, it hides a value in these forms:

- as it is, also in double quotes of a shell,
- as a JSON or TOML string, with or without the `\u0026` form of `&`, `<`, and `>`,
- each form in this list also in single quotes of a shell (`'\''` for `'`, up to three layers), because `env.sh` can hold JSON,
- for a value of 6 bytes or more, also:
  - JSON with `\uXXXX` for characters that are not ASCII, and with `\/` for `/`,
  - XML with `&amp;` and `&lt;`, with or without `&gt;`, and with `&quot;`, `&#34;`, `&apos;`, or `&#39;` for quotes,
  - a systemd unit, with `%%` for `%` and `$$` for `$`,
  - URL encoding, whichever characters the program escapes: each byte of the value can be as it is or `%hh` in upper or lower case, and a space can be `+`,
  - base64, alone or in a longer text such as `user:value` (then one character at each end can stay).

A diff shows a value in every other spelling. For example: `\u0065` for the letter `e`, hex, a hash, a compressed value, or two forms together (other than the single quotes above). As in a task detail, a value that is only a part of the home directory or of the project base stays readable there, for example the user name in `/home/me/app` (see [What FAM hides](#what-fam-hides)). FAM also cannot know a secret that is in neither place, and the value of a secret that is blank stays readable.

The content comes back in the same command as the check, also with `sudo`, so the diff needs no more round trips. `fam apply` shows no diff, and `--json` and `--toon` do not read the content.

## The fam package

The schema (`Config.pkl`, `Bundle.pkl`, `tasks.pkl`, …) and the standard bundles (`std.pkl`) are the Pkl package `fam`. A project declares it in `PklProject`, as a Go project declares its modules in `go.mod`, and imports it with `@fam/`:

```
PklProject            # dependencies { ["fam"] { uri = "package://github.com/gregor-tokarev/fam/releases/download/v<version>/fam@<version>" } }
PklProject.deps.json  # the checksum of the package
config.pkl            # amends "@fam/Config.pkl"
bundles/tool.pkl      # amends "@fam/Bundle.pkl"
```

- The package is in the FAM binary. `fam new`, `fam migrate`, `fam plan`, `fam apply`, and `fam verify` put it into the Pkl cache (`~/.cache/pkl`, or `$XDG_CACHE_HOME/pkl`, and `~/.pkl/cache` for editors with an older Pkl). So FAM never downloads its own schema.
- Editors with the Pkl plugin read `PklProject` and the same cache, so completion and go-to-definition work for `@fam/…` and `std.…`. On a machine without FAM, the editor downloads the package once from the GitHub release.
- `fam new` and `fam migrate` also write `.pkl-lsp/projects.json`, the project state that the Pkl language server writes on "Sync Projects". So the editor needs no sync after these commands, also in editors that have no "Sync Projects" command, such as Zed. Restart the language server after `fam migrate`. The folder has its own `.gitignore`.
- The project pins one FAM version. A binary of another patch release of the same minor version works with it: patch releases do not change the schema. Otherwise FAM asks for `fam migrate` (an older project) or `fam update` (a newer project).
- `fam migrate` changes the version in `PklProject` and the checksum in `PklProject.deps.json`. It keeps the other dependencies of the project.
- A standard bundle comes from the package, so it has no folder: it cannot use `fam.AgentSkill` with a relative folder.

## Task order on a machine

1. The removal of bundles that the config no longer lists for the machine (see [Deleted bundles](#deleted-bundles)). It comes first, because an uninstall can need the variables and the `PATH` of its bundle.
2. Environment: `~/.config/fam/secrets.env`, `~/.config/fam/env.sh`, and the loader blocks.
3. Agents: the CLI package, then the settings merge, for each agent. They come after the environment, so that the installers see its variables (for example a proxy). Gemini CLI comes after the bundles, because a bundle can install its Node.js.
4. Bundles: first the `bundles` of `config.pkl` (every machine), then the bundles of each tag of the machine (`tags` in `config.pkl`, in the order of the machine's `tags`), then the `bundles` of the machine entry, each in list order. An entry with the name of an earlier bundle replaces it at its position, so a tag or a machine can change or remove (`state = "absent"`) a bundle of every machine.
5. The removal of old managed skills. (Skills are tasks of their bundle.)
6. Instructions.

## Check exit codes

| Code | Meaning |
|---|---|
| `0` | Satisfied |
| `100` | Changes required |
| Any other | Error. FAM never runs apply after an error. |
| `255` from SSH | Connection error. FAM classifies it before the script result. |

## Transport

One interface (`internal/transport`) with an SSH and a local implementation. Its operations: run a command, read a file, write a file atomically (a temporary file in the same directory, then a rename), and get file information. Both implementations run the same POSIX shell scripts. FAM selects OS-specific commands from the facts, for example `sha256sum` or `shasum -a 256`, and `stat -c` or `stat -f`.

SSH uses the system `ssh` with `ControlMaster=auto`, `ControlPersist=120`, `BatchMode=yes`, and `ServerAliveInterval=5` (`ServerAliveCountMax=3`). The control sockets are in `/tmp/fam-<uid>/`, independent of `TMPDIR`. FAM requires a directory owned by the current user, with mode `0700`, and rejects symlinks. `--ssh-config <file>` (or `FAM_SSH_CONFIG`) gives a config file to `ssh -F`. Without it, `ssh` reads `~/.ssh/config`.

FAM waits 5 seconds for a machine that does not answer, then reports a connection error for it. The other machines continue. For a machine that is slow to connect (a VPN that wakes up, a far region), set `ConnectTimeout` in the SSH configuration. FAM then uses that value:

```
Host far-worker.example
  ConnectTimeout 30
```

`sudo`:

- On workers, FAM runs `sudo -n`. The SSH user needs passwordless sudo for tasks with `sudo = true`.
- On the cockpit, FAM first tries `sudo -n true`. When sudo needs a password, FAM asks once in the terminal with hidden input and tests it with `sudo -v`. Without a terminal, FAM reads `--sudo-password-file`. FAM keeps the password in memory and gives it to `sudo -k -S` (`-k` makes sudo read the password every time, so the password never reaches the command). It never writes the password.
- A command with `sudo` never reads data from stdin. To write a file with `sudo`, FAM writes a temporary file as the user first.

User scripts (`Script`, `Package`) run in Bash when the machine has Bash, else in `sh`. Before the script, FAM loads `~/.config/fam/env.sh` and puts `~/.local/bin` in `PATH`.

## Paths on each machine

| Path | Content |
|---|---|
| `~/.config/fam/env.sh` | Bundle variables, `~/.local/bin` in `PATH`, `FAM_ENV_LOADED=1`, and a line that loads the secrets. |
| `~/.config/fam/secrets.env` | `export NAME='value'` lines, mode `0600`. |
| `~/.zshenv`, `~/.bashrc`, `~/.profile` | A marked block (`# >>> fam >>>`) that loads `env.sh`. In `~/.bashrc` the block is the first lines, before any line that stops noninteractive shells. FAM also writes the block into `~/.profile` (login shells), and into `~/.bash_profile` and `~/.bash_login` when they exist, because Bash then does not read `~/.profile`. In the other files the block is the last lines. An installer in the same apply (for example the Vite+ installer) can add lines after it, so FAM checks the blocks again at the end of the apply and moves them back. A startup file can be a link, see [Linked files](#linked-files). |
| `~/.ssh/environment` and `/etc/ssh/sshd_config.d/50-fam-bash-env.conf` | Only on Linux machines where the login shell is Bash and Bash does not read `~/.bashrc` for noninteractive SSH commands (Bash built without `SSH_SOURCE_BASHRC`, for example on Arch Linux and Alpine). A marked block in `~/.ssh/environment` sets `BASH_ENV` to `~/.config/fam/env.sh`, and the sshd drop-in allows only that variable (`PermitUserEnvironment BASH_ENV`). FAM tests the sshd configuration before the reload, and opens a new connection before verify. FAM finds such a Bash from the facts: a Bash with this feature contains the string `SSH2_CLIENT`. |
| `~/.agents/AGENTS.md` | The rendered `instructions/AGENTS.md`. |
| `~/.agents/CLAUDE.md` | The same content, then the rendered `instructions/CLAUDE.md`. |
| `~/.codex/AGENTS.md` | A link to `~/.agents/AGENTS.md`. |
| `~/.claude/CLAUDE.md` | A link to `~/.agents/CLAUDE.md`. |
| `~/.gemini/AGENTS.md` | A link to `~/.agents/AGENTS.md`, only with the agent `antigravity` or `gemini`. |
| `~/.config/opencode/AGENTS.md` | A link to `~/.agents/AGENTS.md`, only with the agent `opencode`. |
| `~/.agents/skills/<name>/` | A copy of each skill, with a `.fam-managed` marker file. |
| `~/.claude/skills/<name>` | A link to `~/.agents/skills/<name>`. |
| `~/.gemini/config/skills` | A link to `~/.agents/skills`, only with the agent `antigravity`. |
| `~/.local/bin/<binary>` | A binary from a `GitHubRelease` task. |
| `~/.local/state/fam/releases/<binary>.json` | The repository and SHA-256 of a binary that FAM installed. |
| `~/.local/state/fam/bundles.json` | What FAM installed for each bundle, for its removal (see [Deleted bundles](#deleted-bundles)). |

FAM uses markers and records to find what it manages:

- Instruction files start with a marker line that holds the SHA-256 of the rest of the file. A file without the marker, or with a different digest, was not written by FAM (or was changed by hand). FAM saves a copy (`<file>.fam-backup-<time>`) before it replaces such a file.
- A skill folder with `.fam-managed` belongs to FAM. A link that would replace its own target is a conflict, for example when `~/.claude` is a link to `~/.agents`. A parent of a skill, an instruction file, or `~/.config/fam/env.sh` that is not a folder, for example a link to a file or to a missing place, is also a conflict. A skill folder or a Claude skill link that FAM did not make is a conflict: the plan stops, and `fam apply` changes nothing on that machine. When the folder has exactly the files of the config, it is no conflict: FAM takes it over with a marker. This is not so for a folder with something that FAM cannot read, or behind a linked parent folder (for example `~/.claude/skills` as a link to a dotfiles repository): it stays a conflict. FAM replaces such a folder in `~/.claude/skills` with the link. A relative link to the same skill stays. FAM removes managed skills that the config no longer lists.
- A release binary without a FAM record is a conflict. Plan stops, and apply changes nothing on that machine. Remove the file, then apply to let FAM manage it. FAM replaces a managed binary after a hand change. An absent bundle removes only its managed binary and record.

### Linked files

A shell startup file or the file of a `Merge` task can be a link, for example `~/.bashrc` to `~/dotfiles/bashrc`. FAM then changes the file that the link leads to, also through more than one link. The link stays, and the file keeps its mode and owner. The plan names that file.

When two startup files are one file, for example `~/.bash_profile` as a link to `~/.bashrc`, FAM writes one block. If `~/.bashrc` is one of them, the block is at the start of the file.

FAM does not guess. In these cases the plan has a conflict with the reason, and `fam apply` changes nothing on that machine:

| The link | When |
|---|---|
| leads to a missing file, a file that FAM cannot read, a folder, a device, or back to itself | always |
| leads from the home folder to a file outside it, which other users or programs can depend on | FAM must change the file |
| leads to a file that FAM cannot write, in a folder that FAM cannot write, or of another user or group | FAM must change the file |

A linked file that already has the current block is satisfied, also when FAM cannot write it. So for a read-only file, add the block in its source.

The unit file of a `Service` task with `content` must not be a link: the content comes from the config, so this is a conflict too.

## Instruction templates

`instructions/AGENTS.md` and `instructions/CLAUDE.md` are Go `text/template` files with `missingkey=error`. An unknown variable stops FAM. The data:

| Variable | Content |
|---|---|
| `.Machine.Name`, `.Machine.Cockpit`, `.Machine.Tags`, `.Machine.Address`, `.Machine.User` | The machine entry. |
| `.Facts.OS`, `.Facts.Distro`, `.Facts.DistroVersion`, `.Facts.Arch`, `.Facts.Libc`, `.Facts.CPUs`, `.Facts.Home`, `.Facts.User`, `.Facts.Hostname`, `.Facts.Init`, `.Facts.Shell`, `.Facts.Machine`, `.Facts.Cockpit`, `.Facts.Tags` | The facts. |

There is no `.Agent` variable. Bundles add no instructions: a bundle's skill tells the agents about its tool.

## Skills

Skills come only from bundles: FAM does not copy a project folder to every machine. A bundle for every machine, a tag, or one machine selects the skills, so the skills can be different on each machine.

A bundle installs skills with `new fam.AgentSkill { source }` tasks, as many as it needs, in task order. `source` is one of:

- A folder on the cockpit with `SKILL.md`: a path relative to the bundle file, or an absolute path. A standard bundle has no folder, so it cannot use a relative path.
- A public GitHub repository, `https://github.com/<owner>/<repo>`, with the skill folder in `path` and a tag, branch, or commit in `ref`. A `https://github.com/<owner>/<repo>/tree/<ref>/<folder>` URL sets both (the ref is one part of the URL; set `ref` for a ref with `/`).
- A `.tar.gz`, `.tgz`, or `.zip` archive at an `https://` URL, with the skill folder in `path`. When all files of the archive are in one top folder, `path` is relative to that folder.
- A `.md` file at an `https://` URL, a skill of one file. FAM saves it as `SKILL.md`. A GitHub file page (`/blob/`) becomes its raw file.

A skill task copies the skill and links `~/.claude/skills/<name>`. The name is `name`, or else the last part of `path`, or else the last part of `source` (without the archive extension; the folder of a `SKILL.md` file). A local folder named `skill` gets the bundle name. With `state = "absent"`, or in an absent bundle, the task removes the skill, but only one that FAM made. Two skills with the same name are an error. FAM removes managed skills that no bundle lists any more.

Earlier versions of FAM copied each folder of `skills/` in the project to every machine. A folder of `skills/` that no bundle of a machine lists makes the plan of that machine stop before FAM removes the skill: add it to a bundle (`source = "../skills/<name>"` in `bundles/`), or add it with `state = "absent"`.

For a GitHub skill, the cockpit downloads the repository archive from `codeload.github.com` and copies the folder like a local one. All skills of one repository and ref share one download. Without a `ref`, FAM uses the tag of the latest release (the redirect of `github.com/<repo>/releases/latest`, no API token). Other URLs are downloads of the archive or the file. FAM keeps each download in `<user cache dir>/fam/github/` with its ETag. Once in each run, also for `fam plan`, FAM asks the server with this ETag, and the server sends the file again only when it changed (for GitHub, a new commit on a branch, or a moved tag). FAM removes a download that no run used for 30 days. FAM tries a request up to three times when the network fails. A link in the folder becomes a copy of the file that it points to, which must be in the same folder. FAM reads at most 1 GiB of an archive and keeps only the folder (at most 16 MiB for each file, 64 MiB and 5000 files in total). `fam check` does not download skills.

## Secrets

The secrets come from one source: a file on the cockpit (`file`), a folder of an Infisical project (`infisical`), the output of a command (`command`), or environment variables (`environment`). FAM writes them into the same `~/.config/fam/secrets.env` on each machine.

### Secrets file

The secrets file on the cockpit has `NAME=value` lines. Empty lines and lines that start with `#` are comments. `export ` before the name is allowed. A value can be in single quotes, or in double quotes with `\"`, `\\`, `\$`, and `` \` `` escapes. FAM stops on:

- a file with a mode other than `0600`, or a file inside the project base,
- a value with a new line or another control character, an open quote, or `\n`.

FAM writes the values as `export NAME='value'` with `'\''` for a single quote. The plan shows the names. The run log, the text output, JSON, and TOON replace each secret value with `[secret]` (see [What FAM hides](#what-fam-hides)). The secrets file goes to the machine through stdin, so it is never in a command line or a log. FAM stops on a secret when `NAME=value` and its end byte are longer than 128 KiB (131072 bytes), because Linux starts no program with a larger environment variable. FAM also hides the old values that it finds in the secrets file of a machine (after a rotation, scripts still load them). When it cannot read or parse that file, it stops on that machine before it runs a task, a check, or a verify script. Only the script that collects the facts has run: remove the file and run FAM again. FAM also hides the forms in which a value appears in output: without its outer spaces, and with `'\''` for a single quote.

### What FAM hides

A secret can have the same value as normal text, for example the user name. What FAM hides depends on where the text comes from:

| Text | Secret values |
|---|---|
| Script output, errors, and the commands, output, and errors in the run log | FAM hides every match, also inside a path. |
| Task details, verify names, and the labels in the progress and the run log (each can hold a line of a script or its output) | FAM hides every match, except a part of the home directory or of the project base. |
| The lines of a diff in `fam plan` | As task details, and also in other forms, for example JSON or base64. |
| Task names and units | As task details. The user, hostname, address, and name of a machine also stay readable. |
| The path of the run log, the project path, the facts, machine names, SSH targets, tags, and bundle names | FAM shows them as they are, also when they contain a secret. |

So do not build a machine name, an SSH target, a tag, a bundle name, or a folder name from a secret.

The home directory and the project base stay readable only as full paths: `/home/me` is not a part of `/home/me_old`. FAM hides a value that starts in such a path and goes on after its end, for example `me/key.json` in `/home/me/key.json`, in the first four rows. When the project is in the home directory, the end is the end of the project base.

`fam check`, `fam plan`, and `fam apply` warn when the value of a secret is in text of the last row, as the full text or as a part of it. The warning gives the name of the secret and the kind of the text, for example "a user name", not the value. The warning checks machine names, SSH targets, tags, bundle names, the facts (user, home, hostname, shell, system, and CPU count), the project path, and the folder of the run log. It is about the current secrets, not about old values on a machine. It does not check the file name of the run log: its date, time, and process ID contain many short numbers by chance. A value that is exactly the user name of the machine or of the cockpit gives no warning. Another such value is usually not a secret: move it to the `env` of a bundle. If it is a secret, change it and keep it out of that text.

`fam check` knows less than `fam plan`: the config, the project path, and these facts of the cockpit: user, home, hostname, operating system, architecture, and the shell in `$SHELL`. It does not know the CPU count, the facts of workers, or the path of the run log. It also does not know the values of the `command` and `environment` sources, so only `fam plan` and `fam apply` warn about them.

### Infisical

```pkl
secrets {
  infisical {
    siteUrl = "https://app.infisical.com" // the default; or https://eu.infisical.com, or a self-hosted site
    projectId = "<project ID>"
    environment = "prod"
    path = "/"                            // the default
    recursive = false                     // true also reads the subfolders
    includeImports = true                 // a secret of the folder wins over an imported one
    credentials = "~/.config/fam-secrets/infisical.env"
    cache = 5.min                         // the default
  }
}
```

FAM signs in with a machine identity. The `credentials` file has `INFISICAL_UNIVERSAL_AUTH_CLIENT_ID` and `INFISICAL_UNIVERSAL_AUTH_CLIENT_SECRET` (Universal Auth), or `INFISICAL_TOKEN` (an access token). The file has the rules of a secrets file: mode `0600`, outside the project base. Without `credentials`, FAM reads these variables from its environment. When the file is set, FAM ignores the environment, so a token in the shell for other tools does not change what FAM reads.

The site must use HTTPS. Plain HTTP is allowed only for localhost, for example a local mock. FAM does not follow redirects, so that the client secret cannot go to another address.

Each secret name must be a shell variable name, and each value must be on one line. FAM stops on another secret, and gives its name and folder. FAM also stops on a secret whose value the identity cannot read (Infisical sends a placeholder), on a secret without a value, on an answer without a list of secrets, and on secrets of another project, environment, or folder (a service token scoped to another environment makes Infisical answer for that scope). Keep such secrets in a folder that FAM does not read. With `recursive = true`, a name must occur in only one folder.

FAM keeps the answers of Infisical in `<user cache dir>/fam/infisical/`: a directory with mode `0700` and files with mode `0600`, one for each site, credentials, project, environment, and folder. New credentials, also a new client secret, start with no cache. FAM uses only cache files of its own user, and checks the cached names and values again. When two FAM runs read Infisical at the same time, a lock file for each cache file makes sure that the cache keeps the answer of the later read. FAM also keeps the access token of a login there until one minute before it expires. When Infisical rejects the token, FAM signs in again once.

| Command | Infisical |
|---|---|
| `fam plan`, `fam apply`, `fam verify` | FAM uses the cache when it is younger than `cache`. Else FAM reads Infisical and saves the cache. `cache = 0.s` reads Infisical on each run. |
| `--refresh-secrets` | FAM reads Infisical also when the cache is fresh. Use it after a rotation. |
| Infisical does not answer (network, HTTP 429, HTTP 5xx) | FAM uses the cache of any age. Each machine shows a warning with the age. Without a cache, the run stops. |
| Infisical rejects the request (HTTP 4xx) | The run stops. FAM does not use the cache. |
| `fam check` | FAM never calls Infisical. It uses the cache of any age. It needs the credentials to find the cache. Without a cache, it shows a warning and does not compare the required secret names. |

The output hides the client secret, the token, and the access token like the secret values. An error never shows the text of an Infisical answer: a proxy or a server can put anything into it. FAM shows the HTTP status and its own message, for example "Infisical has no such project, environment, or folder" for HTTP 404. The `siteUrl` must not contain a user name or a password.

On the cockpit, the credentials file must not be `~/.config/fam/secrets.env`, because apply writes that file.

### Command: 1Password, Doppler, sops

FAM can run a command on the cockpit that prints one `NAME="value"` line for each secret. So each store with a command line tool can be the source:

```pkl
secrets {
  command { "sops"; "decrypt"; "secrets.env" }
}
```

The first element is the program, and each other element is one argument. FAM uses no shell, so `~`, `$NAME`, and `|` have no meaning. The command runs in the project base directory, with the environment of `fam`. Never put a secret or a token into an argument: `config.pkl` is in Git, and other users of the cockpit can see the arguments of a process.

- **Values need quotes.** Each value must be one string in `"` or `'`. Inside `"`, the command must write `\"`, `\\`, `\$`, and `` \` `` for these characters, and can write `\uXXXX` and `\UXXXXXXXX`. Inside `'`, all characters are literal, and a `'` is not possible. FAM keeps spaces inside the quotes. FAM stops on a value without quotes, because it could not see the difference between a value over more than one line and two secrets. This rule is stricter than for a secrets file.
- **A value must be on one line.** FAM stops on a new line, and on `\n` inside `"`. FAM can only read what the command prints: when a tool copies a value between quotes without a check, a value that contains a quote, a new line, and text like `NAME="` still looks like two secrets. The recipes below prevent this.
- **When it runs.** `fam plan`, `fam apply`, and `fam verify` run the command once. FAM keeps no cache, so `--refresh-secrets` changes nothing.
- **No terminal.** The command runs in its own session without a terminal and without input. A tool that asks for a passphrase or a sign-in fails: sign in before you run FAM. Ctrl-C, SIGTERM, the limit of 60 seconds, and the limit of 1 MiB of output stop the command and its child processes.
- **Failures.** FAM stops when the command exits with a code other than `0`, prints a line in another form, or prints no secrets. The error shows the program, the exit code, or the line number. It never shows the arguments, stdout, or stderr. Run the command yourself in the project folder to see its error.
- **`fam check`** does not run the command, because the command can use the network. So it cannot compare the required secret names. It shows a warning when a bundle has required secrets. `fam plan` compares them.
- **Credentials.** The output of FAM hides the values of `OP_SERVICE_ACCOUNT_TOKEN` and `DOPPLER_TOKEN`. It does not know the credentials of other tools: do not print them in a task or a check.

**1Password.** Put a template with [secret references](https://www.1password.dev/cli/secrets-template-syntax/) into the project, for example `secrets.env.tpl`. It has no secret values, so it can go into Git. Write each reference in quotes:

```sh
GH_TOKEN="{{ op://fleet/github/token }}"
OPENAI_API_KEY="{{ op://fleet/openai/key }}"
```

```pkl
secrets { command { "op"; "inject"; "--strict"; "-i"; "secrets.env.tpl" } }
```

Keep `--strict`: `op` inserts each value as it is, and [`--strict`](https://www.1password.dev/cli/reference/commands/inject/) makes it fail on a value that could change the lines. It fails on a new line, a quote, a backslash, `$`, `` ` ``, `<`, and some other forms. Such a value cannot come from this recipe: change the value, or use another source.

Set `OP_SERVICE_ACCOUNT_TOKEN` for a [service account](https://www.1password.dev/service-accounts/use-with-1password-cli/). The sign-in with the 1Password app belongs to one terminal, and FAM gives `op` no terminal, so it can ask on each run or fail.

**Doppler.** Name the secrets that you want in a template, for example `secrets.env.tpl`. It has no secret values. `printf "%q"` writes the quotes and the escapes:

```
GH_TOKEN={{printf "%q" .GH_TOKEN}}
OPENAI_API_KEY={{printf "%q" .OPENAI_API_KEY}}
```

```pkl
secrets { command { "doppler"; "secrets"; "substitute"; "secrets.env.tpl"; "--project"; "fleet"; "--config"; "prd" } }
```

Run `doppler login` once, or set `DOPPLER_TOKEN`. FAM stops on a value with a new line, a tab, or another control character, and on a name that Doppler does not have. Do not use `doppler secrets download`: it also prints `DOPPLER_PROJECT`, `DOPPLER_CONFIG`, and `DOPPLER_ENVIRONMENT`. Every new shell on every machine would then have them, and a plain `doppler run` in another folder could use that project and config, for example production.

**sops.** Write the values in double quotes, with the escapes above, and encrypt the file. The encrypted file can go into the project and into Git:

```sh
cat ~/plain.env     # GH_TOKEN="…"
sops encrypt --age <public key> ~/plain.env > secrets.env
```

```pkl
secrets { command { "sops"; "decrypt"; "secrets.env" } }
```

`sops` finds the private key itself, for example in `~/.config/sops/age/keys.txt` on Linux, or with `SOPS_AGE_KEY_FILE`. The key file must not have a passphrase. The name of the encrypted file must end in `.env`. `sops` keeps the quotes. It prints a new line in a value as `\n`, and FAM stops on that inside `"`. Inside `'`, FAM keeps the two characters, so use `"`.

### Environment variables

In CI, the secrets are often already in the environment of `fam`. List their names:

```pkl
secrets {
  environment { "GH_TOKEN"; "OPENAI_API_KEY" }
}
```

FAM reads only these variables. `fam plan`, `fam apply`, and `fam verify` stop when a variable is not set or is empty (CI systems often set an unknown secret to an empty value), and name all of them. `fam check` does not read the values: it compares the listed names with the required secret names. There is no cache.

This source is for CI and other places where the shell does not load the files of FAM. On a machine that FAM manages, each new shell loads the values of the last apply, so FAM would read its own old values. `env.sh` sets `FAM_ENV_LOADED`, and FAM stops when it finds this variable. If you set all listed variables yourself in such a shell, run `env -u FAM_ENV_LOADED fam apply`. A shell from before the first apply with this version of FAM does not have the variable: open a new shell.

### Required secrets

A bundle can list `requiredSecrets`, for example `requiredSecrets { "SENTRY_AUTH_TOKEN" }`.
Plan and apply warn when the secrets of the config do not supply a required name.
Text, JSON, and TOON show the warning. It does not change the exit code.
Absent bundles do not need secrets.

Without `secrets` in the config, FAM removes `~/.config/fam/secrets.env` only when its first line is the FAM header. On the cockpit, the source file must not be `~/.config/fam/secrets.env` itself.

## Bundles

- A bundle entry is a bundle module or `new { bundle = …; state = … }`.
- The `name` identifies a bundle. Two files with the same name are an error.
- A machine entry wins over the global entry with the same name.
- `supported` defaults to `true`. Set it from the machine facts, for example `supported = facts.libc != "musl"`.
- When `supported` is `false`, FAM skips a present bundle and its verify scripts. Plan, apply, and verify show the skip. Text, JSON, and TOON show its reason. A skip does not fail the run.
- `unsupportedReason: String?` gives the reason, for example `"no musl build"`. Without a reason, FAM says the bundle does not support the machine.
- A skipped bundle adds no variables and no PATH entries to `~/.config/fam/env.sh`. FAM replaces this file on each apply, so earlier environment entries from the skipped bundle disappear.
- Files and managed skills from an earlier installation stay on the machine. FAM does not install, update, or remove the skipped bundle. Delete its line or use `state = "absent"` to remove it. Absent bundles ignore `supported`.
- An absent bundle undoes its typed tasks in reverse order (`File`, `Symlink`, `Merge` keys, `Service`, `Linger`, `Package` with an `uninstall` command, `GitHubRelease`), then runs its `uninstall` tasks. FAM cannot undo a `Script`, so it skips scripts. FAM also removes the skill, the Claude link, and the variables of the bundle.

### Deleted bundles

When you delete the line of a bundle, the next apply removes from the machine what FAM made for it. The plan shows each removal under `<name> (no longer in the config)`. FAM undoes the typed tasks in reverse order, before all other tasks. The same happens on a machine that a bundle no longer reaches, for example when you move it from every machine to a tag.

To know what to remove, apply writes `~/.local/state/fam/bundles.json` (mode `0600`) on the machine: for each bundle, the paths, the names of packages, units, and skills, and the names of merged keys, with the SHA-256 of each file, unit file, and merged value that FAM wrote. It has no values, no file contents, and no commands. FAM writes it before the first change, to name what an apply that breaks off can leave behind, and again after the last task. Only the second one gives FAM the right to remove something.

FAM removes an item only when both are true. In all other cases the item stays, and a warning in the plan and the apply names it with the reason:

- **FAM made it.** An apply of FAM created the file or link or wrote its content, installed the package, turned on the service or lingering that was off, or added the merged key. An item that was there before, a merged key that had another value before, a change of only the mode, a failed task, and an apply that broke off do not count. For skills and release binaries, the marker file and the receipt are the proof. A skill folder with the marker of FAM belongs to FAM as a whole: each apply replaces changes in it, and a removal removes the whole folder.
- **It is still the one of FAM.** A file, unit file, merged value, or release binary has the SHA-256 that FAM wrote, and a link has the target of FAM. A link or folder in place of a file stays, but FAM removes its keys from a merged file also through a link (see [Linked files](#linked-files)), when it can write that file. FAM cannot see who installed a package: when you uninstall a package of FAM and install it again yourself, FAM can remove it.

More rules:

- FAM does not remove what the config still uses: the same path, package, service, skill, or merged key, the target of a link, the program of an agent, a program with the same name as the one of a listed package, and the package manager of a listed package. Such an item stays in the record with a warning, and FAM removes it when nothing needs it any more. A bundle with a new name takes over the items of the old one.
- Scripts, `uninstall` tasks, and your own `uninstall` commands do not run, because they are not in the record. To run them, use `state = "absent"`: apply, then delete the line. An absent bundle does not look at the record: it removes its items also when they are yours.
- For a bundle from before this record, FAM has no proof, except for skills and release binaries. The first apply with the record only names the other items, so they stay with a warning after you delete the line. FAM gets the proof when it writes or installs an item again. Use `state = "absent"` to remove such a bundle.
- When FAM cannot check an item now, for example because the package manager is not on the machine or a merged file is not valid, the item stays in the record, and each apply tries again and warns. A failed uninstall stops the apply before all other tasks, like each failed task: remove the item by hand, then apply again.
- FAM removes only whole bundles. A task that you delete from a bundle stays on the machine. Use `state = "absent"` in the task.
- A skipped bundle (`supported = false`) keeps its record. `--machine` changes only the selected machines.
- Do not run two applies for one machine at the same time. A run that changes something stops with an error when the record is not the one that it read. On the cockpit, and before each removal, FAM sees this before its first change. Over SSH, FAM can see it only at the end when its first change is of an item that the record has already, for example a service or a system package. FAM then has no proof for what that run installed.
- Over SSH, an apply that removes a deleted bundle takes two round trips more: one to check the items, which FAM knows only from the record, and one to check the record again before the removal. A plan with such a removal, and each run while an item waits for another try, take the first of the two.
- An entry of the record that is damaged, or from another FAM version, stays as it is. FAM removes nothing for it and warns. When the whole file is not valid, plan and apply stop.
- The home folder of a machine belongs to one machine entry of one project. An apply of another project, or of a second entry for the same user and host, removes the bundles of the first one, as it already does for skills, secrets, and variables. The plan shows this.

## Standard bundles

`@fam/std.pkl` has ready bundles for agent tools, in groups: `bundles { std.networking.portless(); std.media.hyperframes() }`. Each bundle is a function, so that it can take options later. Each bundle uses `fam.Package` when a suitable package exists. It selects the system package for the distribution, or an official npm, uv, Go, or Cargo package. Release downloads remain as fallbacks when no suitable package exists. Skills come from GitHub. CLI bundles do not install browsers or configure services. Language bundles install their named toolchain or manager. Other bundles require their documented runtimes or compilers. A skill without a tool is not a standard bundle: add it with `new fam.AgentSkill { source }` in a bundle of your own.

See the [standard bundle catalogue](std.md) for descriptions, install methods, skills, and required secrets.

Source packages need their build prerequisites before their bundle. Go packages need Go. Cargo packages need a current Rust toolchain and a C compiler. The Rustup bundle installs the manager, without a default compiler. Select the toolchain separately. Source builds need adequate temporary disk space. Set `TMPDIR` to a disk directory if `/tmp` has a small quota.

A bundle removes its previous FAM release binary before a package replaces it. FAM checks the repository and SHA-256 receipt first. A changed binary or receipt stops that task. Downloads from old custom scripts can lack a receipt. Remove those binaries manually if they hide a system package. The Go bundle recognizes and removes its previous FAM toolchain links.

## Services

- systemd: user units in `~/.config/systemd/user/`, system units in `/etc/systemd/system/` (system units need `sudo = true`). FAM sets `XDG_RUNTIME_DIR` for `systemctl --user`. A user unit that must run without a login session also needs a `Linger` task.
- launchd: LaunchAgents in `~/Library/LaunchAgents/` load into the GUI domain of the user (`gui/<uid>`), which exists only while the user is logged in at the screen. Without a GUI session, FAM stops the task with a clear error. Use `scope = "system"` (a LaunchDaemon in `/Library/LaunchDaemons/`) for a service without a login.
- A machine without systemd or launchd (for example Alpine with OpenRC) stops `Service` and `Linger` tasks with a clear error.

## Packages

A `Package` task names a `package`, and FAM installs, updates, and removes it with a package manager. A string is an npm package; an object selects the manager:

```pkl
new fam.Package { package = "agent-browser" }                                       // npm
new fam.Package { package = new { package = "tree"; manager = "apt" } }
```

To use another package manager for a bundle that you cannot change, for example a standard bundle, call `withManager` on it in the config: `std.computer.agentBrowser().withManager("vite")`. The manager applies to every `Package` task of that bundle. In your own bundles, select the manager in the `Package` task.

| Manager | Is it installed? | Install | Update | Remove | Runs as |
|---|---|---|---|---|---|
| `npm` | `npm ls -g` (no global folder yet: not installed) | `npm install -g` | `npm install -g <p>@latest` | `npm uninstall -g` | user |
| `bun` | `bun pm ls -g` | `bun add -g` | `bun add -g <p>@latest` | `bun remove -g` | user |
| `vite` | `vp list -g` | `vp install -g --force` | `vp update -g` | `vp uninstall -g` | user |
| `uv` | `uv tool list` | `uv tool install` | `uv tool upgrade` | `uv tool uninstall` | user |
| `cargo` | Cargo install records | `cargo install --locked` | `cargo install --locked` | `cargo uninstall` | user |
| `go` | `go version -m` | `go install <module>@latest` | the install command | remove the matching binary | user |
| `system` | the selected manager | brew on macOS, or apt, dnf, pacman, apk on Linux | the selected manager | the selected manager | as selected |
| `brew` | `brew list` | `brew install` | `brew upgrade` | `brew uninstall` | user |
| `apt` | `dpkg-query` | `apt-get install` | `apt-get install --only-upgrade` | `apt-get remove` | sudo |
| `dnf` | `rpm -q` | `dnf install` | `dnf upgrade` | `dnf remove` | sudo |
| `pacman` | `pacman -Q` | `pacman -S --needed` | (none: no partial upgrades; `pacman -Syu` updates the system) | `pacman -R` | sudo |
| `yay` | `pacman -Q` | `yay -S --needed` | (as pacman) | `yay -R` | user (yay runs sudo) |
| `apk` | `apk info -e` | `apk add` | `apk add --upgrade` | `apk del` | sudo |

FAM asks the package manager, not `PATH`, whether the package is installed. When the manager itself is missing, the plan shows a change (an earlier bundle can install it), and apply stops with a clear error if it is still missing. `binary` defaults to the package name without its npm scope. Own `install`, `update`, and `uninstall` commands win over the commands of the manager.

Cargo uses `--root ~/.local`. Go uses `GOBIN=~/.local/bin`. Vite+ uses `--force` on install to replace another Vite+-managed global package that provides the same executable. A `PackageRef` can give `names` for each manager, for example `names { ["apt"] = "fd-find" }`. FAM uses the generic `package` name when no name matches the selected manager.

### Updates

A package with an `update` command (or a `package` of a manager with an update) can update on each apply. An update can take minutes, for example a Cargo package that builds from source. So before the apply loop, `fam apply` runs the `fresh_shell` verify scripts of each bundle and agent with such a package, in both shells, at the same time. When a package of the bundle or agent is not installed, the interactive shell starts only after the first shell passes: the script usually fails there, and an interactive shell can search slowly for a missing program. When all checks are satisfied, FAM runs all verify scripts here, and uses the results in step 7 when nothing changes:

- All scripts pass: the tools work, and FAM skips the updates of the bundle. `fam apply --verbose` shows `verify passed, update skipped`.
- A script fails: the updates of the bundle run, as before.
- The bundle has no verify script: FAM skips its updates. `fam apply --verbose` shows `update skipped (no verify script; --update runs it)`.

The other tasks of the bundle do not change: a task with a difference applies, and a missing package installs. After a change, FAM runs all verify scripts again (step 7). `fam apply --update` runs the update of each package, without the verify scripts before the loop.

The updates of different bundles run at the same time. These updates run one after the other, in config order:

- Updates of the same bundle or agent.
- Updates that use the same tool: the package manager of the package, or a tool that the `update` script names (for example `brew` or `npm`). `vp` and Node.js tools count as one tool, and so do `cargo` and `rustup`.
- A program and the packages that it installs, for example `rustup` before a Cargo package.

An `update` script must not depend on the update of another bundle in a different way.

FAM updates all packages of one package manager in one command. When this command fails, FAM runs the update of each package alone, so that the error names the package. A failed update stops the updates after it that did not start. The result shows the updates that ran at the same time as they ended.

FAM checks the tasks of the config again after the last update. The verify scripts run at the same time. When a task then needs a change, FAM applies it and runs all verify scripts again.

A `GitHubRelease` task installs a release binary into `~/.local/bin`, without sudo. It supports bare binaries, tar.gz, tar.xz, tar.bz2, and zip. Plan compares the installed version with the latest tag, or a pinned `tag`. FAM checks SHA-256 checksum files when present. See [Package tasks](development.md#package-tasks) for the schema and an example.

On Linux, FAM detects glibc or musl from the machine. On musl, `assets` uses `linux-amd64-musl` or `linux-arm64-musl` when present. Otherwise, FAM uses the plain Linux key. Prefer static or musl builds for the plain Linux keys when available, because they run everywhere.

## Agents

| Agent | Install | Update | Pin | Settings |
|---|---|---|---|---|
| Claude Code | `curl -fsSL https://claude.ai/install.sh \| bash` | `claude update` | `bash -s <version>`, then `claude install <version>` | `~/.claude/settings.json` (JSON merge) |
| Codex | `curl -fsSL https://chatgpt.com/codex/install.sh \| CODEX_NON_INTERACTIVE=1 sh` | the install command again | `sh -s -- --release <version>` | `~/.codex/config.toml` (TOML merge) |
| Antigravity CLI (`agy`) | `curl -fsSL https://antigravity.google/cli/install.sh \| bash` | `agy update`, or `brew upgrade --cask antigravity-cli` for the Homebrew cask | none: `version` is an error | `~/.gemini/antigravity-cli/settings.json` (JSON merge) |
| Gemini CLI | `npm install -g @google/gemini-cli@latest` | the install command again | `npm install -g @google/gemini-cli@<version>` | `~/.gemini/settings.json` (JSON merge) |
| OpenCode | `curl -fsSL https://opencode.ai/v2/install \| bash -s -- --no-modify-path` | `opencode upgrade` | `--version <version>` of the installer, then `opencode upgrade <version>` | `~/.config/opencode/opencode.json` (JSON merge) |

Sources: https://code.claude.com/docs/en/setup, https://developers.openai.com/codex/cli, https://antigravity.google/product/antigravity-cli, https://github.com/google-gemini/gemini-cli, and https://opencode.ai/docs/. Claude Code, Codex, and the Antigravity CLI install into `~/.local/bin`. Gemini CLI installs into the global folder of npm. OpenCode installs into `~/.opencode/bin`. FAM puts this folder first in `PATH`, so that another copy of OpenCode does not hide a pinned version.

The Antigravity CLI does not read `~/.agents/AGENTS.md` or `~/.agents/skills`. With the agent `antigravity`, FAM links `~/.gemini/AGENTS.md` to `~/.agents/AGENTS.md` and `~/.gemini/config/skills` to `~/.agents/skills`. FAM does not replace a folder at `~/.gemini/config/skills`: move its skills into a bundle, then remove the folder. An update that does not change the output of `--version` is "unchanged". The agent updates follow the rules of [Updates](#updates): the `--version` command is the verify script that decides the update.

Gemini CLI needs Node.js 20 or later with npm, and an npm global folder that the user can write. FAM installs it after the bundles, so a bundle can install Node.js. Since June 2026, Google gives Gemini CLI only to Gemini Code Assist Standard and Enterprise licenses and paid API keys. Other accounts use the Antigravity CLI. When Gemini CLI comes from Homebrew, FAM cannot update or pin it and stops with an error, because Homebrew disabled the formula in December 2026. Run `brew uninstall gemini-cli`, then `fam apply` installs it with npm.

Gemini CLI and OpenCode read `~/.agents/skills`, but not `~/.agents/AGENTS.md`. Gemini CLI reads the same `~/.gemini/AGENTS.md` link as the Antigravity CLI. For this, FAM sets `context.fileName` to `["GEMINI.md", "AGENTS.md"]` in its settings. Gemini CLI saves its memories in the first file, so your own `~/.gemini/GEMINI.md` stays yours. To use other names, set `context.fileName` in the `settings` of the agent, and keep `"AGENTS.md"` in the list. OpenCode also reads `~/.config/opencode/opencode.jsonc`, and a key in that file wins over the same key in `opencode.json`. FAM does not read that file: with a pinned version, do not set `update` to `"auto"` there.

A TOML merge writes the file again with sorted keys and without comments. A JSON merge keeps the key order. The settings files of Gemini CLI and OpenCode can have comments, and the file of OpenCode also trailing commas. A merge that changes such a file writes it without the comments, and first saves a copy (`<file>.fam-backup-<time>`). The plan says so. When no key changes, FAM does not touch the file. In the other JSON files, a comment is an error.

## Output and run logs

Text, `--json`, and `--toon` print the same result structure (`internal/output`). Each run writes a JSON lines file to `~/.local/state/fam/runs/<run id>.jsonl` (or `$XDG_STATE_HOME/fam/runs/`): every command with its script, exit code, duration, stdout, and stderr, then the result. FAM does not log the content of files that it reads, nor stdin data. So the diffs of a plan are only in the text output: the run log, `--json`, and `--toon` do not have them.

Exit code of `fam`: `0` when every machine is OK (a plan with changes is OK), `1` otherwise.
