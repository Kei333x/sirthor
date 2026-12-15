# Builds SirThor.exe after running vet and the tests. Stops at the first failure.
$ErrorActionPreference = "Stop"
$env:CGO_ENABLED = "0"

# Native commands do not honor $ErrorActionPreference: check every exit code.
function Invoke-Step([string]$name, [scriptblock]$cmd) {
    & $cmd
    if ($LASTEXITCODE -ne 0) {
        throw "$name failed (exit code $LASTEXITCODE): build stopped"
    }
}

Push-Location "$PSScriptRoot\app"
try {
    Invoke-Step "go vet" { go vet ./... }
    Invoke-Step "go test" { go test ./... }
    Invoke-Step "go build" { go build -trimpath -buildvcs=false -ldflags "-H windowsgui -s -w" -o "$PSScriptRoot\build\SirThor.exe" . }
    $hash = (Get-FileHash "$PSScriptRoot\build\SirThor.exe" -Algorithm SHA256).Hash
    Set-Content "$PSScriptRoot\build\SirThor.exe.sha256" "$hash  SirThor.exe"
    Write-Host "OK: build\SirThor.exe  SHA-256 $hash"
} finally {
    Pop-Location
}
