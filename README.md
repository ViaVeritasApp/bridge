# bridge

A small Go service that connects a computer or a server to ViaVeritas. It does
what its features allow there: today, syncing the folders chosen on it to Files,
serving their files on the LAN, saying what the computer is and how it is doing,
measuring its way to ViaVeritas, telling what happens to it, updating itself to
signed releases, and running terminals and commands from ViaVeritas when the
computer allows them. It keeps a connection to ViaVeritas's gateway and
heartbeats on it so ViaVeritas knows it's online, installs as a system service and keeps running across reboots. Syncing
a folder is optional.

## What it does

- **Watches** the folders it syncs and, every scan interval (default 15s), diffs them
  against an on-disk index (`index.txt`), detecting creates, edits, deletes and
  renames.
- **Syncs** that diff to the ViaVeritas API.
- **Serves** its files to the CRM over the LAN (`GET /files`, `/healthz`), on
  links the API signs.
- **Takes changes** made in the CRM (move, rename, delete) from the API over the
  connection it keeps open to the gateway, and carries them out on disk.
- **Heartbeats** on that connection and picks up the TLS certificates the API provisions.
- **Reports** what the computer is (inventory) and how it is doing (metrics), and
  runs speedtests to ViaVeritas when asked (see "Monitoring").
- **Runs terminals and commands** opened from ViaVeritas, as who the computer
  chose, while it allows them (see "Terminals and commands"), and an AI
  assistant's shell for the window a member armed (see "AI sessions").
- **Goes direct** to the member's browser over WebRTC when it can, and
  **records** terminals and commands itself (see "Direct sessions and
  recording").
- **Updates itself** to releases ViaVeritas signed when someone asks, and goes
  back to the version before when a new one doesn't reach ViaVeritas (see
  "Updates"); always says when it starts, stops or crashes (see "Telemetry").
- Runs as a **system service** (launchd / systemd / Windows SCM) with
  auto-restart.
- Each of its **features** is switched on this computer and in ViaVeritas, and
  runs only while both allow it (see "Features").

## Quick start

The quickest way is the one-line install that ViaVeritas's pairing dialog (Bridges,
Pair a bridge) shows for the system chosen, its pairing code written in:

```sh
curl -fsSL 'https://api.viaveritas.app/bridges/install.sh?code=<code>' | sudo sh      # Linux, macOS
[Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor 3072; irm 'https://api.viaveritas.app/bridges/install.ps1?code=<code>' | iex   # Windows, PowerShell as administrator
```

The Windows line turns TLS 1.2 on first: Windows PowerShell 5.1 on an older Windows
doesn't offer it until asked, and `irm` fetches the script before it could ask.

The script downloads the latest signed release for the computer, checks its size
and SHA-256 against the release's signed sums, runs `bridge version` to see that
the program starts there, then runs `bridge install --pair <code> --api-url <url>`
from its temporary folder. That installs and starts the service as `install` does,
claims the code for the installed bridge as `pair` does, and prints the name it
paired as. Fetching the script never uses the code up: the claim does. A bridge
already paired here is left as it was (exit 3), and the script says how to pair it
with the code instead. Exit codes, of the script and of `install --pair`:

| Code | Meaning |
| --- | --- |
| 0 | Installed, paired and running. |
| 1 | Anything else failed (the log line says what). |
| 2 | Wrong usage: not root or administrator (the script), a malformed code, `--api-url` without `--pair`, `--pair` with `--migrate-from` or `--config`. |
| 3 | The installed bridge is paired already: nothing was changed. |
| 5 | The code is unknown, expired or used already. |
| 6 | No signed release for this computer (the script). |
| 8 | The organization has as many bridges as its plan allows. |

After a refused claim (5 or 8) the bridge stays installed and waits to be paired:
`sudo /opt/viaveritas/bridge/bridge pair <new code>`.

Or by hand: unpack a release anywhere (Downloads is fine), then:

```sh
sudo ./bridge install                # copy into /opt/viaveritas/bridge, register + start the service
sudo ./bridge pair <code>            # --api-url https://api-dev.viaveritas.app outside production
sudo ./bridge folder add /path/to/files   # optional: as many as you like, none inside another
```

A service installed before pairing waits for it, and starts working the moment
the bridge is paired.

Or double-click `bridge` (`bridge.exe` on Windows): it opens a terminal window,
asks for the computer's password there (Windows asks for an administrator
first instead), and opens the setup guide in the browser (see "Guided setup").

On macOS the first double-click of a downloaded copy is blocked ("Apple could
not verify…"), because the program isn't signed by an Apple developer: choose
Done, then System Settings › Privacy & Security › **Open Anyway**, and
double-click it again. A copy downloaded with `curl` or unpacked with `tar` in
Terminal isn't blocked. `xattr -dr com.apple.quarantine bridge` does the same
from Terminal.

## Where it lives

`install` copies the program into `/opt/viaveritas/bridge` (`C:\opt\viaveritas\bridge`
on Windows) and registers the service from there, so the folder it was unpacked
in doesn't matter and can be deleted. Its state lives there too: `config.json`
(bridge ID, token, API URL), `index.txt`, `logs/` and `tls/`, **whichever copy
of the program runs**. A copy run again from Downloads finds the same paired
bridge, never a second one:

- `install` from a newer copy updates the installed program (stopping the
  service, replacing it, starting it again) and keeps the pairing and folder;
  from the same version it reinstalls; from an older one it refuses
  (`--force` overrides). `bridge version` prints a program's version.
- The setup wizard says which of those it is and offers Update, and its done
  screen offers it too once the bridge is paired.
- A bridge set up beside its program before installs copied themselves keeps
  working where it is, on the settings beside it while only administrators can
  change them. `sudo ./bridge install --migrate-from <that folder>` brings in
  its pairing, synced folders, file index and certificate. Its remote features,
  who sessions run as, the logs it shares and its notices start from their
  defaults, to be chosen again. A folder or a `config.json` another account
  could change is refused.

macOS keeps background services out of Desktop, Documents, Downloads, iCloud
Drive and other disks. A synced folder there needs Full Disk Access for
`/opt/viaveritas/bridge/bridge` (System Settings › Privacy & Security › Full
Disk Access); the wizard says so when such a folder is chosen. Terminals,
commands, AI sessions and file browsers need it too: what the bridge starts
takes its privacy identity, whichever account it runs as, so without it a shell
reads "operation not permitted" there (a `.zshrc` that sources a file in
Documents fails as it starts). The bridge finds out by opening macOS's privacy
database (`/Library/Application Support/com.apple.TCC/TCC.db`), which only a
program with Full Disk Access may open, checked again at most every 30
seconds. When the access is missing, each session's `stream_info` carries
`full_disk_access: false` for the portal to say so, and the log warns with the
System Settings path.

## Folders

A bridge syncs several folders, each a folder of its own inside the bridge's
folder in Files under the name it gives it (its own name, ` 2` when taken):
`/Users/anna/Scans/2026/a.pdf` in the folder called "Scans" is
`/Scans/2026/a.pdf` to the API, in sync, commands and download links alike.

- They never overlap: a folder can't be one synced already, inside one, or
  hold one, nor hold or sit in the bridge's own files (`config.json` would
  sync). Folders are compared with links resolved, ignoring case on macOS and
  Windows. At most 50.
