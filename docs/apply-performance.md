# Apply performance

This page records the time of `fam apply` and `fam plan` before and after the performance change of FAM 0.20.x. It also tells how to measure them again.

## Where the time goes

FAM sends each check, apply, update, and verify step to a worker as one `ssh` command. All commands share one ControlMaster connection. A new session on that connection costs approximately two network round trips.

The fleet VPN has a round trip of 60 ms to 210 ms. With 100 ms, one command costs approximately 0.22 s, also when the command itself takes 1 ms. A steady-state apply (nothing to change) of the example fleet sent 160 commands, one after the other. The network wait was larger than all other work together.

The old apply did these steps one after the other:

- It ran the check of each task two times: once before the apply loop (to find conflicts) and once in the apply loop.
- It ran each check and each verify shell alone.
- A package update used six commands, one after the other: find, version, update, find, version, find.
- It evaluated the Pkl config of one machine at a time.

## What changed

- **Checks run at the same time.** A check changes nothing. Plan, the check before the apply loop, and the check of the shell blocks run up to 8 checks of a machine at the same time. The default `MaxSessions` of sshd is 10. When sshd refuses a session, `ssh` opens a separate connection for it, so the command is slower but does not fail. After a connection error, FAM starts no more checks and lets the running checks end. A check must not depend on another check, for example through a lock that only one check can hold.
- **One check for a satisfied task.** A task with a satisfied check before the apply loop does not check again until a task changes the machine. This is also true for a package that then runs its update command. A task that applies a change always checks right before it.
- **Updates make FAM check again.** An update script can change files of other tasks, also without a new version. After an update, FAM checks the next tasks again at the same time, up to and including the next package with an update command, or up to the next task that was not satisfied in the first pass. For that package, FAM also reads the version before its update in the same step. Each of these results, also an error, is the check of its task until a task changes the machine. After an apply or a restart, each next task checks again before it runs.
- **Fewer waits for each package update.** The commands are the same as before, and each has its own timeout. Before the update, FAM uses the check and the version of the step above. After the update, the search for the program and its version run at the same time: both only read. Together they are the full check of the task, so the third search is not necessary. An update now waits for two round trips, not six.
- **Risk.** FAM does not look for the package again right before its update. When another program removes the package during the apply, the update fails. The next apply installs the package again.
- **Verify scripts run at the same time.** Up to 8 `fresh_shell` scripts of a machine run at the same time. The two shells of one script run one after the other. The report keeps the order of the config. The `reconnect` scripts run after them, one at a time. Two verify scripts must not share a fixed port or a file.
- **Machines evaluate the Pkl config at the same time.**

The output of plan and apply does not change.

## Results

Test setup: one Ubuntu 26.04 VM of the acceptance harness (3 vCPU, 4 GB) with the example fleet: 35 tasks, 8 packages with an update command, 3 remote skills, and 24 verify shells. The machine was already applied, so each run changed nothing. A proxy added 50 ms in each direction (100 ms round trip).

| Command | Network | Before | After |
|---|---|---|---|
| `fam apply` | 100 ms round trip | 45.5 s, 45.2 s, 44.9 s | 19.2 s, 18.5 s, 18.7 s |
| `fam plan` | 100 ms round trip | 12.1 s, 11.9 s, 11.8 s, 12.1 s, 11.9 s | 3.5 s, 3.6 s, 3.6 s, 3.5 s |
| SSH commands in one apply | | 160 | 143 |
| SSH commands in one plan | | 46 | 46 |

One more plan run of the new binary took 7.9 s: the skill download from GitHub took 5.4 s in that run. Both binaries do this download in the same way.

Time of each step of one apply with a 100 ms round trip:

| Step | Before | After |
|---|---|---|
| Facts and Pkl evaluation | 1.4 s | 1.2 s |
| Skill downloads and task build | 1.1 s | 1.0 s |
| Checks before the apply loop | 9.5 s | 1.4 s |
| Apply loop (updates and checks) | 25.7 s | 13.4 s |
| Shell blocks | 1.1 s | 0.2 s |
| Verify | 6.5 s | 1.4 s |

The update commands themselves (`claude update`, `rustup update`, `vp upgrade`, and others) take approximately 8 s of the apply loop, one update after the other. The other 5.5 s of the loop is the network wait of the checks and version commands around them (17.8 s before). Their time changes from run to run with the network and the package registries.

