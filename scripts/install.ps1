#Requires -Version 5.1
<#
.SYNOPSIS
    Installs TraceSlice Agent Tracing (traceslice-agent-tracing) on Windows.

.DESCRIPTION
    Downloads the official Windows amd64 release archive from TraceSlice CDN
    (with automatic fallback to GitHub Releases), verifies its SHA256 checksum,
    installs traceslice-agent-tracing.exe into %LOCALAPPDATA%\TraceSlice\bin\
    (by default), and adds the directory to the current user's PATH without
    requiring Administrator privileges.

.EXAMPLE
    irm https://dl.traceslice.com/install.ps1 | iex

.EXAMPLE
    $env:TRACESLICE_AGENT = "codex"; irm https://dl.traceslice.com/install.ps1 | iex

.EXAMPLE
    $env:TRACESLICE_AGENT = "codex"; $env:TRACESLICE_API_KEY = "<your-write-api-key>"; irm https://dl.traceslice.com/install.ps1 | iex

.EXAMPLE
    $env:TRACESLICE_VERSION = "v0.0.1"; irm https://dl.traceslice.com/install.ps1 | iex

.EXAMPLE
    $env:TRACESLICE_INSTALL_DIR = "C:\Tools\TraceSlice"; irm https://dl.traceslice.com/install.ps1 | iex
#>

param(
    [string]$Agent = $env:TRACESLICE_AGENT,
    [string]$ApiKey = $env:TRACESLICE_API_KEY,
    [string]$Endpoint = $env:TRACESLICE_OTLP_ENDPOINT,
    [string]$Version = $env:TRACESLICE_VERSION,
    [string]$InstallDir = $env:TRACESLICE_INSTALL_DIR,
    [string]$DownloadBaseUrl = $env:TRACESLICE_DOWNLOAD_BASE_URL
)

Set-StrictMode -Version Latest
$ErrorActionPreference = "Stop"

function Read-ExistingConfig {
    $cfgDir = if (-not [string]::IsNullOrWhiteSpace($env:TRACESLICE_CONFIG_DIR)) {
        $env:TRACESLICE_CONFIG_DIR
    } elseif (-not [string]::IsNullOrWhiteSpace($env:USERPROFILE)) {
        Join-Path -Path $env:USERPROFILE -ChildPath ".traceslice"
    } else {
        $null
    }

    if ([string]::IsNullOrWhiteSpace($cfgDir)) {
        return $null
    }

    $cfgFile = Join-Path -Path $cfgDir -ChildPath "config.json"
    if (-not (Test-Path -LiteralPath $cfgFile -PathType Leaf)) {
        return $null
    }

    try {
        return (Get-Content -LiteralPath $cfgFile -Raw -Encoding UTF8 | ConvertFrom-Json)
    } catch {
        return $null
    }
}

function Read-SecretPrompt {
    param([string]$Prompt)
    $secure = Read-Host -Prompt $Prompt -AsSecureString
    if ($null -eq $secure) {
        return ""
    }
    $bstr = [System.Runtime.InteropServices.Marshal]::SecureStringToBSTR($secure)
    try {
        return [System.Runtime.InteropServices.Marshal]::PtrToStringBSTR($bstr)
    } finally {
        [System.Runtime.InteropServices.Marshal]::ZeroFreeBSTR($bstr)
    }
}