- A file's identity (`inode` to the API) is its folder's id with its inode
  (`<folder id>:<inode>`; the file index on Windows): unique across disks, and
  kept when a drive is mounted again under another device number. The id comes
  from the folder's path. A folder's scan doesn't cross into another disk
  mounted inside it.
- A folder that can't be read (an unplugged drive, one macOS keeps the service
  out of), or a subfolder of it, keeps its files in Files as they were, until it
  is back: a full sync names it in `unavailable`.
- Links aren't followed, and a file with other names (hard links, on macOS and
  Linux), a pipe or a device isn't synced; the log says which were left out.
- Renaming one moves its files in Files (the same files); removing one takes its
  files out of Files and changes nothing on the computer. The portal can't do
  either: a synced folder is the bridge's.
- A file moves only within its folder: commands moving it to another, or
  renaming or deleting a folder itself, are refused (`invalid`).

`bridge folder list|add <path> [--name N]|rename <name|path> <new>|remove <name|path>`
change them; the service notices within seconds and scans at once, so no
restart is needed. A bridge without folders syncs nothing, and Files shows no
folder for it.

## Features

What the bridge does is a list of features (`internal/config/features.go`; the
API's `bridge-features.ts` and the portal's `BridgeFeatures` keep the same):
`files`, `inventory`, `inventory_personal`, `metrics`, `speedtest`, `logs`,
`terminal`, `proxy`, `files_remote` (working on the computer's files from
ViaVeritas, see "Files on the computer") and `ai_sessions` (an AI assistant's
shell, see "AI sessions"). A version lists only those it has (`Built`), and
reports them with every heartbeat among its capabilities, with `updates` when it
updates itself (no switch: see "Updates"). Telemetry is no switch either: it is
always on.

- Each feature has two switches: one on this computer (`features` in
  `config.json`; the dashboard's Features view or `bridge features
  enable|disable <feature>`) and one in ViaVeritas (`portal_features`, as the
  heartbeat's answer or a `features` send last said). It runs only while
  both allow it: switched off here, ViaVeritas can't turn it on.
- `inventory_personal` (who is signed in) and the remote ones start off here;
  the rest start on.
- **The remote ones** (logs, terminal, proxy, files_remote, ai_sessions) have someone act on the
  computer from ViaVeritas: they start off here, and `bridge pause` stops them
  all at once, whatever the switches say, until `bridge resume`.
- **Files off** stops syncing the folders, refuses commands and downloads; the
  folders and their index stay as they were.
- The service reads its settings again within two seconds of a change (no
  restart), and closes whatever a feature switched off had open.

## Guided setup

`sudo ./bridge setup` (or `./bridge`, or a double-click, which ask for the
password in the terminal first) opens a
local dashboard in the browser, served on `127.0.0.1` to that browser alone: a setup guide (install, pairing, and folders if wanted) until the bridge is set up,
then what it is doing (the service, files in sync, ViaVeritas's last answer,
free space, version, secure address, what needs looking at), its folders (add,
rename and remove them, each with its files and free space) with a preview of
the next sync, its connection and pairing (with its connection to ViaVeritas as
the running service says), its features (both switches, pausing remote access, who terminals run as, what
the logs ViaVeritas may read, the AI sessions open (who armed each, why, since
and until when) and what else ViaVeritas has open on the computer, each with
End), the live log (searched, filtered
by level and by source, following new lines while scrolled to the end),
and its settings (port, scan interval, hidden files, log folder; Install while
it isn't installed, then Update, Restart and Uninstall). What it runs goes into
the bridge's log, marked `[setup]`, where Activity and `bridge logs` show it.
Headless / SSH installs use the CLI commands.

The address it opens carries a key that works once. The browser trades it for a
session cookie (`HttpOnly`, `SameSite=Strict`) that the page and every call it
makes need, each call with the page's token as well; another account on the
computer that finds the port gets nothing. The address reaches the browser
through a page written to a folder of the operator's own in the temporary
folder, never through a command line, which every account can read, and the
browser opens as the person who started the setup (through sudo, pkexec or the
macOS password dialog). The terminal prints the address too, for a browser that
didn't open (a browser installed as a Snap can't read that folder): it works
once, so another browser needs the setup started again. Closing the page stops
the server, after any command it started has finished.

## Commands

`configure`, `install`, `pair`, `uninstall`, `folder add|rename|remove`, `features
enable|disable`, `pause`, `resume`, `sessions`, `update`, `updates` and `log-sources` require root
(Linux/macOS) or Administrator (Windows); `status`, `preview`, `features list`
and `logs` do not. `--config <path>`
overrides the config location for any command.

| Command | Description |
| --- | --- |
| `folder list\|add\|rename\|remove` | The folders it syncs (see "Folders"). |
| `configure [flags]` | Write `config.json` and restart the service. |
| `install [--force] [--migrate-from <folder>] [--pair <code> [--api-url <url>]]` | Copy the program into the install folder, register and start the service (see "Where it lives"). With `--pair`, then claim the code for the installed bridge, unless it is paired already (see "Quick start" for its exit codes). |
| `version` | Print the program's version. |
| `pair [code\|-] [--api-url <url>]` | Claim a pairing code and persist the bridge ID/token (API: `https://api.viaveritas.app` unless given). With no code, or `-`, it reads the code from standard input, which keeps it off the command line. Paired with another organization, it drops the telemetry and crash report kept for the one before, clears the file index and starts a new log. |
| `setup` | Open the guided web wizard. |
| `restart` | Stop the service and start it again. |
| `uninstall` | Stop and remove the service (`config.json`, `index.txt`, `logs/` are kept). |
| `status` | Print pairing, the gateway it connects to, serving URLs, last heartbeat and config paths. |
| `preview` | Show what the next sync would upload, without contacting the API. |
| `resync` | Clear the sync index so every file re-sends on the next scan. |
| `logs [-n N] [--follow]` | Stream the service log (Ctrl+C to stop). |
| `features list\|enable\|disable <feature>` | Its features: this computer's switch, ViaVeritas's, and whether each runs. |
| `pause` / `resume` | Pause or resume all remote access. |
| `sessions list\|end <id>` | What ViaVeritas has open on this computer now, and ending it. |
| `sessions run-as user\|system` | Who terminals and commands run as (see "Terminals and commands"). |
| `sessions notices on\|off` | Whether this computer's screen says when one starts. |
| `update` | Install the latest release now, whether or not the service runs, a developer's build replaced too (see "Updates"). |
| `updates [now]` | Whether a newer version is out, and have the service update to it now (see "Updates"). |
| `log-sources list\|add <kind> [target] [--name]\|remove <id>` | The logs ViaVeritas may read live (see "Logs"). |

Common `configure` flags: `--bridge-port <N>` (HTTP API port), `--scan-interval
<S>` (default 15), `--include-hidden`, `--log-dir <DIR>`.

## HTTP API

When `--bridge-port` is set, the service exposes an HTTP API on the LAN. It
changes nothing on disk: it only serves files on links the API signed.

| Endpoint | Description |
| --- | --- |
| `GET /files?path&expires&user_id&sig[&download=1]` | Streams a file, over HTTPS only. `sig` is the hex HMAC-SHA256 of `path\|expires\|user_id` keyed by the bridge's `signing_key`; `user_id` is a UUID and `expires` (Unix seconds) at most an hour and a quarter ahead (an hour, and 15 minutes for a slow clock). `download=1` sends it as an attachment, and so is any type a browser would run (HTML, SVG, XML, scripts); every answer carries `Content-Security-Policy: sandbox` and `X-Content-Type-Options: nosniff`. A link, anything but a plain file, a file with other names (hard links, macOS and Linux) and one replaced since it was synced aren't served (a scan starts at once and syncs the new one). |
| `GET /healthz` | `{"ok":true}` while it listens, and nothing else: anyone on the network can ask. |

CORS reflects only the CRM's origins (`allowed_origin`, kept current by the
heartbeat) and answers Chrome's Private Network Access preflight for them. With
a certificate the API serves HTTPS at `https://<lan-ip-dashed>.<subdomain>.<tls_domain>:<port>`,
which public DNS (opendns) resolves to the LAN IP. Until it has one, it serves
plain HTTP with `/healthz` alone: downloads need the certificate.