The first apply of a new machine takes approximately 28 minutes in the VM. The downloads inside the VM take almost all of that time, for example 17 minutes for rustup. The change does not make these downloads faster.

## Updates only when a verify script fails (0.21.0)

In 0.20.1, each apply ran each package update. The update of a Cargo package (for example `uv`, `difftastic`, `hurl`) is `cargo install`, which builds the program from source again. On a machine with some Cargo packages, an apply with a small change took more than 5 minutes.

From 0.21.0, apply runs the verify scripts of a bundle before the apply loop, and runs its updates only when a script fails (see [Updates](how-fam-works.md#updates)). `fam apply --update` runs all updates.

Test: the acceptance VM `ubuntu-26.04`, three bundles with a 5 s update each, nothing to change.

| Command | Time |
|---|---|
| `fam apply` (all verify scripts pass) | 0.4 s |
| `fam apply --update` | 15.5 s |

## Fewer round trips for each apply

An apply over SSH was still mostly network wait: each verify shell was one SSH session, each step of a task was one round trip, and a change of the environment started a new session. FAM now sends more work in each round trip. This needs Python 3 on the worker, and Linux, or macOS with `env -0` (see below). Other machines work as before.

- **Verify shells start on the machine.** The worker process reads the environment that sshd gave to its login shell from `/proc`, before any startup file ran. It starts each verify shell with it: `$SHELL -c <script>`, and the interactive shell with a new terminal. All shells of a machine need one round trip.
- **Tasks run in chains.** FAM sends a run of tasks in one batch. A file, link, or skill write has the state that the check found, and runs only when the machine still has it. A script or package sends its check, its command, and its check again. A satisfied task sends the reads of its check. The first other result stops the batch, and FAM continues with that task in the normal way.
- **No new session for a changed environment.** The worker reads the environment of a new login shell when a startup file changed. Only a change of `/etc/environment`, `~/.ssh/environment`, or `~/.pam_environment` starts a new session.
- **No new connection when nothing changed.** A `reconnect` script uses the current connection when FAM changed nothing after it was opened, and the files for login, groups, limits, and sshd are the same.

`go run ./bench`, 3 local workers, 60 ms round trip. "Fleet" is a project with 8 more bundles (64 more tasks, 30 verify scripts in total) and no `reconnect` script. Its install commands take no time.

| Command | 0.23.5 | Now | Change |
|---|---:|---:|---:|
| `fam apply`, fleet, new machines | 12.77 s | 0.94 s | -92.6 % |
| `fam apply`, fleet, nothing to change | 2.13 s | 0.38 s | -82.1 % |
| `fam apply --update`, fleet | 3.86 s | 0.76 s | -80.4 % |
| `fam apply`, nothing to change | 1.40 s | 0.22 s | -84.4 % |
| `fam verify` | 1.10 s | 0.18 s | -83.4 % |
| `fam apply`, new machines | 3.59 s | 1.12 s | -68.8 % |
| `fam apply --update` | 1.48 s | 1.05 s | -28.7 % |

The two rows with the smallest change have a `reconnect` script after a change. It needs a new SSH connection, and the handshake alone takes approximately 9 round trips (0.6 s).

The time of installs, downloads, and updates does not change.

## Less waiting on the cockpit and on macOS

On a Mac, a steady apply was still slow, also without a network between FAM and the machine. The run log showed two waits. A verify script that asks a network service (for example a login check of 2 s) ran in two shells, one after the other. And FAM waited for GitHub (the releases of the skills) before it started the verify scripts.

- **The two shells of a verify script run at the same time.** The slowest script now counts once, not twice.
- **Verify does not wait for GitHub.** When all other checks are satisfied, FAM starts the verify scripts while GitHub answers. When a skill then needs a change, FAM waits for the scripts, applies the change, and runs all scripts again.
- **One question less in a row.** FAM remembers the latest release of a skill repository, and asks whether its archive changed at the same time as it asks for the latest release.
- **macOS workers use the worker process for verify and chains.** macOS hides the environment that sshd gives to the login shell. The worker builds it, starts a test shell with it, and compares all variables with the real shell. With any difference, FAM uses SSH sessions as before.

Test setup: a Mac mini (12 CPUs, macOS 27), 28 verify scripts in 56 shells, of which three ask a network service. The slowest one needs 2.2 s. Median of 4 runs of `fam verify`.

| Machine | 0.23.6 | Now | Change |
|---|---:|---:|---:|
| Cockpit | 5.55 s | 2.35 s | -58 % |
| Worker over SSH | 5.82 s | 2.52 s | -57 % |

`fam apply` with nothing to change, 4 skills from GitHub, and scripts that wait for the same times: 5.67 s before and 2.25 s now on the cockpit, 5.71 s before and 2.33 s now over SSH.

FAM itself needs approximately 0.1 s of this time. The slowest verify script sets the rest, so a faster script makes the apply faster.

## Updates at the same time

`fam apply --update` ran one update after the other. Most updates find nothing new, but each one asks a server and waits for the answer.

- **Updates run at the same time**, when they do not use the same tool (see [Updates](how-fam-works.md#updates)).
- **One command for each package manager.** Seven Vite+ packages needed seven commands of 0.5 s to 0.9 s. One command for all of them needs 0.9 s.
- **One check after all updates.** FAM checked all next tasks after each update. The verify scripts now start with this check.
- **Updates do not wait for GitHub.** FAM asks for the latest release of the skills while the updates run, when the skills are already on the machine.
- **apt makes its package cache one time.** `apt-get update` made it, and `apt-get install` made it again.
- **Verify shells have the terminal type `dumb`,** as on the cockpit. With another type, `gh` 2.108 asks the terminal for its colors, and waits 5 s because nothing answers. This is also faster for `fam apply` and `fam verify`.

Test setup: a real fleet project with 81 tasks, 17 packages and agents with an update, 4 skills from GitHub, and 42 verify shells. T3 Code and all secrets are left out. All programs already had the latest version. The Linux worker is a VM with 12 CPUs (Ubuntu 26.04). The macOS worker is a Mac mini (12 CPUs, macOS 27) with a separate home folder and Homebrew. Median of 2 to 4 runs of 0.23.7 and 2 to 8 runs of the new version. On Linux, a request to the npm registry replaced `bun upgrade` for both versions, because the test network had no more anonymous GitHub API requests.

| Machine | 0.23.7 | Now | Change |
|---|---:|---:|---:|
| Linux worker, 60 ms round trip | 16.1 s | 3.1 s | -81 % |
| macOS worker | 30.1 s | 4.1 s | -86 % |
| macOS cockpit | 23.2 s | 3.9 s | -83 % |

The slowest tool now sets the time: `apt-get update` on Linux, and `brew update` on macOS. When there is a new version, its download and its install add their own time, as before.

## Measure again

Prerequisites:

- A base image of the acceptance harness (see [the acceptance harness](acceptance.md)).
- A test project that uses the VM as its only machine. Copy `examples/fleet`, and change `machines.pkl` and the secrets file.

1. Boot a VM:

   ```sh
   go run ./acceptance up ubuntu-26.04
   ```

2. Write an SSH config with a slow alias. The `HostName` of the slow alias must be different, because the ControlMaster socket name contains it:

   ```
   Host fam-ubuntu-26-04-slow
     HostName slow-vm
     ProxyCommand python3 scripts/bench/delayproxy.py 127.0.0.1 2261 50

   Host fam-ubuntu-26-04 fam-ubuntu-26-04-slow
     HostName 127.0.0.1
     Port 2261
     User fam
     IdentityFile ~/.cache/fam-acceptance/id_ed25519
     IdentitiesOnly yes
     StrictHostKeyChecking no
     UserKnownHostsFile /dev/null
     LogLevel ERROR
   ```

3. Set `address = "fam-ubuntu-26-04-slow"` in `machines.pkl` of the test project.
4. Run apply one time to install the tools. Then measure a steady-state apply:

   ```sh
   python3 scripts/bench/tsrun.py fam apply --ssh-config <ssh config>
   ```

5. Read the run log for the number of commands, their time, and the slowest commands:

   ```sh
   python3 scripts/bench/analyze.py ~/.local/state/fam/runs/<run>.jsonl
   ```

The run log writes each command when it ends, with its duration in `durationMs`.
