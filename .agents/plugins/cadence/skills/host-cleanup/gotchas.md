# Host cleanup gotchas

Each of these cost time in the 2026-12-12 bootsy cleanup. `<HC>` is the absolute path to `skills/host-cleanup/scripts`, `<scratchpad>` your session's scratchpad directory.

## Permissions: non-root numbers undercount silently

The agent user (e.g. `doki_pen`) cannot read `/home/github-runner`, root's Docker (`/var/lib/docker`, `/var/lib/containerd`) or most of `/tmp`. `du` skips what it cannot read without failing, and `/proc/<pid>/status` of other users' processes hides `VmSwap`. On bootsy the runner folders looked like 2.5G each; the real total was 300G.

- Treat `triage.sh` sizes as lower bounds. For real numbers the owner runs `host-report.sh` with sudo.
- Hooks block sudo. Do not try `sudo`, `su`, `pkexec`, the docker group or any other way around it. Hand the owner the command:

  ```
  ! sudo bash <HC>/host-report.sh --out <scratchpad>/host-report.txt
  ```

- The owner scripts copy their output to `--out` and, under sudo, chown it to `$SUDO_UID:$SUDO_GID`, so you can `read_file` it. They create the file once with `O_EXCL` (bash `set -C`), so they refuse an existing name or any symlink (dangling ones too), and the `--out` directory must exist and not be a symlink. Noclobber still opens an existing non-regular target (e.g. a symlink to a device swapped in during the race window) without `O_EXCL`, so right after opening they check that what was opened is a regular file with one link (`/proc/self/fd/3` on Linux, the path itself elsewhere) and otherwise exit 1 without writing or chowning. A refused `--out` means: pick a new file name, never delete or move the old file for the owner.

## Root runs scripts from an agent-writable checkout

The owner scripts run as root, but the plugin checkout is writable by the agent user. So:

- The `HOST_CLEANUP_*` environment variables exist only for the test suite. The scripts honour them only with `HOST_CLEANUP_TEST=1` and never when really running as root; any other `HOST_CLEANUP_*` makes them refuse. Never hand the owner `sudo -E`, and never retry a refusal with these variables, another user or an edited copy of a script.
- Suggest the owner reviews the scripts, compares `sha256sum` with `origin/main`, or installs a reviewed copy root-owned (`sudo install -o root -g root -m 0755 <HC>/host-cleanup.sh /usr/local/sbin/`).
- Files the scripts read as root under `/home/github-runner` (`.runner`, `.service`) are written by the less trusted `github-runner` user: symlinks and non-regular files are refused or skipped, and their values are validated before use.

## `!` commands get no keyboard input

A script the owner runs through `!` in Claude Code cannot read from the keyboard. A `read -p "Continue? [y/N]"` gets EOF. So the scripts never prompt: dry run is the default and `--apply` acts. If you ever write a prompt, it must default to "no".

## Long scans exceed the 2-minute Bash timeout

Your Bash tool call stops after 2 minutes. `du` over `/` or 31 runner folders takes longer.

- Run triage as `timeout 110 bash "$HC/triage.sh"`; every slow step inside it is wrapped in `timeout` (`--du-timeout`, default 60s).
- Run anything longer in the background, or wrap each part in `timeout N`.
- The owner's `!` commands have no such limit; `host-report.sh` still caps each du with `--du-timeout` (default 600s) and says when it timed out.

## btrfs: df and du don't add up

On btrfs, `df` counts allocated chunks and `du` counts files; snapshots and metadata are in neither the way you expect.

```
btrfs filesystem usage /     # "Device unallocated", Data/Metadata Size and Used (%)
btrfs subvolume list /       # hidden subvolumes
btrfs subvolume list -s /    # snapshots (snapper/timeshift can hold tens of GB)
```

When **Device unallocated ≈ 0 and Metadata use > 85%**, btrfs cannot allocate a new metadata chunk and writes fail with ENOSPC while `df` still shows free space. `host-report.sh` parses `btrfs filesystem usage -b` and prints a `WARN:` line when unallocated < 2 GiB and metadata > 85% (it prints the rule of thumb instead when it cannot parse). Fix: free space first, then

```
btrfs balance start -dusage=10 /     # host-cleanup.sh --btrfs-balance
```

