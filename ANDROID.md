# xot blueprint

Why: nod needs 2 cores and 8 GB (Node 24, PostgreSQL 17, Docker containers with 8 GB limits). xot is one Go binary and one SQLite file on an old phone with 1 GB of RAM or more (not tried on one). Tokens are the running cost.

## Targets (first readings in Results, none from Termux)

Under 150 MB RSS in total: daemon idle 40, run peak 60, SQLite cache 8, poller and SSE 10.

## Settled

- Go with cgo and the NDK clang. `CGO_ENABLED=0` breaks DNS on Android (no `/etc/resolv.conf`, falls back to 127.0.0.1:53). A `GOOS=linux` build may die with SIGSYS.
- One OpenAI-compatible Chat Completions adapter.
- Vault key in a 0600 file. Protects casual reads and backups, not a same-UID attacker.
- Plain HTTP fetch with the OWASP SSRF rules. No browser, local or remote (headless Chromium is about 1.3 to 1.8 GB per session).
- Telegram long polling is the remote channel. The web UI listens on 127.0.0.1 only.
- A missed schedule run catches up once inside a window. Approvals are allow-once with an expiry.
- One task per chat message and per schedule fire, each with its own cost cap.
- Out: Docker, Composio, WhatsApp, embeddings, speech, MCP, Tailscale and tsnet (until measured), remembered approvals.

## Android constraints

- Run the binary from Termux's home. Shared storage is `noexec`.
- Install Termux, Termux:API and Termux:Boot from one source (F-Droid or GitHub).
- Disable battery optimisation for Termux and Termux:Boot. `termux-wake-lock` is only partial protection.
- Plugged in, the phone mostly avoids Doze. OEM battery managers can still kill Termux.
- Use threads, no forked children, because of the phantom process killer (32 child limit, inferred from secondary sources).
- A phone held at 100% on a charger ages faster. Use the built-in 80% limit, or a Shelly Gen2 plug (`Switch.Set`) with a 40 to 80% band. The band is a design choice. Keep a plug-side timer as fallback.
- No inbound port: carrier NAT. Telegram `getUpdates` works outbound.

## Build and run

Build with the `sqlite_fts5` tag, or `memory_fts` fails with `no such module: fts5`.

```bash
CGO_ENABLED=1 GOOS=android GOARCH=arm64 \
  CC="$ANDROID_NDK_HOME/toolchains/llvm/prebuilt/<host-tag>/bin/aarch64-linux-android21-clang" \
  go build -tags sqlite_fts5 -o xot ./cmd/xot
```

`<host-tag>` is `darwin-x86_64` on macOS with NDK 27. Built binary: 14.8 MB, arm64 PIE.

`xot serve --no-auth` skips the login token (the UI is still bound to 127.0.0.1, but any local app can reach it). Off by default.

Boot script `~/.termux/boot/start-xot` (restart loop and boot start tested): `termux-wake-lock`, then `while true; do ~/xot/xot serve --no-auth >> ~/xot/stdout.log 2>&1; sleep 5; done` with absolute paths. The phone's copy runs with `--no-auth` for testing: remove the flag when testing is done. The loop restarts a dead daemon. `xot serve` writes its own log to `~/xot/xot.log` and rotates it at 1 MiB to `xot.log.1`. `stdout.log` only gets the login token, the serving line and fatal start errors, and is never rotated.

Backup: `xot backup <path>` (`VACUUM INTO`). Copying `xot.db` alone loses the WAL. Back up `vault.key` separately, off the phone.

Update: back up, stop the daemon, swap the binary. Migrations key on `PRAGMA user_version`: after a migration, restore the backup together with the old binary.

## Device checks (open)

Run on the phone, record Android version, model and Termux build.

