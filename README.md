<p align="center"><img src="assets/sirthor-256.png" width="96" alt="SirThor logo"></p>

# SirThor

[![CI](https://github.com/Kei333x/sirthor/actions/workflows/ci.yml/badge.svg)](https://github.com/Kei333x/sirthor/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/Kei333x/sirthor)](https://github.com/Kei333x/sirthor/releases/latest)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

A minimal, privacy-focused BitTorrent client for Windows. It is inspired by
[webtor.io](https://github.com/webtor-io) and uses the same engine
([anacrolix/torrent](https://github.com/anacrolix/torrent)), but everything runs on your PC: no
remote server, no telemetry, no account. It is a single `SirThor.exe` of about 22 MB with no installer;
the interface lives in a WebView2 window (already part of Windows 11).

![SirThor main window](assets/screenshot.png)

> Use it for legitimate content: Linux distributions, freely licensed works, your own files.
> A VPN and encryption protect your privacy; they do not make it legal to download protected material.

## Download

1. From the [Releases](https://github.com/Kei333x/sirthor/releases/latest) page, download
   `SirThor-<version>-windows-amd64.zip` and extract it anywhere.
2. Check that the hash matches the one in `SHA256SUMS.txt` from the same release:

   ```powershell
   Get-FileHash .\SirThor.exe -Algorithm SHA256
   ```

3. Run `SirThor.exe`. The exe is not signed, so on first run Windows SmartScreen may show a
   warning ("More info" → "Run anyway"). That is why checking the hash is worth it; you can also
   [build it yourself](#building).

Requirements: 64-bit Windows 10 or 11 with the
[WebView2](https://developer.microsoft.com/microsoft-edge/webview2/) runtime (already included in
Windows 11). Videos the built-in player cannot play (MKV, AVI) need
[VLC](https://www.videolan.org/vlc/).

## First run

1. Open **Settings** and, if you use a VPN, pick its adapter under "Kill switch: VPN adapter": from then
   on the app's traffic leaves only through that adapter.
2. Tick "Never download without the VPN" if you want SirThor to stay idle even before an adapter is
   chosen.
3. Click **Save**.
4. Add a magnet link or a `.torrent` file. The download starts on its own; use **Files** to change
   which files are downloaded.
5. The eye icon shows your public IP address, as an IP-check service sees it: the same one the
   peers see.

## Features

- Adds torrents from magnet links, from `.torrent` files, or by dropping them on the window.
- Lets you choose which files to download and shows progress, speed, peers, time left and ratio.
- Pauses, resumes and removes torrents, with or without their files.
- **Streaming while downloading**: the built-in player for MP4/WebM/audio, VLC for MKV, AVI and the like.
- **VPN kill switch** (off until you set it up: pick the VPN's network adapter in the settings): all
  traffic leaves only through the VPN adapter. If the VPN drops, everything stops, DNS included.
  "Never download without the VPN" blocks everything even before an adapter is chosen.
- **Eye icon** next to the network status: shows the public IP address the peers see, as
  reported by `api.ipify.org` (or `icanhazip.com` if the first does not answer). The request is sent
  only when you click, and the answer is reused for one minute.
- Speed limits, download folder, port, incognito mode, clearing the history.
- Optional handling of `magnet:` links from the browser, always with a confirmation before adding.
- **Tray icon**: closing the window keeps the downloads running. To quit, use "Exit" in the icon's menu.
- Logo (Thor's hammer) embedded in the exe: window, taskbar, File Explorer and tray.

## Where data is stored

| What | Where |
|---|---|
| Downloaded files | `%USERPROFILE%\Downloads\SirThor` (can be changed) |
| Settings, torrent list, piece state | `%LOCALAPPDATA%\SirThor` |
| Window profile | `%LOCALAPPDATA%\SirThor\wv2-*`, new on every start and deleted on exit |

In incognito mode SirThor keeps no history: the torrent list and the piece state stay in memory,
and turning it on also clears the history saved so far. Only the downloaded files and the settings
stay on disk. While SirThor is open its working files still exist (`instance.json`,
`running.lock`, the window profile): they are deleted on exit or, after an abnormal shutdown, on
the next start.

**Portable mode**: if there is a `Data` folder next to `SirThor.exe`, the settings, the torrent
list and the window profile go there, and downloads go to `Downloads` next to the exe by default.
Just copy the folder, even to a USB stick; if you had chosen a download folder yourself, check it in
the settings after moving, because a saved path does not change on its own. Any folder named
`Data` next to the exe turns portable mode on. A `Dati` folder from an earlier version still
works: either leave `Dati` and `Download` as they are, or rename both to `Data` and `Downloads`.

## Good to know

- **Network download folders (UNC, `\\server\...`) are refused.** If the chosen folder is one of
  these, SirThor starts in an error state: pick a local folder or a mapped network drive (for
  example `Z:\`) in the settings.
- **Torrents without a name** (empty name or `-`) are saved under the name `unnamed_<hash>`.
- **Files that Explorer reads on its own** (`.lnk`, `.url`, `desktop.ini` and the like) are flagged
  as dangerous and start deselected. You can select them again.
- **Leaving incognito mode** removes from the list the torrents added while it was on (you are
  asked to confirm before saving). Files already downloaded stay on disk.
- **Piece size**: torrents with pieces smaller than 16 KiB or larger than 256 MiB are refused. A
  power of two is not required.
- **Damaged or unreadable settings**: a damaged file is set aside (`.corrupt`) when possible, and
  in both cases SirThor starts with the VPN required: nothing leaves without a VPN until you review and save the settings.

## Security and privacy: current state

This table shows which defenses are already in the code and which are missing. The codes (V-, A-)
are the references used in the project's security analysis.

| Item | State | Where |
|---|---|---|
| V-01 Hostile file names (`..`, `C:`, ADS, CON, trailing dot, RTLO, collisions) | ✅ Done | `safepath.go` |
| V-01 Each torrent under its own name (even when it has none), zero-length files never overwritten if they already exist, network download folders (UNC, `\\?\`) refused | ✅ Done | `torrentDirName`, `checkZeroLengthTarget`, `checkDownloadRoot` |
| V-01 Junctions/symlinks in the folder | 🟡 Checked before the download, not on every open (a TOCTOU window remains) | `checkNoReparsePoints` |
| V-02 Kill switch: bind to the VPN IP + `IP_UNICAST_IF`, process DNS through the VPN, peer TCP dialer bound to the VPN, full block (DNS included) when the VPN is required but missing | ✅ Done. Fails closed even if the settings are corrupt or unreadable (file set aside as `.corrupt`, VPN required) and after the client stops: a retired network plan refuses new connections and further writes on the UDP sockets already open | `netguard.go`, `engine.go` |
| V-02 Check that the VPN is Windows' default route (`GetBestInterfaceEx`) | ✅ Warning in the interface (the app's traffic stays bound to the VPN anyway) | `networkWarning` |
| V-02 WFP filters (system-wide kill switch, covering VLC too) | ❌ To do: needs administrator privileges | |
| V-03 Local server: exact Host, Origin/Sec-Fetch, API token, HMAC-signed streaming URLs, check that the process belongs to the same Windows user | ✅ Done (the user check is repeated on every TCP connection, not per port) | `server.go`, `winapi.go` |
| V-04 SSRF/LAN: IP blocklist for peers and DHT, filter on HTTP/UDP trackers and webseeds; with the VPN the peer TCP dialer also refuses loopback, LAN, 169.254/16, 100.64/10, multicast and IPv6 on its own (LAN and link-local only with "Allow peers on your local network") | ✅ Done | `netguard.go` (`peerAddrAllowed`) |
| V-05 DLL planting (`SetDefaultDllDirectories`) | ✅ Done | `hardenProcess` |
| V-06 Per-session WebView2 profile, caches disabled, background networking off (`--disable-background-networking`, component updates, pings) | ✅ Done (the minimum runtime version is not checked) | `main.go` |
| V-07 State kept outside the download folder, in memory in incognito mode | ✅ Done. A damaged `torrents.json` is not overwritten: it stays next to the new one, with a `.corrupt` suffix | `engine.go` |
| V-08 No native bridge: the UI talks only HTTP with a token; the token is injected only into our own origin | 🟡 go-webview2 does not expose `NavigationStarting`: external navigation is blocked only by CSP and JS | `main.go`, `ui/app.js` |
| V-09 IPv4 only in every bind and, with the VPN, in the resolver, warning if Teredo/6to4/ISATAP is active | ✅ Done | `netguard.go`, `networkWarning` |
| V-10 UI served from an in-memory virtual host instead of localhost | ❌ Simplified choice: UI on a protected 127.0.0.1 | |
| V-11 Generic identity, random port, no public IP announced | ✅ Done (set by hand, without the library's `AnonymousMode`) | `engine.go` |
| V-12 Mandatory encryption | ✅ Option (default "Preferred") | settings |
| V-13 Limits against "torrent bombs"; metadata is validated before the storage creates files; pieces from 16 KiB to 256 MiB, not necessarily a power of two | ✅ Done | `validateInfo`, `validatingStorage` |
| V-14 Single instance (per-user mutex) + magnets forwarded through the API with token + confirmation; a second launch without a magnet brings the window to the front (`/api/raise`) and waits for an instance that is closing | ✅ Done | `main.go` |
| V-15 Mark of the Web on every completed, non-empty file; files that Explorer reads on its own (`.lnk`, `.url`, `.scf`, `.library-ms`, `desktop.ini`...) are flagged DANGEROUS and start deselected | ✅ Done | `writeMarkOfTheWeb` |
| V-16 Folder not indexed, Explorer opened without ShellExecute; VLC started without network metadata lookups or recent-files list | ✅ Done | `winapi.go` |
| V-17 No WER dumps, no tracebacks, `recover` in the app's goroutines; with `GOPPROF` set the app does not start (the library would open pprof without authentication) | ✅ Done | `hardenProcess`, `recoverQuiet` |
| V-18 Data verification after an abnormal shutdown: one torrent at a time, uploads and Mark of the Web held until it ends, marker removed only when every check is finished | ✅ Done | `engine.go` (`verifyWorker`) |
| V-19 "Add as private" for magnets | ❌ To do | |
| V-20 Code signing of the exe | ❌ Not signed | |
| V-21 Deletion with retries if an antivirus holds the file | 🟡 Done for removal; quarantine is not detected | `removeWithRetry` |
| V-22 `.part` files until completion | ✅ Library default (sparse files not set) | |
| Clean shutdown on Windows logoff or shutdown (`WM_QUERYENDSESSION`/`WM_ENDSESSION`): `running.lock`, `instance.json` (with the token) and the WebView2 profile are not left on disk | ✅ Done | `main.go` |
| Dependencies: anacrolix/torrent v1.63.0 (with otel updated), x/net v0.64.0, Go 1.27.5 | ✅ Done. `govulncheck` finds no vulnerabilities (GO-2026-7037, 7038, 7039, 7049, 7051 and 7052 fixed by go1.27.5 and x/net v0.64.0) | `go.mod` |
| A-05 Tray icon: the X hides to the tray, "Open SirThor" / "Exit" menu, icon restored if Explorer restarts | ✅ Done | `tray.go` |

**Tests and CI.** 73 tests written with the standard `testing` package alone, no test framework (coverage about 44%),
including the seed cases of the fuzz targets (`FuzzSanitizeComponent`, `FuzzSafeRelPath`,
`FuzzParseMagnet`, `FuzzValidHash`). The interface has no automated tests and must be tried by
hand. The GitHub Actions CI (`.github/workflows/ci.yml`, on `windows-latest`, actions pinned to
the commit SHA, read-only permissions) runs: `go mod tidy` with no differences, `go vet`, the
tests with `-shuffle=on` and coverage, a build with the same flags as `build.ps1`; the tests with
`-race`; `govulncheck` at a pinned version. It uploads nothing to third parties. Dependabot checks
`go.mod` and the actions every week.

## Building

You need Go 1.27.5 or later (`go.mod` requires it). CGO is not needed.

```powershell
.\build.ps1          # vet + test + build -> build\SirThor.exe (stops at the first error)
```

or by hand:

```powershell
cd app
$env:CGO_ENABLED = "0"
go test ./...
go build -trimpath -buildvcs=false -ldflags "-H windowsgui -s -w" -o ..\build\SirThor.exe .
```

For debugging: `$env:SIRTHOR_DEBUG = "1"` enables the window's developer tools and
`GET /api/debug` (the client's internal state).

## Layout

```
app/
  main.go       start-up, single instance, WebView2 window
  engine.go     engine: client, torrents, kill switch, seeding, state
  netguard.go   network rules: public IPs, VPN, DNS, dialer
  safepath.go   safe names and paths, limits, file types
  server.go     local server on 127.0.0.1: UI, API, streaming
  settings.go   settings and persistence
  winapi.go     Windows functions (folders, VLC, registry, MotW, SID)
  tray.go       tray icon, hide to tray, Open/Exit menu
  rsrc_windows_amd64.syso   icon, version information and manifest embedded in the exe
  ui/           interface (HTML/CSS/JS, no inline scripts), logo.svg
assets/         .ico icon, logo PNGs and the screenshot
tools/          generators for the logo (mkicon) and the third-party notices (notices), and the
                resource configuration (winres): see tools/README.md
```

## Reporting a security issue

See [SECURITY.md](SECURITY.md): vulnerabilities are reported privately, not in a public issue.

## License

SirThor's code is released under the [MIT](LICENSE) license. The executable includes third-party
libraries under their own licenses (MIT, BSD, ISC, Apache-2.0 and MPL-2.0, anacrolix/torrent among
them): the full list, the license texts and the links to the sources are in
[`THIRD-PARTY-NOTICES.txt`](THIRD-PARTY-NOTICES.txt), which is also included in every release.
SirThor is provided as is, without warranty of any kind.
