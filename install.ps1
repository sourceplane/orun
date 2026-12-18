# Installs the orun CLI on Windows for the current user. No administrator
# rights are needed. Works in Windows PowerShell 5.1 and PowerShell 7:
#
#   irm https://raw.githubusercontent.com/sourceplane/orun/main/install.ps1 | iex
#
# Settings, as environment variables:
#   ORUN_VERSION       release tag to install, e.g. v2.97.0 (default: latest)
#   ORUN_INSTALL_DIR   destination (default: %LOCALAPPDATA%\Programs\orun)
#   ORUN_REPO          GitHub repository (default: sourceplane/orun)
#   ORUN_DOWNLOAD_URL  folder URL holding the release files, for a mirror;
#                      needs ORUN_VERSION
#
# This file stays plain ASCII: Windows PowerShell 5.1 misreads anything else.

# Everything runs in a child scope, so nothing here changes the session it is
# pasted into, and failures throw: "exit" would close the user's window.
& {
    Set-StrictMode -Version 2
    $ErrorActionPreference = 'Stop'
    # The progress bar slows a 5.1 download many times over.
    $ProgressPreference = 'SilentlyContinue'

    function Get-Setting([string]$Name, [string]$Default) {
        $value = [Environment]::GetEnvironmentVariable($Name)
        if ([string]::IsNullOrEmpty($value)) { return $Default }
        return $value
    }

    function Get-MachineArch {
        # The registry names the machine. The process variable names this
        # PowerShell, which on an ARM64 machine may be an emulated x64 one.
        $arch = $null
        try {
            $key = 'HKLM:\SYSTEM\CurrentControlSet\Control\Session Manager\Environment'
            $arch = (Get-ItemProperty -Path $key -Name PROCESSOR_ARCHITECTURE).PROCESSOR_ARCHITECTURE
        } catch {
            $arch = $env:PROCESSOR_ARCHITEW6432
            if (-not $arch) { $arch = $env:PROCESSOR_ARCHITECTURE }
        }
        switch ($arch) {
            'AMD64' { return 'amd64' }
            'ARM64' { return 'arm64' }
            default { throw "orun: unsupported architecture: $arch (supported: AMD64, ARM64)" }
        }
    }

    function Get-LatestTag([string]$Repo) {
        # The page redirects to the tag; unlike the API it has no rate limit.
        $url = "https://github.com/$Repo/releases/latest"
        $request = [Net.WebRequest]::Create($url)
        $request.Method = 'HEAD'
        $request.AllowAutoRedirect = $false
        $response = $request.GetResponse()
        try { $location = [string]$response.Headers['Location'] } finally { $response.Close() }
        if ($location -notmatch '/tag/([^/]+)$') {
            throw "orun: could not resolve the latest release from $url"
        }
        return $Matches[1]
    }

    function Add-ToUserPath([string]$Dir) {
        # Through the registry, unexpanded: the .NET call would expand every
        # %VARIABLE% in the user's PATH and write the result back for good.
        $key = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $true)
        try {
            $current = [string]$key.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
            $present = $current -split ';' | Where-Object {
                [Environment]::ExpandEnvironmentVariables($_).TrimEnd('\') -eq $Dir.TrimEnd('\')
            }
            if ($present) { return $false }
            $new = (@($current.TrimEnd(';'), $Dir) | Where-Object { $_ }) -join ';'
            $key.SetValue('Path', $new, [Microsoft.Win32.RegistryValueKind]::ExpandString)
        } finally {
            $key.Close()
        }
        # Clearing a variable that does not exist changes nothing, but tells
        # Explorer that the environment changed, so new terminals see PATH.
        [Environment]::SetEnvironmentVariable('ORUN_INSTALL_PATH_CHANGED', $null, 'User')
        return $true
    }

    if ($env:OS -ne 'Windows_NT') {
        throw 'orun: this installer is for Windows. On macOS and Linux use install.sh.'
    }
    # 5.1 offers GitHub older protocols unless told otherwise.
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12

    $repo = Get-Setting 'ORUN_REPO' 'sourceplane/orun'
    $version = Get-Setting 'ORUN_VERSION' 'latest'
    $baseUrl = Get-Setting 'ORUN_DOWNLOAD_URL' ''
    $installDir = Get-Setting 'ORUN_INSTALL_DIR' (Join-Path $env:LOCALAPPDATA 'Programs\orun')
    $installDir = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($installDir)

    $arch = Get-MachineArch
    if ($version -eq 'latest') {
        if ($baseUrl) { throw 'orun: ORUN_DOWNLOAD_URL needs ORUN_VERSION' }
        $version = Get-LatestTag $repo
    }
    if (-not $baseUrl) { $baseUrl = "https://github.com/$repo/releases/download/$version" }
    $baseUrl = $baseUrl.TrimEnd('/')
    $archive = "orun_$($version -replace '^v', '')_windows_$arch.zip"

    $tmp = Join-Path ([IO.Path]::GetTempPath()) ('orun-install-' + [Guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Path $tmp | Out-Null
    try {
        Write-Host "Installing orun $version for windows/$arch"
        Write-Host "Download: $baseUrl/$archive"
        $zip = Join-Path $tmp $archive
        $sums = Join-Path $tmp 'checksums.txt'
        try {
            Invoke-WebRequest -UseBasicParsing -Uri "$baseUrl/$archive" -OutFile $zip
            Invoke-WebRequest -UseBasicParsing -Uri "$baseUrl/checksums.txt" -OutFile $sums
        } catch {
            throw "orun: could not download $version for windows/$arch from ${baseUrl}: $($_.Exception.Message) (releases before the first Windows build have no Windows archive)"
        }

        $expected = $null
        foreach ($line in Get-Content -Path $sums) {
            $fields = $line.Trim() -split '\s+', 2
            if ($fields.Count -eq 2 -and $fields[1].TrimStart('*') -eq $archive) { $expected = $fields[0] }
        }
        if (-not $expected) { throw "orun: checksums.txt has no entry for $archive; nothing was installed" }
        $actual = (Get-FileHash -Algorithm SHA256 -Path $zip).Hash
        if ($actual -ne $expected) {
            throw "orun: checksum mismatch for ${archive}: expected $expected, got $actual; nothing was installed"
        }
        Write-Host 'Checksum verified'

        $unpacked = Join-Path $tmp 'unpacked'
        Expand-Archive -Path $zip -DestinationPath $unpacked
        $source = Join-Path $unpacked 'orun.exe'
        if (-not (Test-Path -LiteralPath $source)) { throw 'orun: the archive did not contain orun.exe' }

        New-Item -ItemType Directory -Force -Path $installDir | Out-Null
        $target = Join-Path $installDir 'orun.exe'
        # A running orun.exe (an editor's MCP server) cannot be overwritten,
        # but it can be moved aside; the next install removes it.
        Get-ChildItem -Path $installDir -Filter 'orun.exe.old-*' | Remove-Item -Force -ErrorAction SilentlyContinue
        $old = $null
        if (Test-Path -LiteralPath $target) {
            $old = "$target.old-" + [Guid]::NewGuid().ToString('N')
            Move-Item -LiteralPath $target -Destination $old
        }
        try {
            Move-Item -LiteralPath $source -Destination $target
        } catch {
            if ($old) { Move-Item -LiteralPath $old -Destination $target }
            throw
        }
        if ($old) { Remove-Item -LiteralPath $old -Force -ErrorAction SilentlyContinue }
        Write-Host "Installed to: $target"
    } finally {
        Remove-Item -LiteralPath $tmp -Recurse -Force -ErrorAction SilentlyContinue
    }

    if (Add-ToUserPath $installDir) {
        Write-Host "Added $installDir to your user PATH. Terminals and editors that are already open need a restart to see it."
    }
    if (($env:Path -split ';') -notcontains $installDir) { $env:Path = "$env:Path;$installDir" }

    Write-Host 'Run: orun --help'
}
