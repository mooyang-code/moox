<#
.SYNOPSIS
Windows PowerShell 多平台自举脚本：定位（并在需要时按需下载）moox-cli-windows-amd64.exe，设置 $env:MOOX_CLI 与 $env:BIN。

.DESCRIPTION
用法（在 PowerShell 中 dot-source）：
  . "<SKILL_DIR>\find_bin.ps1"
  & $env:MOOX_CLI --help

说明：Windows 原生环境仅支持只读命令；安装、部署与 SSH 运维请在 WSL（Linux）中使用 find_bin.sh。
#>

$ErrorActionPreference = "Stop"

$SkillDir = Split-Path -Parent $MyInvocation.MyCommand.Path
if (-not (Test-Path (Join-Path $SkillDir "find_bin.ps1"))) {
    throw "无法解析 Skill 目录：$SkillDir"
}

$arch = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
if ($arch -ne "AMD64") {
    throw "不支持的 Windows 架构：$arch（当前仅提供 windows-amd64；安装与部署请使用 WSL Linux）"
}

$Platform = "windows-amd64"
$BinName = "moox-cli-windows-amd64.exe"
$GenericName = "moox-cli.exe"

Write-Warning "检测到 Windows 原生 PowerShell（$Platform）：仅支持只读命令；安装/部署/SSH 运维请在 WSL（Linux）环境下使用 find_bin.sh。"

function Get-MooxVersion {
    if ($env:MOOX_CLI_VERSION) { return $env:MOOX_CLI_VERSION.Trim() }
    if (Test-Path ".\moox-bundle.json") {
        try {
            $bundle = Get-Content ".\moox-bundle.json" -Raw | ConvertFrom-Json
            if ($bundle.release) { return $bundle.release.Trim() }
        } catch {}
    }
    $verFile = Join-Path $SkillDir "VERSION"
    if (Test-Path $verFile) {
        return (Get-Content $verFile -TotalCount 1).Trim()
    }
    return ""
}

$Version = Get-MooxVersion
$CacheRoot = Join-Path ([Environment]::GetFolderPath("LocalApplicationData")) "moox\cli"
$CacheBin = if ($Version) { Join-Path (Join-Path $CacheRoot $Version) $BinName } else { "" }

$Found = ""
if ($env:MOOX_CLI_BIN) {
    if (-not (Test-Path $env:MOOX_CLI_BIN)) {
        throw "MOOX_CLI_BIN 指定的文件不存在：$($env:MOOX_CLI_BIN)"
    }
    $Found = (Resolve-Path $env:MOOX_CLI_BIN).Path
}

if (-not $Found) {
    $candidates = @(
        (Join-Path ".\bin" $BinName),
        (Join-Path (Join-Path $SkillDir "bin") $BinName),
        (Join-Path $SkillDir $BinName),
        $CacheBin,
        (Join-Path ".\bin" $GenericName),
        (Join-Path (Join-Path $SkillDir "bin") $GenericName),
        (Join-Path $SkillDir $GenericName)
    ) | Where-Object { $_ -and (Test-Path $_) }

    if ($candidates.Count -gt 0) {
        $Found = (Resolve-Path $candidates[0]).Path
    } else {
        $cmd = Get-Command $GenericName -ErrorAction SilentlyContinue
        if ($cmd) { $Found = $cmd.Source }
    }
}

if (-not $Found) {
    if ($env:MOOX_CLI_NO_DOWNLOAD -eq "1") {
        throw "未找到适用于 $Platform 的 moox-cli（已设置 MOOX_CLI_NO_DOWNLOAD=1）"
    }
    if (-not $Version) {
        throw "无法自动下载：未找到版本号（缺少 moox-bundle.json、VERSION 或 MOOX_CLI_VERSION）"
    }

    $archiveName = "moox-cli_${Version}_windows_amd64.zip"
    $githubBase = "https://github.com/mooyang-code/moox/releases/download/$Version"
    $cnbBase = "https://cnb.cool/mooyang-code/moox/-/releases/download/$Version"
    if ($env:MOOX_CLI_DOWNLOAD_BASE_URL) {
        $bases = @($env:MOOX_CLI_DOWNLOAD_BASE_URL.TrimEnd("/"))
    } elseif ($env:MOOX_CLI_DOWNLOAD_SOURCE -eq "cnb") {
        $bases = @($cnbBase, $githubBase)
    } else {
        $bases = @($githubBase, $cnbBase)
    }

    $destDir = Join-Path $SkillDir "bin"
    try {
        New-Item -ItemType Directory -Force -Path $destDir | Out-Null
    } catch {
        $destDir = Join-Path $CacheRoot $Version
        New-Item -ItemType Directory -Force -Path $destDir | Out-Null
    }
    $destPath = Join-Path $destDir $BinName

    $tmpDir = Join-Path ([System.IO.Path]::GetTempPath()) ("moox-cli-dl-" + [System.Guid]::NewGuid().ToString("N"))
    New-Item -ItemType Directory -Force -Path $tmpDir | Out-Null
    try {
        $downloaded = $false
        $archiveFile = Join-Path $tmpDir $archiveName
        $sumsFile = Join-Path $tmpDir "SHA256SUMS"
        foreach ($base in $bases) {
            try {
                Invoke-WebRequest -UseBasicParsing -Uri "$base/$archiveName" -OutFile $archiveFile
                Invoke-WebRequest -UseBasicParsing -Uri "$base/SHA256SUMS" -OutFile $sumsFile
                $downloaded = $true
                break
            } catch {
                Write-Warning "从 $base 下载失败，尝试备用源..."
            }
        }
        if (-not $downloaded) {
            throw "下载 $archiveName 或 SHA256SUMS 失败"
        }

        $expected = ""
        foreach ($line in Get-Content $sumsFile) {
            if ($line -match '^\s*([0-9a-fA-F]{64})\s+\*?(.+?)\s*$' -and $Matches[2] -eq $archiveName) {
                $expected = $Matches[1].ToLowerInvariant()
                break
            }
        }
        if (-not $expected) {
            throw "SHA256SUMS 中未找到 $archiveName"
        }
        $actual = (Get-FileHash -Algorithm SHA256 -Path $archiveFile).Hash.ToLowerInvariant()
        if ($actual -ne $expected) {
            throw "$archiveName SHA-256 校验失败（期望 $expected，实际 $actual）"
        }

        $extractDir = Join-Path $tmpDir "extract"
        Expand-Archive -Path $archiveFile -DestinationPath $extractDir -Force
        $extracted = Join-Path $extractDir $GenericName
        if (-not (Test-Path $extracted)) {
            throw "压缩包 $archiveName 内未找到 $GenericName"
        }
        Move-Item -Force -Path $extracted -Destination $destPath
        $Found = (Resolve-Path $destPath).Path
    } finally {
        Remove-Item -Recurse -Force -ErrorAction SilentlyContinue $tmpDir
    }
}

$env:MOOX_CLI = $Found
$env:BIN = $Found
$env:MOOX_SKILL_DIR = $SkillDir
$env:SKILL_DIR = $SkillDir
$env:MOOX_PLATFORM = $Platform
$env:MOOX_OS = "windows"
$env:MOOX_ARCH = "amd64"