function Invoke-TraceSliceConnect {
    param(
        [string]$BinaryPath,
        [string]$AgentName,
        [string]$ApiKeyValue,
        [string]$EndpointValue
    )

    $defaultEndpoint = "https://cloud.traceslice.com"
    $existing = Read-ExistingConfig
    $existingKey = ""
    $existingEndpoint = ""
    if ($null -ne $existing) {
        if ($existing.PSObject.Properties.Match("api_key").Count -gt 0 -and -not [string]::IsNullOrWhiteSpace($existing.api_key)) {
            $existingKey = $existing.api_key.Trim()
        }
        if ($existing.PSObject.Properties.Match("endpoint").Count -gt 0 -and -not [string]::IsNullOrWhiteSpace($existing.endpoint)) {
            $existingEndpoint = $existing.endpoint.Trim()
        }
    }

    $promptDefaultEp = if (-not [string]::IsNullOrWhiteSpace($existingEndpoint)) { $existingEndpoint } else { $defaultEndpoint }
    $finalKey = if (-not [string]::IsNullOrWhiteSpace($ApiKeyValue)) { $ApiKeyValue.Trim() } else { "" }
    $finalEp = if (-not [string]::IsNullOrWhiteSpace($EndpointValue)) { $EndpointValue.Trim() } else { "" }
    $interactive = $false

    if ([string]::IsNullOrWhiteSpace($finalKey)) {
        if (-not [string]::IsNullOrWhiteSpace($existingKey)) {
            Write-Host "  Reusing existing TraceSlice credentials from local config."
        } else {
            $interactive = $true
            Write-Host "  Configuring TraceSlice for agent '$AgentName'..."
            $finalKey = (Read-SecretPrompt -Prompt "  TraceSlice API Key").Trim()
            if ([string]::IsNullOrWhiteSpace($finalKey)) {
                Write-Host ""
                Write-Host "✗ Setup incomplete: traceslice-agent-tracing was installed to $BinaryPath, but API Key is required." -ForegroundColor Red
                Write-Host "  Retry connecting:"
                Write-Host "    `"$BinaryPath`" connect $AgentName --api-key <your-write-api-key>"
                throw "API Key is required."
            }
        }
    }

    if ([string]::IsNullOrWhiteSpace($finalEp) -and $interactive) {
        $inputEp = Read-Host -Prompt "  TraceSlice Endpoint [$promptDefaultEp]"
        if (-not [string]::IsNullOrWhiteSpace($inputEp)) {
            $finalEp = $inputEp.Trim()
        }
    }

    $connectArgs = @("connect", $AgentName)
    if (-not [string]::IsNullOrWhiteSpace($finalKey)) {
        $connectArgs += @("--api-key", $finalKey)
    }
    if (-not [string]::IsNullOrWhiteSpace($finalEp)) {
        $connectArgs += @("--endpoint", $finalEp)
    }

    & $BinaryPath @connectArgs
    if ($LASTEXITCODE -ne 0) {
        Write-Host ""
        Write-Host "✗ Setup incomplete: traceslice-agent-tracing was installed to $BinaryPath, but connecting '$AgentName' failed (exit code $LASTEXITCODE)." -ForegroundColor Red
        Write-Host "  Retry connecting:"
        Write-Host "    `"$BinaryPath`" connect $AgentName --api-key <your-write-api-key>"
        Write-Host "  Or run diagnostics:"
        Write-Host "    `"$BinaryPath`" doctor"
        throw "Failed to connect '$AgentName' (exit code $LASTEXITCODE)."
    }
}

function Install-TraceSlice {
    param(
        [string]$Agent = $env:TRACESLICE_AGENT,
        [string]$ApiKey = $env:TRACESLICE_API_KEY,
        [string]$Endpoint = $env:TRACESLICE_OTLP_ENDPOINT,
        [string]$Version = $env:TRACESLICE_VERSION,
        [string]$InstallDir = $env:TRACESLICE_INSTALL_DIR,
        [string]$DownloadBaseUrl = $env:TRACESLICE_DOWNLOAD_BASE_URL
    )

    $repo = "traceslice/traceslice-agent-tracing"
    $binName = "traceslice-agent-tracing.exe"
    $projectName = "traceslice-agent-tracing"
    $cdnBaseUrl = "https://dl.traceslice.com/agent-tracing"
    $githubBaseUrl = "https://github.com/$repo/releases/download"

    # Ensure TLS 1.2 on Windows PowerShell 5.1
    try {
        [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
    } catch {
        # Ignore on runtimes where SecurityProtocol is managed automatically
    }

    # Detect CPU architecture
    $arch = $null
    try {
        $osArch = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString().ToUpperInvariant()
    } catch {
        $osArch = ($env:PROCESSOR_ARCHITECTURE + "").ToUpperInvariant()
    }
    if ($env:PROCESSOR_ARCHITEW6432) {
        $osArch = $env:PROCESSOR_ARCHITEW6432.ToUpperInvariant()
    }

    switch ($osArch) {
        "AMD64" { $arch = "amd64" }
        "X64"   { $arch = "amd64" }
        "ARM64" {
            throw "Windows ARM64 is not yet built as a native release target. Currently supported Windows target: windows/amd64."
        }
        default {
            throw "Unsupported Windows CPU architecture: '$osArch'. Supported target: windows/amd64."
        }
    }

    if ([string]::IsNullOrWhiteSpace($InstallDir)) {
        if ([string]::IsNullOrWhiteSpace($env:LOCALAPPDATA)) {
            throw "LOCALAPPDATA is not set. Please set TRACESLICE_INSTALL_DIR to a writable directory."
        }
        $InstallDir = Join-Path -Path $env:LOCALAPPDATA -ChildPath "TraceSlice\bin"
    }

    $tempRoot = Join-Path -Path ([System.IO.Path]::GetTempPath()) -ChildPath ("traceslice-install-" + [System.Guid]::NewGuid().ToString("N"))
    New-Item -ItemType Directory -Path $tempRoot -Force | Out-Null

    $totalSteps = if (-not [string]::IsNullOrWhiteSpace($Agent)) { 2 } else { 1 }
    $connectPhase = $false

    try {
        Write-Host ""
        Write-Host "[1/$totalSteps] Installing $projectName (windows/$arch)..." -ForegroundColor Cyan

        # Resolve target version
        if ([string]::IsNullOrWhiteSpace($Version)) {
            Write-Host "  Fetching latest release..."
            $latestTag = $null

            $latestTxtUrl = if (-not [string]::IsNullOrWhiteSpace($DownloadBaseUrl)) {
                "$($DownloadBaseUrl.TrimEnd('/'))/latest.txt"
            } else {
                "$cdnBaseUrl/latest.txt"
            }

            try {
                $latestResp = Invoke-RestMethod -Uri $latestTxtUrl -Headers @{ "User-Agent" = "traceslice-installer" }
                if ($latestResp -is [string] -and -not [string]::IsNullOrWhiteSpace($latestResp)) {
                    $latestTag = $latestResp.Trim()
                }
            } catch {
                # Fallback to GitHub Releases
            }

            if ([string]::IsNullOrWhiteSpace($latestTag)) {
                try {
                    $req = [System.Net.HttpWebRequest]::Create("https://github.com/$repo/releases/latest")
                    $req.AllowAutoRedirect = $true
                    $req.UserAgent = "traceslice-installer"
                    $resp = $req.GetResponse()
                    try {
                        $finalUri = $resp.ResponseUri.AbsoluteUri
                        if ($finalUri -match "/releases/tag/([^/?#]+)") {
                            $latestTag = $Matches[1]
                        }
                    } finally {
                        $resp.Close()
                    }
                } catch {
                    # Fallback to GitHub Releases API
                }
            }

            if ([string]::IsNullOrWhiteSpace($latestTag)) {
                try {
                    $releaseInfo = Invoke-RestMethod -Uri "https://api.github.com/repos/$repo/releases/latest" -Headers @{ "User-Agent" = "traceslice-installer" }
                    $latestTag = $releaseInfo.tag_name
                } catch {
                    throw "Failed to resolve the latest release from dl.traceslice.com or GitHub. Check your network connection or set `$env:TRACESLICE_VERSION = 'vX.Y.Z'. Details: $($_.Exception.Message)"
                }
            }

            if ([string]::IsNullOrWhiteSpace($latestTag)) {
                throw "Could not determine the latest release tag."
            }
            $Version = $latestTag
        }

        $trimmed = $Version.Trim()
        if ($trimmed.StartsWith("v")) {
            $tag = $trimmed
            $bareVersion = $trimmed.Substring(1)
        } else {
            $tag = "v$trimmed"
            $bareVersion = $trimmed
        }

        if ([string]::IsNullOrWhiteSpace($bareVersion)) {
            throw "Invalid TRACESLICE_VERSION: '$Version'."
        }

        $archiveName = "${projectName}_${bareVersion}_windows_${arch}.zip"
        $archivePath = Join-Path -Path $tempRoot -ChildPath $archiveName
        $checksumsPath = Join-Path -Path $tempRoot -ChildPath "checksums.txt"

        if (-not [string]::IsNullOrWhiteSpace($DownloadBaseUrl)) {
            $baseUrl = $DownloadBaseUrl.TrimEnd("/")
            if (-not ($baseUrl.StartsWith("https://") -or $baseUrl.StartsWith("http://127.0.0.1:") -or $baseUrl.StartsWith("http://localhost:"))) {
                throw "Refusing non-HTTPS download base URL: '$baseUrl'."
            }

            $archiveUrl = "$baseUrl/$tag/$archiveName"
            $checksumsUrl = "$baseUrl/$tag/checksums.txt"

            Write-Host "  Downloading $projectName $tag (windows/$arch)..."
            try {
                Invoke-WebRequest -Uri $archiveUrl -OutFile $archivePath -UseBasicParsing
            } catch {
                throw "Failed to download $archiveUrl. Verify that version '$tag' exists and is reachable. Details: $($_.Exception.Message)"
            }

            Write-Host "  Downloading checksums.txt..."
            try {
                Invoke-WebRequest -Uri $checksumsUrl -OutFile $checksumsPath -UseBasicParsing
            } catch {
                throw "Failed to download $checksumsUrl. Existing installation was not modified. Details: $($_.Exception.Message)"
            }
        } else {
            $primaryArchiveUrl = "$cdnBaseUrl/$tag/$archiveName"
            $primaryChecksumsUrl = "$cdnBaseUrl/$tag/checksums.txt"
            $fallbackArchiveUrl = "$githubBaseUrl/$tag/$archiveName"
            $fallbackChecksumsUrl = "$githubBaseUrl/$tag/checksums.txt"

            Write-Host "  Downloading $projectName $tag (windows/$arch)..."
            $usedFallback = $false
            try {
                Invoke-WebRequest -Uri $primaryArchiveUrl -OutFile $archivePath -UseBasicParsing
            } catch {
                Write-Warning "Failed to download from dl.traceslice.com, falling back to GitHub Releases..."
                $usedFallback = $true
                try {
                    Invoke-WebRequest -Uri $fallbackArchiveUrl -OutFile $archivePath -UseBasicParsing
                } catch {
                    throw "Failed to download $projectName $tag from dl.traceslice.com or GitHub Releases. Verify that version '$tag' exists and check your network. Details: $($_.Exception.Message)"
                }
            }

            Write-Host "  Downloading checksums.txt..."
            if ($usedFallback) {
                try {
                    Invoke-WebRequest -Uri $fallbackChecksumsUrl -OutFile $checksumsPath -UseBasicParsing
                } catch {
                    throw "Failed to download $fallbackChecksumsUrl. Existing installation was not modified. Details: $($_.Exception.Message)"
                }
            } else {
                try {
                    Invoke-WebRequest -Uri $primaryChecksumsUrl -OutFile $checksumsPath -UseBasicParsing
                } catch {
                    Write-Warning "Failed to download checksums.txt from dl.traceslice.com, falling back to GitHub Releases..."
                    try {
                        Invoke-WebRequest -Uri $fallbackChecksumsUrl -OutFile $checksumsPath -UseBasicParsing
                    } catch {
                        throw "Failed to download $fallbackChecksumsUrl. Existing installation was not modified. Details: $($_.Exception.Message)"
                    }
                }
            }
        }

        Write-Host "  Verifying SHA256 checksum..."
        $expectedHash = $null
        foreach ($line in (Get-Content -LiteralPath $checksumsPath -Encoding UTF8)) {
            $trimmedLine = $line.Trim()
            if ([string]::IsNullOrWhiteSpace($trimmedLine)) { continue }
            $parts = $trimmedLine -split "\s+", 2
            if ($parts.Length -eq 2) {
                $fileName = $parts[1].Trim().TrimStart("*")
                if ($fileName -eq $archiveName) {
                    $expectedHash = $parts[0].Trim().ToLowerInvariant()
                    break
                }
            }
        }

        if ([string]::IsNullOrWhiteSpace($expectedHash)) {
            throw "Checksum entry for '$archiveName' not found in checksums.txt. Aborting without modifying existing installation."
        }

        $actualHash = (Get-FileHash -LiteralPath $archivePath -Algorithm SHA256).Hash.ToLowerInvariant()
        if ($actualHash -ne $expectedHash) {
            throw "SHA256 checksum mismatch for '$archiveName'!`n  Expected: $expectedHash`n  Actual:   $actualHash`nAborting without modifying existing installation."
        }

        $extractDir = Join-Path -Path $tempRoot -ChildPath "extract"
        Expand-Archive -LiteralPath $archivePath -DestinationPath $extractDir -Force

        $extractedBin = Join-Path -Path $extractDir -ChildPath $binName
        if (-not (Test-Path -LiteralPath $extractedBin -PathType Leaf)) {
            throw "Expected binary '$binName' was not found inside '$archiveName'."
        }

        # Ensure destination directory exists
        if (-not (Test-Path -LiteralPath $InstallDir -PathType Container)) {
            New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
        }

        $targetBin = Join-Path -Path $InstallDir -ChildPath $binName
        $stagedBin = Join-Path -Path $InstallDir -ChildPath (".$binName.tmp." + $PID)
        $backupBin = Join-Path -Path $InstallDir -ChildPath "$binName.old"

        Copy-Item -LiteralPath $extractedBin -Destination $stagedBin -Force

        # Clean up any leftover .old file from a previous in-use upgrade
        if (Test-Path -LiteralPath $backupBin -PathType Leaf) {
            try {
                Remove-Item -LiteralPath $backupBin -Force -ErrorAction Stop
            } catch {
                # Previous process may still be exiting; use a unique backup name below if needed
            }
        }

        $movedBackup = $false
        $activeBackup = $backupBin
        try {
            if (Test-Path -LiteralPath $targetBin -PathType Leaf) {
                if (Test-Path -LiteralPath $activeBackup -PathType Leaf) {
                    $activeBackup = Join-Path -Path $InstallDir -ChildPath ("$binName.old." + [System.Guid]::NewGuid().ToString("N").Substring(0, 8))
                }
                # Windows allows renaming a running executable even when direct overwrite is denied.
                Move-Item -LiteralPath $targetBin -Destination $activeBackup -Force -ErrorAction Stop
                $movedBackup = $true
            }

            Move-Item -LiteralPath $stagedBin -Destination $targetBin -Force -ErrorAction Stop

            if ($movedBackup -and (Test-Path -LiteralPath $activeBackup -PathType Leaf)) {
                try {
                    Remove-Item -LiteralPath $activeBackup -Force -ErrorAction Stop
                } catch {
                    Write-Warning "Previous binary was in use and has been moved to '$activeBackup'. You can safely delete it after any running hook finishes."
                }
            }
        } catch {
            if (Test-Path -LiteralPath $stagedBin -PathType Leaf) {
                Remove-Item -LiteralPath $stagedBin -Force -ErrorAction SilentlyContinue
            }
            if ($movedBackup -and (Test-Path -LiteralPath $activeBackup -PathType Leaf) -and -not (Test-Path -LiteralPath $targetBin -PathType Leaf)) {
                Move-Item -LiteralPath $activeBackup -Destination $targetBin -Force -ErrorAction SilentlyContinue
            }
            throw "Failed to install '$targetBin' (file may be locked by another process). Existing version has been preserved. Details: $($_.Exception.Message)"
        }

        # Add InstallDir to User PATH if not already present
        $normalizedInstallDir = $InstallDir.TrimEnd("\")
        $userPath = [Environment]::GetEnvironmentVariable("Path", "User")
        $userEntries = @()
        if (-not [string]::IsNullOrWhiteSpace($userPath)) {
            $userEntries = $userPath -split ";" | Where-Object { -not [string]::IsNullOrWhiteSpace($_) }
        }
        $inUserPath = $false
        foreach ($entry in $userEntries) {
            if ($entry.Trim().TrimEnd("\").Equals($normalizedInstallDir, [System.StringComparison]::OrdinalIgnoreCase)) {
                $inUserPath = $true
                break
            }
        }
        if (-not $inUserPath) {
            $newUserPath = if ([string]::IsNullOrWhiteSpace($userPath)) {
                $InstallDir
            } else {
                "$userPath;$InstallDir"
            }
            [Environment]::SetEnvironmentVariable("Path", $newUserPath, "User")
            Write-Host "Added '$InstallDir' to your User PATH."
        }

        # Also update the current PowerShell session's PATH immediately
        $sessionEntries = @()
        if (-not [string]::IsNullOrWhiteSpace($env:Path)) {
            $sessionEntries = $env:Path -split ";" | Where-Object { -not [string]::IsNullOrWhiteSpace($_) }
        }
        $inSessionPath = $false
        foreach ($entry in $sessionEntries) {
            if ($entry.Trim().TrimEnd("\").Equals($normalizedInstallDir, [System.StringComparison]::OrdinalIgnoreCase)) {
                $inSessionPath = $true
                break
            }
        }
        if (-not $inSessionPath) {
            $env:Path = "$InstallDir;$env:Path"
        }

        $installedVersion = ((& $targetBin --version 2>$null) | Select-Object -First 1)
        if ([string]::IsNullOrWhiteSpace($installedVersion)) {
            $installedVersion = "$projectName $tag"
        }
        Write-Host "  ✓ Installed $installedVersion to $targetBin" -ForegroundColor Green

        if (-not [string]::IsNullOrWhiteSpace($Agent)) {
            $connectPhase = $true
            $trimmedAgent = $Agent.Trim()
            Write-Host ""
            Write-Host "[2/$totalSteps] Connecting $trimmedAgent..." -ForegroundColor Cyan
            Invoke-TraceSliceConnect -BinaryPath $targetBin -AgentName $trimmedAgent -ApiKeyValue $ApiKey -EndpointValue $Endpoint
            Write-Host ""
            Write-Host "✓ Setup complete! '$trimmedAgent' is now connected to TraceSlice." -ForegroundColor Green
            Write-Host "  Start a new $trimmedAgent session to begin capturing traces."
        } else {
            Write-Host ""
            Write-Host "✓ Installation complete! $projectName is ready." -ForegroundColor Green
            Write-Host ""
            Write-Host "Next steps - connect your AI agent and verify setup:"
            Write-Host "  $projectName connect codex ``"
            Write-Host "    --api-key <your-write-api-key>"
            Write-Host ""
            Write-Host "  $projectName doctor"
        }
    } catch {
        if (-not $connectPhase) {
            Write-Host ""
            Write-Host "✗ Installation failed: $($_.Exception.Message)" -ForegroundColor Red
        }
        throw
    } finally {
        if (Test-Path -LiteralPath $tempRoot) {
            Remove-Item -LiteralPath $tempRoot -Recurse -Force -ErrorAction SilentlyContinue
        }
    }
}

Install-TraceSlice -Agent $Agent -ApiKey $ApiKey -Endpoint $Endpoint -Version $Version -InstallDir $InstallDir -DownloadBaseUrl $DownloadBaseUrl
