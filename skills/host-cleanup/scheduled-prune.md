# Scheduled pruning (optional)

A weekly systemd timer keeps the rebuilt/redownloaded caches from filling the disk again. It is the owner's decision; the owner installs it with sudo. Hand over the files below and the install commands; do not install it yourself.

The timer prunes only images, build cache, package cache and journal. **It must never prune docker volumes** (no `docker volume prune`, no `docker system prune --volumes`): volumes can hold real data.

## /etc/systemd/system/host-prune.service

```ini
[Unit]
Description=Weekly prune of docker images, build cache, package cache and journal
After=docker.service

[Service]
Type=oneshot
Nice=19
IOSchedulingClass=idle
# Images not used by a container and older than a week. Never volumes.
# This also deletes locally built images that are in no registry.
ExecStart=-/usr/bin/docker image prune -a -f --filter until=168h
ExecStart=-/usr/bin/docker builder prune -a -f --filter until=168h
# Arch (needs pacman-contrib): keep the installed and one older version.
ExecStart=/usr/bin/paccache -rk2
# Debian/Ubuntu instead of paccache: ExecStart=/usr/bin/apt-get clean
ExecStart=/usr/bin/journalctl --vacuum-size=500M
```

Why each prefix is (or is not) there:

- The two docker lines keep the `-` prefix: when docker is stopped or not installed they fail, and that must not stop the package and journal steps. A docker failure still shows in `journalctl -u host-prune.service`.
- `paccache` and `journalctl` have no `-`: if one fails, the unit ends `failed` (visible in `systemctl --failed` and `systemctl status host-prune.service`) instead of hiding it. A `paccache` failure skips only the journal vacuum after it, and the failed unit says so.

**`paccache -rk2` rather than `pacman -Sc`:** `pacman -Sc` deletes every cached package that is not the installed version, so after a bad upgrade there is nothing to downgrade to without the network (and the Arch Archive). `paccache -rk2` keeps the installed version plus one older one, which is enough to roll back with `pacman -U /var/cache/pacman/pkg/<old>.pkg.tar.zst`, and still frees most of the cache. Without pacman-contrib, install it (`pacman -S pacman-contrib`) rather than falling back to `pacman -Sc` in a timer.

**No btrfs balance in the timer.** `btrfs balance` rewrites chunks: heavy I/O for minutes to hours, it needs some unallocated space to move chunks into, and it slows every job on the host while it runs. Run it by hand, off-hours, only when `host-report.sh` warns about unallocated space (`host-cleanup.sh --btrfs-balance`, which uses `-dusage=10`, the cheapest form).

## /etc/systemd/system/host-prune.timer

```ini
[Unit]
Description=Run host-prune weekly

[Timer]
OnCalendar=Sun 04:00
RandomizedDelaySec=1h
Persistent=true

[Install]
WantedBy=timers.target
```

## Install (owner)

Write the two files (the agent can put copies in its scratchpad), then:

```
! sudo install -m 0644 <scratchpad>/host-prune.service <scratchpad>/host-prune.timer /etc/systemd/system/
! sudo systemctl daemon-reload
! sudo systemctl enable --now host-prune.timer
```

Check it: `systemctl list-timers host-prune.timer` (next run) and `journalctl -u host-prune.service` (last run's output). Run once now: `sudo systemctl start host-prune.service`.

To make the journal limit permanent instead of vacuuming weekly, set `SystemMaxUse=500M` in `/etc/systemd/journald.conf` and restart `systemd-journald`.

Leaked processes and runner pools are not timer material: leaks need a fix in the leaking test suite (file a ticket), and runner removal needs the owner's OK per runner.