## The connection to ViaVeritas

While it is paired, the bridge keeps one WebSocket to bridge-gateway at the
`gateway_url` the claim answered (`internal/gateway`), speaking
`viaveritas-bridge.4` as the gateway's `PROTOCOL.md` sets it out: it signs in
with its client id and secret, says `hello` (protocol, version, system,
capabilities), and the gateway's `welcome` may name a new `gateway_url` and
heartbeat interval, which it keeps. Everything else in this file that goes to
or comes from ViaVeritas goes over it:

- The heartbeat goes right after the welcome, then every 30 seconds, and sooner
  (at most every 5 seconds) when something it reports changed. A `retry`
  answer waits the `after_ms` it names.
- Reports (`internal/outbox`) carry events, inventory, posture and metrics, in
  that order, each with an id that stays the same until the gateway acks it
  (`ok`, `dropped`, or `retry` after `after_ms`); at most 16 reports or 4 MiB
  wait for their ack, and what isn't acked in a minute, or on a new
  connection, is sent again as it was. Each connection sends the newest
  inventory and every posture kind again.
- Asks go both ways (`ask`, answered with `answer`), and so do sends (no answer).
- Streams are opened, acked, resized and closed in text frames, their bytes in
  binary frames (see "Streams").

It connects again after 1 s, doubling to 30 s while connections keep ending
within a minute; after the wait a `goaway` names (no backoff), at once when the
gateway's pod went away (close 1001), and after five minutes when its
credentials are refused (HTTP 401 or close 4401, as a deleted bridge is). Nothing
heard for a minute (the gateway pings every 25 s) ends the connection. A bridge
paired before the claim named a `gateway_url` goes on syncing, connects to
nothing, and `bridge status` and the dashboard say to pair it again.

## Changes from the CRM

When a member moves, renames or deletes the bridge's files in the CRM, the API
checks their access and asks a `command`, which the bridge answers with the
outcome of each item:

```json
{"id": "…", "type": "move", "moves": [{"from": "/Scans", "to": "/Old/Scans", "dir": true}]}
{"id": "…", "type": "delete", "paths": ["/Scans/a.pdf"], "prune": "/Scans"}
→ {"items": [{"path": "/Scans", "ok": true}]}
```

Paths are as Files has them, under the synced folder's name. Nothing is overwritten (`exists`), a
missing source is `not_found`, a path outside the synced folders `invalid`, and any
other failure `failed` with the reason. Deleting removes files only; `prune`
then removes the folders left empty, deepest first, so a folder still holding a
hidden or unsynced file stays. Commands wait for a running scan and update
`index.txt` alone: the scan that follows at once finds the change and syncs it,
so Files catches up even when the API never got the answer. One resent with the
same `id` gets the answer kept from the first time, and runs once. A move under a name that
starts with a dot is refused while hidden files aren't synced (`--include-hidden`).

## Monitoring

Everything here travels over the connection to ViaVeritas (as reports, except
the speedtest), never the LAN, and only while its feature runs.

- **Inventory** (`internal/inventory`, gopsutil): the computer (name, model,
  serial, system and build, kernel, virtualization, time zone, boot time), its
  processor, memory, disks (on macOS only `/` and what is under `/Volumes`) and
  network (interfaces with an address that isn't link-local, MACs, gateway,
  DNS), plus who is signed in with `inventory_personal`. Reported as `inventory
  {hash, inventory}` on each connection and whenever the hash changes; it
  looks every hour and whenever a switch changes. Only the newest waits.
- **Metrics** (`internal/metrics`): a sample every 30 seconds (processor, load,
  memory, swap, each disk's use and free space, disk and network rates per
  device, the warmest sensor), each reported at once as `metrics {samples}` (240 at
  most a report, oldest first). Until they are acked they wait in memory, a day's worth
  at most, and go once the connection is back. Switching metrics off drops them. `live {seconds}` from the API asks for a
  sample every two seconds for that long, sent the same way: ViaVeritas keeps
  every sample with its time and shows the newest to whoever watches; the
  portal asks again while someone does.
- **Speedtest** (`internal/speedtest`): `speedtest {token, seconds, max_bytes,
  streams}` from the API runs one (one at a time) against the gateway, at the
  https form of its `gateway_url`: ten round trips to
  `GET /v1/speedtest/ping`, then four parallel transfers down
  (`GET /v1/speedtest/download?bytes=`) and up
  (`POST /v1/speedtest/upload`), each for a few seconds and at most 25 MB,
  answered with latency, jitter and both rates. The token is good for that one
  test.
