![xot: self-hosted AI tasks on cheap hardware](docs/banner.svg)

# xot

xot is an agent loop that runs tasks on a schedule for you. It is like nod, but a lot simpler, and it runs on cheap hardware.

nod needs at least 2 cores and 8 GB of RAM to self-host. xot is one Go binary and one SQLite file.

Be warned: it was vibe coded with Fable 5.2 (max effort) in a weekend.

I wanted something I can host myself on a cheap device. If you have an old Android phone, I recommend using it (xot runs under Termux).

The memory target is under 150 MB in total. Measured on one phone (Android 15, 7.5 GB RAM, run from `adb shell`): 15 MB at start and a 21 MB peak after 6 chat runs. Not measured yet: Termux, Doze, and a full hour of idle. xot itself should fit on a phone with 1 GB of RAM, but I have not tried one.

It has only the features I need, because I built it for myself. Feel free to open an issue.

Currently supported:
- OpenAI-compatible providers (Chat Completions API)
- Outlook or Gmail for mail
- Telegram

WhatsApp is not supported. It needs a whole browser with a session, and even in nod that is not reliable. I have no plans to add it.

## Build and run

```bash
go build -tags sqlite_fts5 -o xot ./cmd/xot
./xot serve
```

The web UI listens on `127.0.0.1:8787` only. xot prints a login token once, on the first start.

`./xot serve --no-auth` skips the login. Any app on the same device can then reach the UI and approve actions, so use it only on a device you trust.

Data lives in `~/xot/xot.db`. Make a copy with `./xot backup <path>`.

## Test

```bash
go test -tags sqlite_fts5 ./...
```