which compacts nearly empty data chunks back into unallocated space. Deleting snapshots is an owner decision. A balance is heavy I/O and needs some unallocated space to work with: free space first, run it off-hours, and keep it out of timers.

## `lsof +L1` false positive

`lsof +L1` (open but deleted files) shows ~2 TB of `/memfd:doublemapper (deleted)` entries. They belong to the .NET `Runner.Listener` of each runner and are virtual memory mappings, not disk. `host-report.sh` filters out `memfd:` lines and counts them separately. Only real deleted files (log files held open by a daemon) matter; restarting that daemon frees them.

## Killing leaked processes

The issues-cli e2e tests leaked issues-service process trees (ticket 858): ~130 processes, 1.5–3 days old, PPID 1, ~2.4G RAM + 2.9G swap.

- Use an age filter so only old processes match and live CI jobs are spared: `pkill -O <secs>` (`--older`). That needs **procps-ng 4+** (Arch, Ubuntu 24.04); Ubuntu 22.04's procps-ng 3.3.17 has no `-O`. `host-cleanup.sh` refuses `--kill-age` below 3600 and refuses to kill (step FAILED) when `pgrep` has no `-O` or no `-a`.
- They ignore SIGTERM. Plan for `-KILL`: the script sends TERM, waits 5s, then KILL.
- `pkill` prints nothing whether it matched or not (exit 1 means nothing matched, not an error). Check what is left with `pgrep -c`:

  ```
  pgrep -c -u github-runner -f -O 86400 'claude-cadence/services/issues'
  ```

- Keep the pattern on **one line**. A pattern wrapped across lines silently matched nothing. The script rejects patterns containing a newline.
- Kill-pattern guards: `pkill -f` matches the whole command line as an extended regex, so a loose pattern kills far more than intended. The script refuses patterns shorter than 8 characters and patterns that `grep -E` matches against sample protected command lines (`Runner.Listener`, `Runner.Worker`, `run.sh`, `agentd`, `systemd`, `sshd: `, `dockerd`, `containerd`). It refuses `--kill-user root` (or uid 0) and the user who ran sudo. Name the leaking program, e.g. `claude-cadence/services/issues`.
- Live-process guard: the sample check misses a pattern that names the real runner folder (e.g. `actions-runner-3`). So before any signal, also in dry run, the script lists the live matches with `pgrep -a -u USER -f -O AGE -- PAT` and prints them. If any matched command line contains `Runner.Listener`, `Runner.Worker`, `run.sh`, `run-helper.sh`, `agentd`, `sshd`, `dockerd`, `containerd` or `systemd`, it refuses that pattern (prints the lines, `kill FAILED`, nothing killed). Use the dry run to see what a pattern would hit.
- One-off form (owner, sudo): `pkill -KILL -u github-runner -f -O 86400 'claude-cadence/services/issues'`.

## Swap stays full after the leak is fixed

Linux does not pull swapped pages back in just because memory is free, so swap shows 100% long after the leak is gone. `swapoff -a` then `swapon -a` empties it, but only safely when **MemAvailable > swap in use + headroom** (otherwise the OOM killer runs). `host-cleanup.sh --swap-reset` reads `/proc/meminfo` and skips unless MemAvailable exceeds swap used plus max(1 GiB, 10% of MemTotal).