- **Posture** (`internal/posture`): the computer's state beyond its inventory,
  under the `inventory` switch. Each kind is collected on its own cadence and
  reported as `posture {kind, hash, collected_at, data}` when its hash differs from
  the last one sent (all of them again on each connection); only each kind's newest waits. The first
  round starts 30 seconds after the bridge does, a kind every 20 seconds.
  Nothing is fetched from the network: every part reads files or runs a local
  command with a timeout (20 s, software 60 s), and a missing tool leaves its
  part out. A kind's data is 512 KiB at most; a longer list is cut and marked
  `truncated`.
  - `processes` (5 min): the top 50 by processor and by memory, measured over a
    second, never with command lines; each one's user only with
    `inventory_personal`.
  - `sensors` (5 min): temperatures (gopsutil), fans from `/sys/class/hwmon`.
  - `ports` (15 min): listening TCP and bound UDP sockets, with their process.
  - `security` (30 min): on Linux SELinux, AppArmor, secure boot (efivars or
    `mokutil`), automatic updates (unattended-upgrades, dnf-automatic,
    yum-cron) and ClamAV when its daemon is installed.
  - `firewall` (60 min): ufw, firewalld, nftables (`nft -j list ruleset`) or
    iptables, and how many rules.
  - `encryption` (60 min): each mounted volume and whether LUKS or dm-crypt
    lies under it (`lsblk`).
  - `accounts` (60 min, only with `inventory_personal`): the accounts a person
    signs in with, from `/etc/passwd`, `/etc/shadow` and `/etc/group`, with the
    last sign-in from `/var/log/lastlog`.
  - `updates` (60 min): what the package manager's cache says is waiting
    (`apt-get -s`, `dnf -C`/`yum -C`, `zypper --no-refresh`, `apk
    --no-network`, `pacman -Qu`), which are security updates, and whether a
    reboot is needed. The cache is never refreshed.
  - `disks` (6 h): physical disks from `lsblk`, with SMART from `smartctl`
    when it is installed; a sleeping disk isn't woken.
  - `software` (4 h): installed packages from dpkg, rpm, apk and pacman,
    5000 at most.
  Switching `inventory_personal` off has the next `processes` go without users
  and `accounts` stop.
- **Diagnostics** (`internal/diagnostics`): `diagnostic {name, params}` from
  the API, acked with `{ok, result}` or `{ok: false, code, message}`. Each runs
  in the service's own process and changes nothing on the computer; two at once
  (a third is refused with `limit`), 20 seconds each (`updates.check` 60), past
  which it answers `timeout`. `agent.health` always runs; the others need
  `inventory` (`feature_off` otherwise).
  - `agent.health`: version, protocol, system, when the bridge started, since
    when the connection is up and how often it reconnected, `run_as`, every
    feature's effective switch, an update under way, and the metrics and
    telemetry waiting to be sent.
  - `inventory.collect`: collects the inventory now and sends it when its hash
    changed, answering `{sent, hash}`.
  - `posture.collect {kinds?}`: collects those kinds (every kind when none is
    given) now, outside their cadence, sending those that changed; per kind
    `{kind, sent, unchanged, unavailable}`.
  - `process.snapshot`: every process, up to 2000 by processor then memory
    (`truncated` past that), with parent, threads, state and start, processor
    use over a second; never command lines, users only with
    `inventory_personal`.
  - `service.status {name}`: `systemctl show` on Linux, `launchctl print
    system/<label>` on macOS (`launchctl list` when that fails), the service
    control manager on Windows; the name goes to them as one argument, never
    through a shell. A service that isn't there answers `installed: false`.
  - `updates.check`: the `updates` posture, read now from the package
    manager's cache.

## Updates

