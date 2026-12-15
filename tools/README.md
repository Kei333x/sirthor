# Tools

The logo and the executable's resources are generated and committed, so `go build` in `app/`
needs no extra steps. Regenerate them only if you change the logo, the version or the manifest.

## Logo and icon (`mkicon`)

`tools/mkicon` draws the logo (a white Mjölnir on a blue #1c6fb8 square) using only the standard
library and writes:

- `assets/sirthor.ico` (16, 20, 24, 32, 40, 48, 64 as 32-bit BMP, 256 as PNG)
- `assets/sirthor-<size>.png`
- `app/ui/logo.svg`

```powershell
cd tools\mkicon
go run . -root ..\..
```

The printed SVG must also be copied by hand into `app/ui/index.html` (the logo in the header and
the `data:` favicon), because the only static files the server serves are `/`, `/app.js` and `/style.css`.

## Windows resources (`winres`)

`tools/winres/winres.json` describes the icon (the `RT_GROUP_ICON` group with ID **1**, loaded by
`WindowOptions.IconId` and by the tray icon through `iconResourceID` in `app/tray.go`), the
version information and the manifest (asInvoker, Common Controls v6, DPI PerMonitorV2,
longPathAware). To regenerate `app/rsrc_windows_amd64.syso`:

```powershell
go install github.com/tc-hib/go-winres@v0.3.3
cd tools\winres
go-winres make --in winres.json --arch amd64 --out ..\..\app\rsrc
```

Update the version in `winres.json` (`fixed` and `info`) for every release.

## Third-party notices (`notices`)

`tools/notices` lists the modules that end up inside `SirThor.exe` (`go list -deps` on the Windows
build) and writes `THIRD-PARTY-NOTICES.txt` in the repository root: version, license, source
address and full license text of each one. Regenerate it after every change to `app/go.mod` and
attach it to every release together with `LICENSE`.

```powershell
cd tools\notices
go run . -root ..\..
```