`swapon -a` only enables swap listed in `/etc/fstab`. **zram devices** (`zram-generator`, `zramswap`) and **systemd `.swap` units** are not in fstab, so `swapoff -a` turns them off and `swapon -a` leaves them off. The script records the active devices and their priorities first (`swapon --show=NAME,PRIO`, or `/proc/swaps`), runs `swapon -p PRIO -- DEV` for each one still missing afterwards (plain `swapon -- DEV` when the priority was negative, i.e. the kernel's automatic one; otherwise zram at priority 100 would come back below a disk swap file), and reports `FAILED: SWAP DEVICES STILL OFF` with the list if any stay off. A zram device that was reset may need its unit restarted (`systemctl restart systemd-zram-setup@zram0.service` or `systemctl start dev-zram0.swap`).

## Removing a runner

Three steps, and all need the owner's explicit OK naming the runners.

1. **GitHub busy check first.** IDs and state:

   ```
   gh api repos/<owner>/<repo>/actions/runners --jq '.runners[] | "\(.id) \(.name) \(.status) busy=\(.busy)"'
   ```

   Skip any runner with `busy=true`.
2. **Host** (owner, sudo): stop, disable and delete the `actions.runner.<owner>-<repo>.<name>.service` unit, `systemctl daemon-reload`, delete the runner folder. `remove-runners.sh` does this for explicitly named absolute folders (dry run, then `--apply`). It validates every folder before touching any and refuses the whole run (exit 2) for: the runner root, `/`, relative paths, unexpanded globs, folders that are not real direct children of `--runner-root` (pass the `pwd -P` path), a `.runner` or `.service` that is missing/a symlink/not a regular file, a `.runner` whose `agentName`, `agentId` or `gitHubUrl` is malformed (only `https://github.com/OWNER[/REPO]`; GitHub Enterprise URLs are refused: unregister those in the GitHub UI), a unit name that is not `actions.runner.<OWNER>-<REPO>.<agentName>.service` (`<OWNER>` alone for an org runner), and a unit file in `/etc/systemd/system` that is a symlink, not a regular file, or whose `WorkingDirectory=`/`ExecStart=` does not name the runner folder (`.runner`/`.service` are written by the runner user; the root-owned unit file is the check that it really runs this folder). A missing unit file (dead runner) is fine. The runner service may have shortened a very long name; such a runner is refused and must be removed by hand. At run time it skips runners whose `Runner.Worker` is running. `systemctl stop` exit 5 (unit not loaded) and a `disable` of a unit that no longer exists are fine for a dead runner; any other failure keeps the folder.
3. **GitHub unregister** (you, with your gh auth; root under sudo has none): `remove-runners.sh` prints shell-quoted lines per runner (busy check, then delete). Before running one, check that its owner/repo and runner name are on the list the owner approved:

   ```
   gh api -X DELETE repos/<owner>/<repo>/actions/runners/<id>
   ```

A dead runner (failed systemd unit, offline on GitHub but still registered) is removed the same way. Personal accounts cannot share runners across repos, so every repo needs its own pool; a shared pool (fewer runners overall) needs a GitHub organization.

## zsh does not word-split `$var`

In zsh, `ids="1 2 3"; for id in $ids; do ...; done` runs **once** with the whole string. The agent's shell may be zsh. Use an array (`ids=(1 2 3); for id in "${ids[@]}"`) or a literal list (`for id in 1 2 3`), or run the printed `gh api` lines one by one.

## Docker volumes can hold real data

`docker image prune -a` removes every image no container uses, **including images built locally that exist in no registry**; they are gone until rebuilt. On a CI host that is usually fine (CI rebuilds them); ask first if the host keeps hand-built images.

Dangling volumes (no container attached) are often local databases from dev stacks. `host-report.sh` lists them with sizes under "DO NOT delete without owner OK". Ask per volume; then the owner runs `docker volume rm <name>`. Never run `docker volume prune` or `docker system prune --volumes` blind; `host-cleanup.sh` never does.

## /tmp is tmpfs

On bootsy `/tmp` is tmpfs, so files there use RAM (and swap). Flutter tests leave `/tmp/flutter_tools.*` directories (~5G). `host-cleanup.sh` deletes only directories matching that name, directly in `/tmp`, older than `--tmp-age-hours` (default 6), without following symlinks.

The age check is a heuristic for "no build is using it". A directory's own mtime does not change when a file deep inside is written, so the script also keeps a dir when anything inside changed within `--tmp-age-hours` (`find -mmin`), and, best effort, when `lsof +D` shows open files under it (with only `fuser`, it checks the dir itself; with neither it says so and relies on the times). Only "lsof exit 1, no output" counts as not in use; a timeout or any other exit keeps the dir. All `lsof +D` calls share one 300 s budget (each capped at what is left); once it is spent the remaining dirs are kept with a note, and a later run checks them. A long-running test that writes nothing for hours can still lose its dir; raise `--tmp-age-hours` or `--skip-tmp` while such jobs run.

<!-- Generated by scripts/sync-agy.py from skills/host-cleanup/gotchas.md. Do not edit by hand. -->