`internal/selfupdate`. The bridge installs only a release whose `SHA256SUMS.txt`
is signed (ed25519, `SHA256SUMS.txt.sig`) by a key compiled into it
(`internal/selfupdate/keys.go`); a build without a key never updates itself,
and neither does a copy that isn't the installed one. A developer's build (a
version that isn't `vX.Y.Z`) takes any release when someone asks: ViaVeritas
offers it the latest one when asked for it now (never in the heartbeat's answer).

1. ViaVeritas offers the latest release that suits this computer: in the
   heartbeat's answer (`update`, kept and shown, never installed by itself), or
   in an `update` ask when someone asks for it now (answered at once:
   `{ok}` or `{ok: false, code, message}`).
2. It updates only when someone asks, in ViaVeritas or here (the dashboard,
   `bridge updates now`). Nothing updates by itself.
3. It downloads the checksums, the signature and the archive, over https from
   the release host alone (`github.com`, `*.githubusercontent.com`, redirects
   included), into `updates/<version>/`, checks the signature and the archive's checksum, makes
   sure the archive is the build of that version for this system, takes the
   program out and runs `version` on it.
4. It renames the running program to `bridge.previous` (`bridge.previous.exe`),
   puts the new one in its place, and ends with code 3 so the service manager
   starts it again (Windows, launchd and systemd all do).
5. The new version has two minutes to reach ViaVeritas (the gateway's welcome),
   and two starts: past either, `bridge.previous` goes back and starts,
   if it is still the program the update set aside (its SHA-256 is kept in
   `update-state.json`, which is read only while it is an administrator's).

`update-state.json` keeps how it stands across the restart; every heartbeat
says it (`update`), and a change of phase sends one at once. `bridge updates`
and the dashboard's Remote access view show it, with the newer version out.

**`bridge update`** installs the latest release without the service, so it also
mends an installation whose service is stopped or whose program is gone:

1. It asks the API in `config.json` (`https://api.viaveritas.app` before
   pairing) with `GET /bridges/releases/update?version=&os=&arch=` (public): the
   same offer as the heartbeat's, for the installed version (`version` in the
   install folder; none when no program is installed there), the latest release
   for a developer's build or none. Nothing newer: it says so and changes nothing.
2. It fetches and checks the release as an update does (step 3 above), into a
   folder of its own in the install folder (`.update-*`, removed after).
3. The new program installs itself (`install`): it stops the service, puts
   itself in place, writes its version and starts the service again. The
   pairing, folders and settings stay. On Windows, run from the installed
   program, that program is first renamed `bridge.old.exe`, which the service
   removes as it starts.

Unlike an update the service makes, nothing is kept to go back to: whoever runs
it sees how it went.

## Terminals and commands

`internal/terminal`, stream kinds `terminal` and `exec`, behind the remote
feature `terminal` (off here until switched on, and held by `bridge pause`): a
shell and a command both run anything on the computer as the same account, so
one switch covers both.

- **Who they run as** is this computer's choice (`run_as`; `bridge sessions
  run-as user|system`, or the dashboard): the person signed in at it (`user`,
  the default: on macOS the owner of the console, on Linux logind's active local
  session, on Windows the console session's user, whose identity the service
  takes from Windows with `WTSQueryUserToken`), or its administrator (`system`:
  root, or SYSTEM). The bridge never keeps a password; with `user` and nobody
  signed in, a session is refused before it opens (`unavailable`). A bridge not
  running as root (a developer's run) runs them as itself.
- **The account's groups** go with it: its primary group first, then the others
  in the order the system lists them, each once. macOS starts a process with 16
  groups at most and refuses to start it at all with more, so an account in
  more than 16 keeps the first 16 there. `staff` and `admin` come early in the
  system's order, so they stay. Linux takes far more groups than an account is
  ever in. A file browser's helper and a browser the setup opens get the same
  list.
- **Their PATH** on macOS and Linux holds the usual folders
  (`/opt/homebrew/bin`, `/opt/homebrew/sbin`, `/usr/local/sbin`,
  `/usr/local/bin`, `/usr/sbin`, `/usr/bin`, `/sbin`, `/bin`) that are there,
  owned by root or the account, and that no other account may write to. A
  person's own account also takes one its group may write to when the account
  is in that group: Homebrew on Apple Silicon makes `/opt/homebrew/bin`
  writable by `admin`, which the person signed in at a Mac is usually in. A
  `system` session never takes a folder a group may write to. The login shell
  then adds what the account's own profile adds.
- **A terminal** is the account's login shell (PowerShell on Windows) in a
  pseudo-terminal (`go-pty`: PTY, ConPTY on Windows), sized as ViaVeritas says
  and resized with it. It ends when the shell exits (with its exit code), when
  ViaVeritas closes it, after 15 minutes without input or output (`idle`), or
  after four hours (`max_time`). Three at most at once.
- **A command** (`exec`, `{command, timeout_seconds}`) runs in the account's
  login shell (`sh -lc`, `powershell -Command`), its output and errors streamed
  back as they come, then its exit code; past its time (five minutes unless
  asked, an hour at most) it is stopped (`timeout`). Four at most at once.
- When one opens, the bridge tells ViaVeritas who it runs as (`stream_info`
  `{run_as, system}`, with `full_disk_access: false` on a Mac whose bridge lacks
  Full Disk Access, see above), logs it (`[remote]`), and says it on this
  computer's screen unless switched off (`bridge sessions notices off`, or the
  switch "Say it on this computer's screen when one starts" on the dashboard's
  Terminals and commands card): a notification on macOS and Linux, a message box
  on Windows. The screen says it only once the shell or the command has started:
  one that couldn't start closes `error` with "the shell didn't start: ..." or
  "the command didn't start: ..." and nothing is shown. Ending one ends what it
  started (its process group).
- The log keeps who opened it, the account it runs as and the stream's id, and
  for a command only its program's name, never the command line: every account
  on the computer can read the log. Control characters in names are escaped.
- Changing who they run as ends every terminal and command open, and every
  file browser (see "Files on the computer").
- What a session shows is kept for its replay, by ViaVeritas or, when
  ViaVeritas asks, by the bridge itself (see "Direct sessions and recording");
  what is typed never is.

## AI sessions

`internal/terminal` (`ai.go`), stream kinds `ai_shell` and `ai_exec` (protocol 3,
`internal/protocol`), behind the remote feature `ai_sessions` (off here until
switched on, and held by `bridge pause`). A member arms a session in ViaVeritas
for a window, with a reason; the API then holds the session's shell on the
bridge and an AI assistant the member connected over MCP works in it.

- **The shell** (`ai_shell {session_id, armed_by, reason, ends_at,
  window_seconds, idle_seconds, max_output_bytes}`) is a terminal as a member's
  (see "Terminals and commands": the same account, environment and refusal while
  nobody is signed in), 120 by 40 until resized. `window_seconds` and
  `max_output_bytes` are what remains of the session's: the API opens the shell
  again for the same session when its host or the connection was lost. The bridge
  checks the params (`invalid`: a window of four hours at most, an idle time of a
  minute at least, an output budget of 32 MiB at most, who armed it 255
  characters and the reason 500, neither with control characters) and closes the
  shell itself with `window` when the window ends (timed from when it opened,
  so no clock skew moves it), `budget` once it has sent that much output, `idle`
  after `idle_seconds` with neither input nor an `ai_touch {id}` (the API's, not
  acked: a tool call reached the session), `ended` from the dashboard or `bridge
  sessions end`, `paused` when remote access is paused, and `done` with the
  shell's exit code. Three at most at once.
- **A command** (`ai_exec {session_id, command, timeout_seconds}`) runs as `exec`
  does, its timeout 1 to 30 seconds and required. Four at most at once (`limit`).
- When a session's first shell opens, this computer's screen says so (unless
  notices are off), with who armed it, why and until when; a shell opened again
  for the same session says nothing new. The log keeps who armed it, the
  account, the session and the stream, never the reason, and for a command only
  its program's name.
- A session ended on this computer (End, pausing, changing who sessions run as)
  stays ended: a shell ViaVeritas opens for it again is refused (`ended`), even
  when the close never reached ViaVeritas, and its commands, file operations and
  transfers stop.
- Every command, file operation (`files {as_ai: true, session_id}`) and transfer
  of an AI session names it (`session_id`, the shell's; `invalid` without it),
  and runs only while this bridge knows an open shell of it: one opened since the
  bridge started, its window not over and its shell not closed for good
  (`window`, `budget`, `idle`, `done`, `feature_off`). Otherwise a command is
  refused `unavailable`, or `ended` when the session was ended here, and a file
  operation or transfer `unavailable`.
- What the shell shows, what is typed in it and what the commands answer are
  kept by ViaVeritas as the session's transcript.

## Logs

`internal/logs`, stream kind `logs`, behind the remote feature `logs` (off here
until switched on, and held by `bridge pause`). ViaVeritas reads, live, only the
logs this computer lists (`log_sources` in `config.json`; `bridge log-sources
add|remove`, or the dashboard's Features view), and names one by its id, never
by a path. Until someone edits the list here, it is the system's usual logs that
exist on this computer (`DefaultLogSources`, each under an id that stays the
same): the system journal, `/var/log/syslog` or `/var/log/messages`, and Nginx's
and Apache's logs on Linux; the unified log and `/var/log/install.log` on macOS;
the System and Application event logs, and IIS's, on Windows. Once edited, the
list is kept as edited, so one taken off stays off.

- `bridge`: the bridge's own log, always listed.
- `file <path or pattern>`: a file, or the newest file a pattern matches
  (`/var/log/nginx/*.log`), followed as it is written: cut back, it is read from
  its start; a newer file matching the pattern is taken up in its place.
- `journal [unit]` (Linux): systemd's journal, every unit's or one's.
- `macos [predicate]` (macOS): the unified log, everything or what a
  `log stream --predicate` keeps.
- `eventlog <name>` (Windows): an event log (System, Application…), read through
  PowerShell every two seconds.

A view (`{source, lines, follow, level, query}`) sends the newest `lines` (200
unless asked, 2,000 at most), then what is written, one JSON line an entry
(`{ts, level, text, origin}`, `note` for the bridge's own lines about the view),
kept to `level` and above and holding `query` (any case), filtered here. A new
filter from ViaVeritas (the same JSON, without `source`) reads it again after a
`{"reset":true}` line. A level is `debug`, `info`, `warn` or `error`: the log's own
where it says, guessed from the words of a plain file's line. A view ends with its
stream, when its log is taken off the list (`removed`), or after four hours; one it
can't read now closes as `source_unavailable`, and an id the list doesn't hold is
refused (`unknown_source`). A file is read only as a plain file: a link, a file
with other names (hard links, on macOS and Linux) or a pipe is
`source_unavailable`, and a pattern's newest match is taken among plain files
alone. The four hours and the list are watched apart from the reading, so a view
ViaVeritas stops acknowledging still ends. Four at once. Nothing is kept: ViaVeritas keeps who
read which log and when, not what it showed.

## Connections into the network

`internal/proxy`, stream kinds `http` and `tcp`, behind the remote feature
`proxy` (off here until switched on, and held by `bridge pause`). While it runs,
ViaVeritas reaches anything this computer can, on its network or beyond: no list
is kept, and switching it off (here or in ViaVeritas) is what stops it, closing
what is open. What is dialled is the address the name resolved to here.

- **`http`** (`{method, url, headers, body_bytes, timeout_seconds, tls_pin}`): one
  request, its body the first `body_bytes` the API sends (10 MB at most), its
  answer streamed back as a JSON line (`{status, headers, address, tls}`) and
  then the body. Redirects come back as they are, never followed; hop-by-hop
  headers stay out. HTTPS is checked against the computer's trust store (see
  "Certificates of the computer's network" below), or, when the request gives a
  pin (`tls_pin`, the certificate's SHA-256), only against it. Thirty seconds
  unless asked, two minutes at most. Four at once.
- **`tcp`** (`{host, port}`): bytes both ways until either side ends, 30
  minutes without either sending (`idle`) or four hours in all (`max_time`); the
  address reached goes back as `stream_info`. The host is a name or an address
  without a zone, 255 characters at most. Four at once.
- Neither reaches the bridge's own listeners: the setup page's ports
  (7700-7799) and the service's control port on this computer's own addresses
  are refused (`not_allowed`).
- Failures close with `unreachable` (no answer, or a name that doesn't resolve
  here), `tls` (an untrusted certificate) or `timeout`. The log keeps who asked
  and where, without a request's query, and how it ended.

### Certificates of the computer's network

`internal/truststore`. An `http` request without a pin trusts what this
computer trusts. Windows and Linux check a certificate against their own store
already. macOS checks it under its own policy, which also refuses a TLS
certificate valid for more than 825 days even when it comes from a root the
administrator trusts ("certificate is not standards compliant"), as the
certificates of many home and office authorities are. So on macOS, when the
system refuses a certificate under that policy, the bridge checks it again
against the roots this Mac's administrator trusts for SSL:

- The roots are the certificates of `/Library/Keychains/System.keychain` that
  the administrator's trust settings trust as a root for SSL servers: with an
  empty list of settings (trusted for everything), or with a "trust as root"
  setting for SSL servers or for every policy. A setting kept to one
  application, one host name or some key uses doesn't count, and neither does
  an SSL setting named for clients.
- A certificate with a "deny" setting for SSL servers or for every policy is
  never trusted, whatever that setting is kept to, and neither is one whose
  setting can't be read. A server that sends such a certificate, or whose chain
  holds one, is refused.
- The bridge reads the settings and the keychain with the `security` tool
  (`security trust-settings-export -d` and `security find-certificate -a -p`),
  five seconds at most per run, and keeps what it read for a minute: a root the
  administrator stops trusting, or a certificate they deny, counts within a
  minute. macOS keeps no file of these settings that the bridge could watch
  for a change.
- macOS's refusals that Go names stand as they are, without the second check:
  an expired certificate, another host name, and an authority macOS doesn't
  trust. So does a revoked certificate. Any other refusal reaches the bridge as
  Apple's text alone, without its code, so it goes to the second check.
- The check is the one every TLS client makes: the host name, the dates, a
  certificate meant for servers, and a chain to one of those roots through the
  intermediates the server sent. Only Apple's own rules on lifetime and
  compliance are left out.
- A certificate neither accepts closes `tls` with "neither this Mac's policy
  nor the roots it trusts accept it", followed by what each said.
- Only what members reach through the computer is checked this way. The
  bridge's own connections to ViaVeritas (the gateway, the API, storage,
  releases) keep the system's check.

## Files on the computer

`internal/fileops` and `internal/remotefiles`, asks `files` and
`transfer` (protocol 3, `internal/protocol`), behind the remote feature
`files_remote` (off here until switched on, and held by `bridge pause`). While it
runs, ViaVeritas can work on this computer's files: look at a path (`stat`), list
a folder, read a text file by lines, find files by name, search them for a
pattern (`grep`), say what a file is (`analyse`), change a text file (`edit`,
`write`), and copy a file to or from storage (`transfer`). An AI assistant does it
in a session a member armed (`as_ai`); its members do it in the portal's file
browser.

- The file browser is a stream of kind `files` (params `{}`), opened like a
  terminal: it carries no data, only the session's life. When it opens, the
  bridge tells ViaVeritas who it runs as (`stream_info` with `run_as`, and
  `full_disk_access` as a terminal's), logs it and says it on the screen as a
  terminal does ("… is browsing the files on this computer, as …"). The
  dashboard and `bridge sessions list` show it with the rest, and End ends it.
  It ends after 15 minutes without an operation or a transfer moving bytes
  (`idle`; a transfer through storage holds it open while it runs), after four
  hours (`max_time`), when ended here (`ended`), paused (`paused`) or switched
  off (`feature_off`), and when someone else signs in at the computer while
  sessions run as the person signed in (`ended`). Three at most at once.
- A member's operation (`files {op, args, as_ai: false, session_id}`) names an
  open `files` stream on this bridge (`unavailable` otherwise), runs as the
  account that session runs as, and keeps it from idling. Members `stat`,
  `list`, `read`, `find` and, theirs alone (an AI is refused `file-denied`):
  - `roots {}` → `{home, roots}`: the account's home folder (`null` when it has
    none) and the tops of the disks (`["/"]`; on Windows the drives that exist,
    `"C:\"`).
  - `mkdir {path}` → `{path}`: one folder, its parent already there
    (`file-exists` when the name is taken).
  - `move {from, to}` → `{from, to}`: a rename, never over something there
    (`file-exists`; `renameat2` with `RENAME_NOREPLACE` on Linux, `renameatx_np`
    with `RENAME_EXCL` on macOS, `MoveFileEx` without replacing on Windows),
    never to another disk (`file-cross-device`), never a folder into itself; a
    link moves as itself.
  - `delete {path}` → `{path}`: a file, a link or junction as itself, or an empty
    folder (`file-not-empty` for one with anything in it).

  The rest (`grep`, `analyse`, `edit`, `write`) is refused to a member
  (`file-denied`). A `transfer` names its session (`session_id`, always: a
  member's `files` stream or an AI session; `invalid` without it): a member's
  runs as that session's account, and either is refused `unavailable` when its
  session isn't open.
- A file read (`file_get {path, parent}`) or
  written (`file_put {path, size, sha256, expect_sha256?, parent}`) is a stream
  of its own, opened with `p2p: true` and never recorded, under the `files`
  stream named `parent`, which the same member opened on this bridge
  (`unavailable` otherwise); two at most per file browser (`limit`), and they end
  with it. It goes on its own WebRTC data channel only (see "Direct sessions and
  recording"): it waits 15 seconds for the channel (`no_channel`), ends when the
  channel does (`channel_lost`, nothing sent again through the gateway), and data for
  it through the gateway ends it (`flow`). `file_get` sends the file's bytes (a regular
  file, never a link: `file-symlink`, a folder `file-denied`), waits up to 10
  seconds for the browser to ack them all, and closes `done`, or `file-changed`
  when the file's size moved while it was read. `file_put` takes exactly `size`
  bytes into a temporary file beside the target, checks them against `sha256`
  (`transfer-checksum`), and renames it into place as a write does (replacing a
  file needs its `expect_sha256`, `file-exists` without it), then closes `done`.
  The helper reads or writes the file, as the session's account: its bytes come
  back in frames (4 bytes of length, then up to 32 KiB; an empty frame ends them,
  the answer follows), or follow the request on its input.

- Each operation runs in a helper, the bridge's own program started again
  (`bridge remote-files`, hidden), as the account terminals run as (`run_as`,
  see "Terminals and commands"): its uid, gid and groups on macOS and Linux, the
  signed-in person's token on Windows, or root and SYSTEM with `system`. It
  reaches only what that account may, the bridge's own folders included, and
  with `user` and nobody signed in it is refused (`file-denied`). The helper
  gets a clean environment and `/` as its folder (the account's home on
  Windows), and stops by itself at its time (`timeout`): 20 seconds for `find`
  and `grep`, 30 for the others; a file coming from storage has a minute plus a
  second for every 512 KiB, any other transfer 30 minutes, the most any has.
  Changing who sessions run as, switching the feature off or pausing stops what
  runs: the helper is sent SIGTERM, stops and takes its temporary file away, and
  is killed 3 seconds later if it hasn't. Windows can't ask it to stop, so its
  temporary file is marked to be deleted until it is put in place, and Windows
  takes it away when the helper is killed.
- No operation follows a symbolic link, anywhere in the path: each folder is
  opened from the one above it (`openat` with `O_NOFOLLOW`; on Linux 5.6 and
  later `openat2` with `RESOLVE_NO_SYMLINKS` in one call), and a link on the way
  is `file-symlink`, as is the path itself being one. On Windows each folder is
  opened as itself, checked to be inside the one above it, and held open while
  the operation runs, so a link, a junction or a folder mounted there is
  `file-symlink`. **On macOS `/tmp`, `/var` and `/etc` are links** (to
  `/private/...`), so paths through them are refused: use `/private/tmp`,
  `/private/var`, `/private/etc`. A path starting with two separators (`//host`,
  `\\server\share`, `\\?\`, `\\.\`) is refused (`file-denied`).
- A change goes to a temporary file renamed over the old one, keeping its owner
  and mode, and replacing a file needs the SHA-256 ViaVeritas last saw of it
  (`file-changed` when it differs). A file with other names (hard links) is
  written in place, so it stays one file; one is refused (`file-denied`) when the
  helper runs as root or the file's owner isn't its folder's, since another of
  its names may be a file anyone could link to (macOS lets anyone link to a file
  they can't write).
- `stat` hashes a regular file of up to 64 MiB, never one under Linux's `/proc`
  or `/sys`. `list` reads up to 100,000 entries of a folder, folders first and
  then by name, and answers the first `max`; `list`, `find` and `grep` stop
  (`truncated`) before their answer passes 700 KiB of JSON. `grep` reads a file
  line by line, matching the first MiB of a longer line.
- **Transfers** (`transfer {id, direction, source, path, url, size, sha256,
  expect_sha256, mode, session_id}`) go straight between this computer and
  storage, over https only. `source` says what `url` is (`invalid` otherwise):
  `storage`, a link ViaVeritas signs, or `link`, an address someone gave
  (`to_bridge` only). The helper PUTs a file to storage with its length, as
  `application/octet-stream` (and GCS's length range when the link signs it), or
  GETs one into place, once its size and SHA-256 match when they are given
  (`transfer-checksum`); an expired link is `transfer-expired`. Storage's link is
  never redirected and may be on this computer (a developer's storage). An
  address someone gave may redirect three times, to https, its file holds 500 MiB
  at most, and it is reached directly, never through a proxy, so the bridge can
  refuse an address on this computer or its private network (`file-denied`:
  loopback, link-local and the cloud's metadata services, private and CGNAT
  ranges), at every redirect and for the address it connects to. A download that
  breaks off is `error` (`timeout` when the server stopped answering), and a file
  that changed while it was sent `file-changed`.
- Four operations and two transfers through storage at once; one more is
  refused (`limit`). Switched off it answers `feature_off`, paused `paused`.
- The log keeps each operation and the paths it names (`files stat /etc/hosts`),
  each transfer's id, direction, path and size, and each file over a channel
  (`file_get`, `file_put` with its size), never what a file holds.

## Telemetry

`internal/telemetry`. What happens to the bridge itself is kept as events in
`events.jsonl` (200 at most) until ViaVeritas acknowledges them: an `events
{items}` report of 50 at most, one waiting for its ack at a time, forgotten once
acked `ok` or `dropped`. Kinds: `started` (with how the run
before ended: `clean`, `crash`, or `unclean` when it stopped without saying so),
`stopped`, `crashed` (the Go runtime's trace, from `crash.log` through
`debug.SetCrashOutput`, with this computer's paths taken out), and
`update_started`, `update_installed`, `update_failed`, `update_rolled_back`.
Always on: no switch here or in ViaVeritas holds them.

## Direct sessions and recording

`internal/rtc` and `internal/recording`. A bridge says `p2p` and `recording`
among its heartbeat's capabilities, and ViaVeritas opens a terminal, a command
or a log with `p2p: true` when it may go direct, and a terminal or a command
with `record: true` when the bridge is to record it. A file browser's file
(`file_get`, `file_put`) always comes with `p2p: true` and goes on its channel
only (see "Files on the computer"); `p2p` on a `files` stream changes nothing.
No other kind takes them, and only terminals and commands take `record`.

**What goes direct.** The member's browser offers a WebRTC data channel through
ViaVeritas (`rtc_offer {session_id, sdp}`, answered `{ok, sdp}`; `rtc_candidate`
both ways, `candidate: null` once a side has no more). The bridge answers only
for a stream open with `p2p`, one peer connection per stream and 8 at most,
and tells ViaVeritas how it went (`rtc_state`: `connected` once the channel
opens, then `failed` or `closed`). Only UDP: its own addresses (which reach a
browser on the same network), the browser's `.local` ones, and what the STUN
servers named in the heartbeat's answer (`ice_servers`) see of it; never TURN.
A channel that hasn't opened within 10 seconds is given up. Once open, the
stream's data and acks move onto it: a binary message is one piece of data (its
`seq`, 4 bytes big-endian, then at most 32 KiB), a text message an ack
(`{"t":"ack","bytes":N}`). Opening, closing and resizing stay on the gateway. On
a stream that goes direct, an ack counts every byte read since it opened, on
either path, so the newest wins; `reset` makes what it names count as all read
so far. Each side keeps what it sent until it is acked, and when the channel
closes or fails, sends it again through the gateway with its newest ack; pieces from
both paths are read in `seq` order, once each. A stream ending while its channel
is open sends what wasn't acked through the gateway before its close. The stream still
ends with the connection, and its peer connection with it. For a member who joins
again, ViaVeritas asks `stream_tail {id}`, answered `{ok, seq, d}`: the newest
64 KiB of the stream's output (base64) and the `seq` after it.

**What the bridge records.** Every byte a stream opened with `record` shows,
whichever path it took, cut into gzip chunks of at most 256 KiB of output or 10
seconds, numbered from 0 per session. Chunks wait in `recordings/<session>/` in
the install folder (`0600`, the folder `0700`) until they are uploaded: the bridge asks for
presigned URLs (`recording_urls {session_id, from_seq, count}`, 16 at most),
PUTs each chunk there (`Content-Type: application/gzip`, through the proxy
settings as transfers do, never following a redirect), then says so with
`recording_chunk {session_id, seq, bytes, sha256}` (bytes of output, SHA-256 of
the gzip). A chunk that couldn't go waits for the connection, also after its session
ended or the bridge restarted; a refused one (`invalid`) is tried again five
minutes later, and one answered `retry` after the `after_ms` it names.
The spool keeps 64 MiB and 24 hours at most, the oldest dropped first.
When ViaVeritas answers `recording_stopped` (the session or the organization
is past what may be recorded), the bridge drops that session's chunks and
records no more of it. A stream with `record` is refused (`unavailable`) when
the spool can't be kept.

## Streams

What goes on for a while (a connection test, a terminal, a command's output, a
connection into the network, a log read live) is a stream on the same
connection (`internal/streams`). The API opens one with `stream_open {kind, user,
params, window, p2p, record}` under the stream's UUID, answered `stream_opened
{ok, window}` or `{ok: false, code, message}`; both sides then send its bytes in
binary frames (kind `0x01`, the stream's 16-byte UUID, an 8-byte big-endian
`seq`, then at most 32 KiB, numbered in order: the bridge reorders what comes
early), grant room with `stream_ack {bytes}` (256 KiB at most unanswered, whatever `window` asks; `reset` frees it
all), and end it with `stream_close {code, message, bytes_in, bytes_out}`.
When ViaVeritas closes a stream, the bridge sends its own `stream_close` back
once the stream's handler is done, with ViaVeritas's code and the stream's
`bytes_in` and `bytes_out`; a close for a stream it no longer has gets no answer. A chunk over 32 KiB, or data past the
window (what came early counts), closes the stream (`flow`). A kind whose feature doesn't run is refused
(`feature_off`, `paused`), at most 8 are open at once, and they all end with the
connection. Control frames (answers, acks, the heartbeat) always go ahead of stream data.
The running service lists them for the dashboard and the CLI through
`control.json` in its folder: a loopback port and a token only administrators
can read.

## Troubleshooting: files not appearing in the CRM

The bridge tracks sent files in `index.txt` and uploads only the diff. If that
index is stale (it lists files the server never stored), the bridge thinks it's
caught up and stays silent.

- `bridge logs` prints a `[watch]` line per scan; `bridge preview` shows the
  planned sync without calling the API.
- `sudo bridge resync` (or the wizard's **Force full re-sync**) clears the index
  so the full inventory re-sends.
- `BRIDGE_DEBUG=1` enables verbose logging.

## Build

Requires **Go 1.27** (pure Go, `CGO_ENABLED=0`). CI runs `go vet`, `govulncheck`
and the tests with the race detector.

| Target | Description |
| --- | --- |
| `make build` | Build a single binary for the current host. |
| `make build-all` | Cross-compile all platforms into `dist/`. |
| `make package` | `build-all` plus the shippable archives. |
| `make install [INSTALL_DIR=…]` | Build and copy the binary (default `/opt/viaveritas/bridge`); on Windows it runs `bridge install`, which secures the folder first. |
| `make uninstall` / `tidy` / `fmt` / `clean` | As named. |

## Config & files

`config.json` (`0600`), `index.txt`, `control.json` (`0600`, while the service
runs), `update-state.json`, `events.jsonl`, `crash.log`, `updates/`,
`recordings/` (see "Direct sessions and recording"),
`bridge.previous` and `logs/` live in the install folder (see "Where it lives").
Only administrators may change that folder. An install refuses one that is a
link, a junction or another account's, and each start of the service makes it
the administrators' again. On Windows the folders above it are secured too, it
is SYSTEM's and Administrators', others may read only the program, its
`version` and `logs/`, and each start removes what it finds inside that isn't an administrator's (a
link, a junction, a file with other names, another account's file), saying so
in the log. The log folder must be writable by administrators alone
(`--log-dir`); the log itself is readable by everyone and holds no secrets,
pairing codes or command lines.

Synced folders should be `0755`: don't
`chmod 700` it or the file API can't list it. The service writes uploaded files
`0644` (new dirs `0755`) and never changes the ownership or mode of files already
in the synced folders.

## Releases

`.github/workflows/release.yml` runs on `v*.*.*` tags, and `make package` builds
per-platform archives: macOS/Linux tarballs (the Linux one includes
`bridge.desktop`) and a Windows `.zip` whose `bridge.exe` self-elevates via an
embedded `requireAdministrator` manifest.

The CRM offers the latest release's archives for download through the API
(`GET /bridges/releases/latest`), telling each build by its name,
`bridge_<tag>_<os>_<arch>.tar.gz|zip`: keep the names. A bridge reports its
version (the build's, never the one in `config.json`) and its architecture in
its heartbeat, so the CRM says when it is behind and offers its own build.

**Publishing.** The job that signs and publishes runs in the GitHub environment
`release`, which holds `BRIDGE_UPDATE_SIGNING_KEY` and whose reviewers approve
each run, and only for a `v*` tag on a commit of `main`. Every action the
workflows use is pinned to a commit.

**Signing.** The release job signs `SHA256SUMS.txt` with the
`BRIDGE_UPDATE_SIGNING_KEY` secret (`go run ./tools/sign sign`) and publishes
`SHA256SUMS.txt.sig`; without the secret it warns and publishes the release
unsigned, and no bridge updates to it. `go run ./tools/sign keygen`
makes a key pair: the private half goes into the secret, the public half into
`internal/selfupdate/keys.go` (two keys there while one replaces the other).
`go run ./tools/sign verify` checks a release by hand.