1. `grep MemAvailable /proc/meminfo` idle and under load, after reboot and after 24 hours.
2. `grep VmRSS /proc/<pid>/status` after 1 hour idle and after load.
3. Heartbeat every minute, screen off, unplugged, 8 hours. Repeat with the wake lock and with Unrestricted battery.
4. Doze: `adb shell dumpsys deviceidle force-idle`, then `unforce`. Does the heartbeat run?
5. Done, see Results: `cmd/devicecheck/check.sh`: cgo DNS works, `CGO_ENABLED=0` fails, the linux build gets SIGSYS.
6. Does the binary start from `~/xot` after a reboot, locked and unlocked? With Termux:Boot installed: yes, daemon serving 3 minutes after reboot. Lock state at boot not recorded.
7. Battery: `termux-battery-status` every 5 minutes for 24 hours, plus temperature, with and without a charge limit. Is `/sys/class/power_supply/battery/capacity` readable without root?
8. Wall power at idle and under load with a plug meter.
9. Telegram: does `getUpdates` fail with a webhook set? Delete the webhook afterwards.

## Results

Phone, 2026-12-05 (V2250, Android 15, 7.5 GB RAM, `adb shell` as the shell user, not Termux): `cmd/xot` cross-built with NDK 27.0.12077973 starts and serves the web UI on `127.0.0.1:8787` (HTTP 200). Check 2, first reading only: VmRSS 14,192 kB right after start, idle. One real chat run through the daemon (1 message, 1 word reply, succeeded): VmHWM 17,964 kB afterwards. Later reading, idle after that run, duration not timed: VmRSS 17,352 kB, VmHWM 18,740 kB. New process, 6 chat runs through the web UI (clock tool, web_fetch, a long story, memory write, schedule create; 1.9 to 19.7 s each, 36,343 tokens, $0.0062 in total): start 14,976 kB, afterwards VmRSS 21,244 kB and VmHWM 21,336 kB, 9 threads. Not measured: RSS after 1 hour, RSS during a long run, checks 1, 3 to 9.

Phone in Termux 0.119.0-beta.3, 2026-12-05 (V2250, vivo, Android 15, SDK 35, kernel 5.4.281, MemTotal 7,500,380 kB, MemAvailable 2,226,808 kB), check 5 via `cmd/devicecheck/check.sh` on build `a239328`: the android cgo probe resolves `api.telegram.org` (2 addresses). The android `CGO_ENABLED=0` probe fails with `lookup api.telegram.org on [::1]:53: read: connection refused`. The linux `CGO_ENABLED=0` probe dies with SIGSYS in `faccessat2` (syscall 0x1b7) from `exec.LookPath`. Check 5 is done: cgo is required, as settled. Checks 1, 3, 4, 6 to 9 still not run.

Same phone, restart loop: `nohup sh ~/.termux/boot/start-xot &` in Termux started `xot serve` (pid 16879, HTTP 200 on 127.0.0.1:8787). `kill -9` on that pid: the loop started a new daemon within 7 s (pid 17492, HTTP 200, VmRSS 14,232 kB). Termux battery optimisation was set to unrestricted by the user. Check 6, reboot with `adb reboot`, phone left locked: no `xot` process at 1 and 3 minutes of uptime, so `~/.termux/boot/start-xot` did not run. `pm list packages --user 0 termux` lists only `com.termux`: Termux:Boot is not installed for user 0 (a second profile exists, `--user 10` is not readable by the shell). After the user installed Termux:Boot (`com.termux.boot` listed for user 0), a second `adb reboot`: at 3 minutes of uptime `start-xot` (pid 21670, parent Termux) ran for 34 s and `xot serve` (pid 22349) for 18 s, HTTP 200 on 127.0.0.1:8787, VmRSS 8,444 kB, VmHWM 12,932 kB. The keyguard was not showing at the check, and the lock state during boot was not recorded. Unexplained: the script started about 2.5 minutes after boot, and `xot` 16 s after the script, not at once. Not verified: Doze, screen-off behaviour, a reboot with a known locked screen.

Build host, 2026-12-05 (macOS arm64, Go 1.27.1, NDK 27.0.12077973): `cmd/xot` builds with `GOOS=android CGO_ENABLED=1`. The probe in `cmd/devicecheck` builds three ways: android with cgo, android with `CGO_ENABLED=0`, linux with `CGO_ENABLED=0`.

Laptop idle RSS: 12.9 to 15.8 MB.

Phone: only the readings above. Checks 1, 3 to 9 were not run.
