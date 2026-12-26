$script:LLGoRepository = 'xgo-dev/llgo'
$script:LLGoGoVersion = '1.27.0'
$script:LLGoLLVMMinMajor = 16
$script:LLGoLLVMDefaultVersion = '23.1.6'

function ConvertTo-LLGoArchitecture {
  param([Parameter(Mandatory = $true)][string]$Architecture)

  switch ($Architecture.ToLowerInvariant()) {
    { $_ -in @('x64', 'amd64', 'x86_64') } { return 'amd64' }
    { $_ -in @('arm64', 'aarch64') } { return 'arm64' }
    { $_ -in @('x86', 'i386', 'i486', 'i586', 'i686', '386') } { return '386' }
    default { throw "Unsupported Windows architecture: $Architecture" }
  }
}

function Get-LLGoNativeArchitecture {
  try {
    return (ConvertTo-LLGoArchitecture `
      ([Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString()))
  } catch {
    $architecture = if ($env:PROCESSOR_ARCHITEW6432) {
      $env:PROCESSOR_ARCHITEW6432
    } else {
      $env:PROCESSOR_ARCHITECTURE
    }
    return (ConvertTo-LLGoArchitecture $architecture)
  }
}

function Resolve-LLGoInstallArchitecture {
  if ($env:LLGO_ARCH) { return ConvertTo-LLGoArchitecture $env:LLGO_ARCH }
  return Get-LLGoNativeArchitecture
}

function ConvertTo-LLGoVersion {
  param([Parameter(Mandatory = $true)][string]$Version)

  $normalized = $Version -replace '^v', ''
  if ($normalized -notmatch '^[0-9A-Za-z][0-9A-Za-z.+-]*$') {
    throw "Invalid LLGo version: $Version"
  }
  return $normalized
}

function Invoke-LLGoDownload {
  param(
    [Parameter(Mandatory = $true)][string]$Uri,
    [Parameter(Mandatory = $true)][string]$OutFile
  )

  for ($attempt = 1; $attempt -le 5; $attempt++) {
    try {
      Invoke-WebRequest -UseBasicParsing -Uri $Uri -OutFile $OutFile
      return
    } catch {
      if ($attempt -eq 5) { throw }
      Start-Sleep -Seconds (2 * $attempt)
    }
  }
}

function Get-LLGoLatestVersion {
  $response = Invoke-WebRequest `
    -UseBasicParsing `
    -Method Head `
    -Uri "https://github.com/$script:LLGoRepository/releases/latest"
  $releaseUri = if ($response.BaseResponse.ResponseUri) {
    $response.BaseResponse.ResponseUri
  } elseif ($response.BaseResponse.RequestMessage.RequestUri) {
    $response.BaseResponse.RequestMessage.RequestUri
  } else {
    throw 'The latest GitHub release redirect did not expose its destination'
  }
  $tag = [IO.Path]::GetFileName($releaseUri.AbsolutePath)
  if (-not $tag -or $tag -eq 'latest') {
    throw 'The latest GitHub release redirect does not have a tag'
  }
  return (ConvertTo-LLGoVersion $tag)
}

function Get-LLGoClangTarget {
  param([string]$Clang)

  if (-not $Clang) { return '' }
  try {
    return (& $Clang -dumpmachine 2>$null | Select-Object -First 1).Trim()
  } catch {
    return ''
  }
}

function Get-LLGoClangVersionLine {
  param([string]$Clang)

  if (-not $Clang -or -not (Test-Path -LiteralPath $Clang)) { return '' }
  try {
    return (& $Clang --version 2>$null | Select-Object -First 1).Trim()
  } catch {
    return ''
  }
}

function Get-LLGoClangMajorVersion {
  param([string]$Clang)

  $line = Get-LLGoClangVersionLine $Clang
  if ($line -match 'clang version (\d+)\.') {
    return [int]$Matches[1]
  }
  return 0
}

function Resolve-LLGoWindowsABI {
  param([Parameter(Mandatory = $true)][string]$Architecture)

  if ($env:LLGO_ABI) {
    $abi = $env:LLGO_ABI.ToLowerInvariant()
    if ($abi -notin @('msvc', 'mingw')) {
      throw 'LLGO_ABI must be msvc or mingw'
    }
    return $abi
  }

  if ($env:MSYSTEM -in @('CLANG64', 'CLANGARM64')) {
    return 'mingw'
  }
  if ($env:VSCMD_ARG_TGT_ARCH -or $env:VCINSTALLDIR) {
    return 'msvc'
  }

  $clang = Get-Command clang.exe -ErrorAction SilentlyContinue
  $target = if ($clang) { Get-LLGoClangTarget $clang.Source } else { '' }
  if ($target -match '(windows-gnu|mingw32)') { return 'mingw' }
  if ($target -match 'windows-msvc') { return 'msvc' }

  $mingwSubdirectory = if ($Architecture -eq 'arm64') { 'clangarm64' } else { 'clang64' }
  $mingwClang = Join-Path "${env:SystemDrive}\msys64" "$mingwSubdirectory\bin\clang.exe"
  $vswhere = Join-Path ${env:ProgramFiles(x86)} 'Microsoft Visual Studio\Installer\vswhere.exe'
  $hasMinGW = Test-Path -LiteralPath $mingwClang
  $hasMSVC = Test-Path -LiteralPath $vswhere
  if ($hasMinGW -and -not $hasMSVC) { return 'mingw' }

  # MSVC is the native Windows ABI and the least surprising default when no
  # installed compiler or activated shell identifies an existing profile.
  return 'msvc'
}

function Add-LLGoProcessPath {
  param([Parameter(Mandatory = $true)][string[]]$Directories)

  $parts = [Collections.Generic.List[string]]::new()
  foreach ($directory in $Directories) {
    if ($directory -and (Test-Path -LiteralPath $directory)) {
      $parts.Add($directory)
    }
  }
  foreach ($directory in ($env:PATH -split ';')) {
    if ($directory) { $parts.Add($directory) }
  }
  $env:PATH = ($parts | Select-Object -Unique) -join ';'
}

function Add-LLGoUserPath {
  param([Parameter(Mandatory = $true)][string[]]$Directories)

  $existing = [Environment]::GetEnvironmentVariable('Path', 'User')
  $parts = [Collections.Generic.List[string]]::new()
  foreach ($directory in $Directories) {
    if ($directory -and (Test-Path -LiteralPath $directory)) {
      $parts.Add($directory)
    }
  }
  foreach ($directory in ($existing -split ';')) {
    if ($directory) { $parts.Add($directory) }
  }

  $seen = [Collections.Generic.HashSet[string]]::new(
    [StringComparer]::OrdinalIgnoreCase
  )
  $unique = foreach ($directory in $parts) {
    if ($seen.Add($directory.TrimEnd('\'))) { $directory.TrimEnd('\') }
  }
  [Environment]::SetEnvironmentVariable('Path', ($unique -join ';'), 'User')
}

function Invoke-LLGoWinGet {
  param([Parameter(Mandatory = $true)][string[]]$Arguments)

  $winget = Get-Command winget.exe -ErrorAction SilentlyContinue
  if (-not $winget) {
    throw 'WinGet is required to install Windows dependencies'
  }
  & $winget.Source @Arguments | Out-Host
  if ($LASTEXITCODE -ne 0) {
    throw "winget failed with exit code $LASTEXITCODE"
  }
}

function Install-LLGoWinGetPackage {
  param(
    [Parameter(Mandatory = $true)][string]$Identifier,
    [string]$Version,
    [string]$Override
  )

  $arguments = @(
    'install', '--id', $Identifier, '--exact',
    '--accept-package-agreements', '--accept-source-agreements',
    '--disable-interactivity'
  )
  if ($Version) { $arguments += @('--version', $Version) }
  if ($Override) { $arguments += @('--override', $Override) }
  Invoke-LLGoWinGet $arguments
}

function ConvertTo-LLGoGoVersion {
  param([Parameter(Mandatory = $true)][string]$Version)

  $match = [regex]::Match($Version, '(?:^|\s)go(\d+)\.(\d+)(?:\.(\d+))?')
  if (-not $match.Success) { throw "Invalid Go version: $Version" }
  $patch = if ($match.Groups[3].Success) { $match.Groups[3].Value } else { '0' }
  return [version]"$($match.Groups[1].Value).$($match.Groups[2].Value).$patch"
}

function Test-LLGoGoVersion {
  $go = Get-Command go.exe -ErrorAction SilentlyContinue
  if (-not $go) { return $false }
  try {
    $reportedVersion = (& $go.Source env GOVERSION).Trim()
    $version = ConvertTo-LLGoGoVersion $reportedVersion
    return $version -ge [version]$script:LLGoGoVersion
  } catch {
    return $false
  }
}

function Install-LLGoGo {
  if (Test-LLGoGoVersion) { return @() }

  Install-LLGoWinGetPackage -Identifier 'GoLang.Go' -Version $script:LLGoGoVersion
  $goBin = Join-Path $env:ProgramFiles 'Go\bin'
  if (-not (Test-Path -LiteralPath $goBin) -and ${env:ProgramFiles(x86)}) {
    $goBin = Join-Path ${env:ProgramFiles(x86)} 'Go\bin'
  }
  Add-LLGoProcessPath @($goBin)
  if (-not (Test-LLGoGoVersion)) {
    throw "Go $script:LLGoGoVersion was installed but is not usable"
  }
  return @($goBin)
}

function Get-LLGoVisualStudioComponents {
  param([Parameter(Mandatory = $true)][string]$Architecture)

  $components = @('Microsoft.VisualStudio.Component.VC.Tools.x86.x64')
  if ($Architecture -eq 'arm64') {
    $components += 'Microsoft.VisualStudio.Component.VC.Tools.ARM64'
  }
  return $components
}

function Find-LLGoVisualStudio {
  param([Parameter(Mandatory = $true)][string]$Architecture)

  $vswhere = Join-Path ${env:ProgramFiles(x86)} 'Microsoft Visual Studio\Installer\vswhere.exe'
  if (-not (Test-Path -LiteralPath $vswhere)) { return '' }
  $arguments = @('-latest', '-products', '*', '-version', '[17.0,19.0)')
  foreach ($component in (Get-LLGoVisualStudioComponents $Architecture)) {
    $arguments += @('-requires', $component)
  }
  $arguments += @('-property', 'installationPath')
  return (& $vswhere @arguments).Trim()
}

function Install-LLGoVisualStudio {
  param([Parameter(Mandatory = $true)][string]$Architecture)

  if (Find-LLGoVisualStudio $Architecture) { return }

  $arguments = @('--wait', '--passive', '--norestart')
  foreach ($component in (Get-LLGoVisualStudioComponents $Architecture)) {
    $arguments += @('--add', $component)
  }
  $arguments += '--includeRecommended'
  Install-LLGoWinGetPackage `
    -Identifier 'Microsoft.VisualStudio.2022.BuildTools' `
    -Override ($arguments -join ' ')
  if (-not (Find-LLGoVisualStudio $Architecture)) {
    throw 'Visual Studio 2022 C++ Build Tools were installed but are not discoverable'
  }
}

function Install-LLGoLLVM {
  $requestedVersion = if ($env:LLGO_LLVM_VERSION) {
    $env:LLGO_LLVM_VERSION.Trim()
  } else {
    $script:LLGoLLVMDefaultVersion
  }
  $explicitOverride = [bool]($env:LLGO_LLVM_VERSION -and $env:LLGO_LLVM_VERSION.Trim())

  $candidates = [Collections.Generic.List[string]]::new()
  $defaultBin = Join-Path $env:ProgramFiles 'LLVM\bin'
  $candidates.Add($defaultBin)
  $existingClang = Get-Command clang.exe -ErrorAction SilentlyContinue
  if ($existingClang) {
    $candidates.Add((Split-Path -Parent $existingClang.Source))
  }
  foreach ($binDir in ($candidates | Select-Object -Unique)) {
    $clang = Join-Path $binDir 'clang.exe'
    $lld = Join-Path $binDir 'lld-link.exe'
    if ((Test-Path -LiteralPath $clang) -and (Test-Path -LiteralPath $lld)) {
      $versionLine = Get-LLGoClangVersionLine $clang
      $major = Get-LLGoClangMajorVersion $clang
      if ($major -ge $script:LLGoLLVMMinMajor) {
        if (-not $explicitOverride -or
            $versionLine -match "clang version $([regex]::Escape($requestedVersion))(?:\s|$)") {
          Write-Host "Using existing LLVM at ${binDir}: $versionLine"
          return $binDir
        }
      }
    }
  }

  try {
    Install-LLGoWinGetPackage -Identifier 'LLVM.LLVM' -Version $requestedVersion
  } catch {
    if ($explicitOverride) { throw }
    Write-Warning "Pinned LLVM.LLVM $requestedVersion unavailable via WinGet; falling back to latest LLVM.LLVM"
    Install-LLGoWinGetPackage -Identifier 'LLVM.LLVM'
  }

  $clang = Join-Path $defaultBin 'clang.exe'
  $lld = Join-Path $defaultBin 'lld-link.exe'
  if (-not (Test-Path -LiteralPath $clang) -or -not (Test-Path -LiteralPath $lld)) {
    throw "LLVM was installed but clang.exe or lld-link.exe is missing in $defaultBin"
  }
  $versionLine = Get-LLGoClangVersionLine $clang
  $major = Get-LLGoClangMajorVersion $clang
  if ($major -lt $script:LLGoLLVMMinMajor) {
    throw "LLVM >= $script:LLGoLLVMMinMajor is required, found major version $major ($versionLine) at $clang"
  }
  Write-Host "Installed LLVM at ${defaultBin}: $versionLine"
  return $defaultBin
}

function Install-LLGoMSVCDependencies {
  param(
    [Parameter(Mandatory = $true)][string]$Root,
    [Parameter(Mandatory = $true)][string]$Version,
    [Parameter(Mandatory = $true)][string]$Architecture
  )

  $goPaths = @(Install-LLGoGo)
  Install-LLGoVisualStudio $Architecture
  $llvmBin = Install-LLGoLLVM

  $paths = @($llvmBin) + $goPaths
  Add-LLGoProcessPath $paths
  if (-not (Get-Command pkg-config -ErrorAction SilentlyContinue)) {
    Write-Host 'Note: MSVC dependency setup omits vcpkg/pkg-config by default; install pkgconf/vcpkg separately if you use #cgo pkg-config: directives (see WINDOWS.md).'
  }
  return $paths
}

function Find-LLGoMSYS2 {
  if ($env:LLGO_MSYS2_ROOT -and
      (Test-Path -LiteralPath (Join-Path $env:LLGO_MSYS2_ROOT 'usr\bin\bash.exe'))) {
    return $env:LLGO_MSYS2_ROOT
  }
  $candidate = Join-Path $env:SystemDrive 'msys64'
  if (Test-Path -LiteralPath (Join-Path $candidate 'usr\bin\bash.exe')) {
    return $candidate
  }
  return ''
}

function Install-LLGoMSYS2 {
  $root = Find-LLGoMSYS2
  if ($root) { return $root }

  Install-LLGoWinGetPackage -Identifier 'MSYS2.MSYS2'
  $root = Find-LLGoMSYS2
  if (-not $root) { throw 'MSYS2 was installed but is not available at C:\msys64' }
  return $root
}

function Install-LLGoMinGWDependencies {
  param(
    [Parameter(Mandatory = $true)][string]$Root,
    [Parameter(Mandatory = $true)][string]$Architecture
  )

  $goPaths = @(Install-LLGoGo)
  $msysRoot = Install-LLGoMSYS2
  $bash = Join-Path $msysRoot 'usr\bin\bash.exe'
  $mingwSubdirectory = if ($Architecture -eq 'arm64') { 'clangarm64' } else { 'clang64' }
  $env:LLGO_INSTALL_MINGW_ARCH = $Architecture
  $env:MSYSTEM = if ($Architecture -eq 'arm64') { 'CLANGARM64' } else { 'CLANG64' }
  $env:CHERE_INVOKING = '1'
  $env:MSYS2_PATH_TYPE = 'inherit'

  $setup = @'
set -euo pipefail

pacman_retry() {
  local attempt
  for attempt in 1 2 3; do
    if pacman "$@"; then return; fi
    if [[ "$attempt" == 3 ]]; then return 1; fi
    sleep $((attempt * 5))
  done
}

case "$LLGO_INSTALL_MINGW_ARCH" in
  arm64) prefix=mingw-w64-clang-aarch64 ;;
  amd64) prefix=mingw-w64-clang-x86_64 ;;
  *)
    echo "unsupported MinGW host architecture: $LLGO_INSTALL_MINGW_ARCH" >&2
    exit 1
    ;;
esac

pacman_retry -Sy --noconfirm
pacman_retry -S --needed --noconfirm "$prefix-clang" "$prefix-lld" "$prefix-pkgconf"
'@
  & $bash -lc $setup | Out-Host
  if ($LASTEXITCODE -ne 0) { throw 'Installing MSYS2 MinGW dependencies failed' }

  $mingwRoot = Join-Path $msysRoot $mingwSubdirectory
  $mingwBin = Join-Path $mingwRoot 'bin'
  $clang = Join-Path $mingwBin 'clang.exe'
  $pkgconf = Join-Path $mingwBin 'pkgconf.exe'
  if (-not (Test-Path -LiteralPath $clang) -or -not (Test-Path -LiteralPath $pkgconf)) {
    throw "The MSYS2 $mingwSubdirectory profile is missing clang.exe or pkgconf.exe"
  }
  $versionLine = Get-LLGoClangVersionLine $clang
  $major = Get-LLGoClangMajorVersion $clang
  if ($major -lt $script:LLGoLLVMMinMajor) {
    throw "LLVM >= $script:LLGoLLVMMinMajor is required, found major version $major ($versionLine) at $clang"
  }
  Write-Host "Resolved MSYS2 MinGW LLVM at ${mingwBin}: $versionLine"

  $profileTools = Join-Path $Root "profiles\windows-$Architecture-mingw\bin"
  New-Item -ItemType Directory -Force $profileTools | Out-Null
  $pkgConfig = Join-Path $profileTools 'pkg-config.cmd'
  @"
@echo off
"$pkgconf" --define-prefix "--with-path=$mingwRoot\lib\pkgconfig" %*
"@ | Set-Content -Encoding ascii -LiteralPath $pkgConfig

  $paths = @($profileTools, $mingwBin) + $goPaths
  Add-LLGoProcessPath $paths
  return $paths
}

function Install-LLGoWindowsDependencies {
  param(
    [Parameter(Mandatory = $true)][string]$Root,
    [Parameter(Mandatory = $true)][string]$Version,
    [Parameter(Mandatory = $true)][string]$Architecture,
    [Parameter(Mandatory = $true)][string]$ABI
  )

  $stateRoot = Join-Path $Root "dependencies\$Version\windows-$Architecture-$ABI"
  $marker = Join-Path $stateRoot 'installer-v3-paths.txt'
  if ((Test-Path -LiteralPath $marker) -and (Test-LLGoGoVersion)) {
    $savedPaths = @(Get-Content -LiteralPath $marker | Where-Object { $_ })
    $validPaths = @($savedPaths | Where-Object { Test-Path -LiteralPath $_ })
    if ($savedPaths.Count -gt 0 -and $validPaths.Count -eq $savedPaths.Count) {
      Add-LLGoProcessPath $validPaths
      return $validPaths
    }
  }

  $paths = if ($ABI -eq 'mingw') {
    @(Install-LLGoMinGWDependencies -Root $Root -Architecture $Architecture)
  } else {
    @(Install-LLGoMSVCDependencies `
      -Root $Root `
      -Version $Version `
      -Architecture $Architecture)
  }
  New-Item -ItemType Directory -Force $stateRoot | Out-Null
  $paths | Set-Content -Encoding utf8 -LiteralPath $marker
  return $paths
}

function Set-LLGoJunction {
  param(
    [Parameter(Mandatory = $true)][string]$Path,
    [Parameter(Mandatory = $true)][string]$Target
  )

  $item = Get-Item -Force -LiteralPath $Path -ErrorAction SilentlyContinue
  if ($item) {
    if (-not ($item.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
      throw "$Path exists and is not a junction"
    }
    Remove-Item -Force -LiteralPath $Path
  }
  New-Item -ItemType Junction -Path $Path -Target $Target | Out-Null
}

function Resolve-LLGoReleaseAsset {
  param([string]$Version, [string]$Architecture, [string]$ABI, [string[]]$Checksums)

  # New releases have one archive per host architecture. Keep pinned historical
  # versions installable; LLGO_ABI selects dependencies and the legacy fallback.
  foreach ($platform in @("windows-$Architecture", "windows-$Architecture-$ABI")) {
    $asset = "llgo$Version.$platform.zip"
    $checksumRows = @($Checksums | Where-Object { $_ -match "^[0-9a-f]{64}  $([regex]::Escape($asset))$" })
    if ($checksumRows.Count -gt 1) { throw "Duplicate checksum for $asset" }
    if ($checksumRows.Count -eq 1) {
      return [PSCustomObject]@{ Platform = $platform; Asset = $asset; SHA256 = ($checksumRows[0] -split '\s+')[0] }
    }
  }
  throw "No checksummed Windows release for windows/$Architecture"
}

function Install-LLGoRelease {
  param(
    [Parameter(Mandatory = $true)][string]$Root,
    [Parameter(Mandatory = $true)][string]$Version,
    [Parameter(Mandatory = $true)][string]$Architecture,
    [Parameter(Mandatory = $true)][string]$ABI,
    [string]$LocalArchive
  )

  $platform = "windows-$Architecture"
  $legacyPlatform = "$platform-$ABI"
  if (-not (Test-Path -LiteralPath (Join-Path $Root "versions\$Version\$platform\bin\llgo.exe")) -and
      (Test-Path -LiteralPath (Join-Path $Root "versions\$Version\$legacyPlatform\bin\llgo.exe"))) {
    $platform = $legacyPlatform
  }
  $asset = "llgo$Version.$platform.zip"
  $versionRoot = Join-Path $Root "versions\$Version\$platform"
  $executable = Join-Path $versionRoot 'bin\llgo.exe'
  if (-not (Test-Path -LiteralPath $executable)) {
    $temporary = Join-Path ([IO.Path]::GetTempPath()) "llgo-install-$([Guid]::NewGuid())"
    New-Item -ItemType Directory -Force $temporary | Out-Null
    try {
      $archive = Join-Path $temporary $asset
      if ($LocalArchive) {
        if (-not (Test-Path -LiteralPath $LocalArchive)) {
          throw "Local archive not found: $LocalArchive"
        }
        Copy-Item -LiteralPath $LocalArchive -Destination $archive
      } else {
        $base = "https://github.com/$script:LLGoRepository/releases/download/v$Version"
        $checksums = Join-Path $temporary 'checksums.txt'
        Invoke-LLGoDownload `
          -Uri "$base/llgo$Version.checksums.txt" `
          -OutFile $checksums
        $selected = Resolve-LLGoReleaseAsset -Version $Version -Architecture $Architecture -ABI $ABI `
          -Checksums @(Get-Content -LiteralPath $checksums)
        $platform = $selected.Platform
        $asset = $selected.Asset
        $versionRoot = Join-Path $Root "versions\$Version\$platform"
        $executable = Join-Path $versionRoot 'bin\llgo.exe'
        $archive = Join-Path $temporary $asset
        Invoke-LLGoDownload -Uri "$base/$asset" -OutFile $archive
        $expected = $selected.SHA256
        $actual = (Get-FileHash -Algorithm SHA256 -LiteralPath $archive).Hash.ToLowerInvariant()
        if ($actual -ne $expected) { throw "SHA-256 mismatch for $asset" }
      }

      $extracted = Join-Path $temporary 'extracted'
      Expand-Archive -LiteralPath $archive -DestinationPath $extracted
      if (-not (Test-Path -LiteralPath (Join-Path $extracted 'bin\llgo.exe'))) {
        throw "$asset does not contain bin\llgo.exe"
      }
      $hasTargets = Test-Path -LiteralPath (Join-Path $extracted 'targets\wasi.json')
      $hasLegacyRuntime = Test-Path -LiteralPath (Join-Path $extracted 'runtime\go.mod')
      if (-not $hasTargets -and -not $hasLegacyRuntime) {
        throw "$asset does not contain targets\wasi.json or runtime\go.mod"
      }
      New-Item -ItemType Directory -Force (Split-Path $versionRoot) | Out-Null
      Move-Item -LiteralPath $extracted -Destination $versionRoot
    } finally {
      if (Test-Path -LiteralPath $temporary) {
        Remove-Item -Recurse -Force -LiteralPath $temporary
      }
    }
  }

  New-Item -ItemType Directory -Force $Root | Out-Null
  $current = Join-Path $Root 'current'
  Set-LLGoJunction -Path $current -Target $versionRoot

  # Go's executable-path resolution can fail when bin is a junction.
  $bin = Join-Path $Root 'bin'
  $binItem = Get-Item -Force -LiteralPath $bin -ErrorAction SilentlyContinue
  if ($binItem -and ($binItem.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
    Remove-Item -Force -LiteralPath $bin
  }
  New-Item -ItemType Directory -Force $bin | Out-Null
  $releaseBin = Join-Path $versionRoot 'bin'
  foreach ($file in Get-ChildItem -File -Force -LiteralPath $bin) {
    if (-not (Test-Path -LiteralPath (Join-Path $releaseBin $file.Name) -PathType Leaf)) {
      Remove-Item -Force -LiteralPath $file.FullName
    }
  }
  foreach ($file in Get-ChildItem -File -Force -LiteralPath $releaseBin) {
    $path = Join-Path $bin $file.Name
    if (Test-Path -LiteralPath $path) { Remove-Item -Force -LiteralPath $path }
    New-Item -ItemType HardLink -Path $path -Target $file.FullName | Out-Null
  }
  foreach ($directory in @('runtime', 'targets', 'crosscompile')) {
    $target = Join-Path $current $directory
    $linkPath = Join-Path $Root $directory
    if (Test-Path -LiteralPath $target -PathType Container) {
      Set-LLGoJunction -Path $linkPath -Target $target
    } else {
      $existing = Get-Item -Force -LiteralPath $linkPath -ErrorAction SilentlyContinue
      if ($existing -and ($existing.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        Remove-Item -Force -LiteralPath $linkPath
      }
    }
  }
  return $executable
}

function Install-LLGo {
  if (-not $IsWindows -and $env:OS -ne 'Windows_NT') {
    throw 'install.ps1 supports Windows only; use install.sh on macOS or Linux'
  }

  $architecture = Resolve-LLGoInstallArchitecture
  $abi = Resolve-LLGoWindowsABI -Architecture $architecture
  $version = if ($env:LLGO_VERSION) {
    ConvertTo-LLGoVersion $env:LLGO_VERSION
  } elseif ($env:LLGO_ARCHIVE_PATH -and
      ([IO.Path]::GetFileName($env:LLGO_ARCHIVE_PATH) -match "^llgo(.+)\.windows-$([regex]::Escape($architecture))(?:-(?:msvc|mingw))?\.zip$")) {
    ConvertTo-LLGoVersion $Matches[1]
  } else {
    Get-LLGoLatestVersion
  }
  $root = if ($env:LLGO_INSTALL_ROOT) {
    [IO.Path]::GetFullPath($env:LLGO_INSTALL_ROOT)
  } else {
    Join-Path $HOME '.llgo'
  }
  if (-not $root -or $root -eq [IO.Path]::GetPathRoot($root)) {
    throw "Unsafe installation root: $root"
  }

  $installDependencies = if ($env:LLGO_INSTALL_DEPS) {
    $env:LLGO_INSTALL_DEPS
  } elseif ($architecture -eq '386') {
    '0' # The maintained native x86 SDK/dependency environment is supplied separately.
  } else {
    '1'
  }
  $updatePath = if ($env:LLGO_UPDATE_PATH) { $env:LLGO_UPDATE_PATH } else { '1' }
  if ($installDependencies -notin @('0', '1')) {
    throw 'LLGO_INSTALL_DEPS must be 0 or 1'
  }
  if ($updatePath -notin @('0', '1')) {
    throw 'LLGO_UPDATE_PATH must be 0 or 1'
  }

  if ($installDependencies -eq '1' -and $architecture -eq '386') {
    throw 'Automatic x86 development dependency installation is unavailable; configure a native i686 toolchain and use LLGO_INSTALL_DEPS=0'
  }
  New-Item -ItemType Directory -Force $root | Out-Null
  $dependencyPaths = @()
  if ($installDependencies -eq '1') {
    $dependencyPaths = @(Install-LLGoWindowsDependencies `
      -Root $root `
      -Version $version `
      -Architecture $architecture `
      -ABI $abi)
  }

  $null = Install-LLGoRelease `
    -Root $root `
    -Version $version `
    -Architecture $architecture `
    -ABI $abi `
    -LocalArchive $env:LLGO_ARCHIVE_PATH
  $bin = Join-Path $root 'bin'
  Add-LLGoProcessPath (@($bin) + $dependencyPaths)
  if ($updatePath -eq '1') {
    Add-LLGoUserPath (@($bin) + $dependencyPaths)
  }
  if ($env:GITHUB_PATH) {
    (@($bin) + $dependencyPaths) | Add-Content -Encoding utf8 $env:GITHUB_PATH
  }

  & (Join-Path $bin 'llgo.exe') version
  if ($LASTEXITCODE -ne 0) { throw 'The installed llgo.exe did not start' }
  Write-Host "Installed LLGo $version for windows/$architecture ($abi) in $root\current"
  Write-Host "Stable command: $bin\llgo.exe"
  if ($updatePath -eq '1') {
    Write-Host 'Open a new terminal to use the updated user PATH.'
  }
}

if ($env:LLGO_INSTALLER_LIBRARY_ONLY -ne '1') {
  $previousErrorActionPreference = $ErrorActionPreference
  try {
    $ErrorActionPreference = 'Stop'
    Install-LLGo
  } finally {
    $ErrorActionPreference = $previousErrorActionPreference
  }
}
