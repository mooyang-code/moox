<#
.SYNOPSIS
Windows PowerShell 多平台自举脚本：定位（并在需要时按需下载）moox-cli-windows-amd64.exe，设置 $env:MOOX_CLI 与 $env:BIN。

.DESCRIPTION
用法（在 PowerShell 5.1 / PowerShell 7 中 dot-source）：
  . "<SKILL_DIR>\find_bin.ps1"
  & $env:MOOX_CLI --help

说明：
- 内部逻辑运行在独立子脚本块作用域中，仅设置进程环境变量（$env:MOOX_CLI / $env:BIN / $env:MOOX_SKILL_DIR / $env:SKILL_DIR / $env:MOOX_PLATFORM / $env:MOOX_OS / $env:MOOX_ARCH），不污染调用方会话的 $ErrorActionPreference、$ProgressPreference、函数或局部变量。
#>

& {
    param([string]$ScriptPath)

    $ErrorActionPreference = "Stop"
    $ProgressPreference = "SilentlyContinue"

    # 先清空上一次残留的导出环境变量，防止失败后误用旧值
    foreach ($name in @("MOOX_CLI", "BIN", "MOOX_SKILL_DIR", "SKILL_DIR", "MOOX_PLATFORM", "MOOX_OS", "MOOX_ARCH")) {
        # 不用 Remove-Item Env:，部分 Agent 客户端会把它当删除命令拦下
        [System.Environment]::SetEnvironmentVariable($name, [NullString]::Value)
    }

    $SkillDir = if ($ScriptPath) { Split-Path -Parent $ScriptPath } else { "" }
    if (-not $SkillDir -or -not (Test-Path -LiteralPath (Join-Path $SkillDir "find_bin.ps1") -PathType Leaf)) {
        throw "无法解析 Skill 目录：$SkillDir"
    }
    $SkillDir = (Resolve-Path -LiteralPath $SkillDir).ProviderPath

    $arch = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
    if ($arch -ne "AMD64") {
        throw "不支持的 Windows 架构：$arch（当前仅提供 windows-amd64）"
    }

    $Platform = "windows-amd64"
    $BinName = "moox-cli-windows-amd64.exe"
    $GenericName = "moox-cli.exe"

    # 兼容 Windows PowerShell 5.1 默认未启用 TLS 1.2 的环境
    try {
        [System.Net.ServicePointManager]::SecurityProtocol = [System.Net.ServicePointManager]::SecurityProtocol -bor [System.Net.SecurityProtocolType]::Tls12
    } catch {}

    function Get-MooxCwdPath {
        try {
            $loc = Get-Location -ErrorAction Stop
            if ($null -ne $loc -and $loc.Provider.Name -eq "FileSystem" -and -not [string]::IsNullOrWhiteSpace($loc.ProviderPath)) {
                return $loc.ProviderPath
            }
        } catch {}
        return ""
    }

    function Test-MooxSemver([string]$Ver) {
        return (-not [string]::IsNullOrWhiteSpace($Ver)) -and ($Ver -match '^v[0-9]+\.[0-9]+\.[0-9]+$')
    }

    function Get-MooxVersion {
        if (-not [string]::IsNullOrWhiteSpace($env:MOOX_CLI_VERSION)) {
            $v = $env:MOOX_CLI_VERSION.Trim()
            if (-not (Test-MooxSemver $v)) {
                throw "MOOX_CLI_VERSION 格式无效（要求 vX.Y.Z）：$v"
            }
            return $v
        }
        $cwdPath = Get-MooxCwdPath
        if ($cwdPath) {
            $bundleFile = Join-Path $cwdPath "moox-bundle.json"
            if (Test-Path -LiteralPath $bundleFile -PathType Leaf) {
                try {
                    $bundle = Get-Content -LiteralPath $bundleFile -Raw -Encoding UTF8 | ConvertFrom-Json
                    if ($null -ne $bundle -and $bundle.PSObject.Properties["release"] -and -not [string]::IsNullOrWhiteSpace([string]$bundle.release)) {
                        $v = ([string]$bundle.release).Trim()
                        if (Test-MooxSemver $v) { return $v }
                    }
                } catch {}
            }
        }
        $verFile = Join-Path $SkillDir "VERSION"
        if (Test-Path -LiteralPath $verFile -PathType Leaf) {
            $firstLine = Get-Content -LiteralPath $verFile -TotalCount 1 -Encoding UTF8
            if ($null -ne $firstLine -and -not [string]::IsNullOrWhiteSpace([string]$firstLine)) {
                $v = ([string]$firstLine).Trim()
                if (-not (Test-MooxSemver $v)) {
                    throw "$verFile 格式无效（要求 vX.Y.Z）：$v"
                }
                return $v
            }
        }
        return ""
    }

    function Test-MooxPeAmd64([string]$FilePath) {
        if (-not (Test-Path -LiteralPath $FilePath -PathType Leaf)) { return $false }
        $item = Get-Item -LiteralPath $FilePath -ErrorAction SilentlyContinue
        if ($null -eq $item -or $item.Length -lt 2) { return $false }
        # 注意：PowerShell 的 Set-Location 只改 $PWD 不改 .NET [Environment]::CurrentDirectory，必须传 $item.FullName 绝对路径
        $fs = [System.IO.File]::Open($item.FullName, [System.IO.FileMode]::Open, [System.IO.FileAccess]::Read, [System.IO.FileShare]::ReadWrite)
        try {
            $hdr = New-Object byte[] 64
            $read = $fs.Read($hdr, 0, 64)
            # 允许 #! 测试桩
            if ($read -ge 2 -and $hdr[0] -eq 0x23 -and $hdr[1] -eq 0x21) { return $true }
            if ($read -lt 64 -or $hdr[0] -ne 0x4D -or $hdr[1] -ne 0x5A) { return $false }
            $peOffset = [System.BitConverter]::ToInt32($hdr, 0x3C)
            if ($peOffset -lt 0x40 -or ($peOffset + 6) -gt $fs.Length) {
                return $false
            }
            $fs.Seek($peOffset, [System.IO.SeekOrigin]::Begin) | Out-Null
            $pe = New-Object byte[] 6
            if ($fs.Read($pe, 0, 6) -lt 6) { return $false }
            if ($pe[0] -ne 0x50 -or $pe[1] -ne 0x45 -or $pe[2] -ne 0x00 -or $pe[3] -ne 0x00) { return $false }
            $machine = [System.BitConverter]::ToUInt16($pe, 4)
            return ($machine -eq 0x8664)
        } finally {
            $fs.Dispose()
        }
    }

    function Test-MooxVersionMatch([string]$FilePath, [string]$TargetVersion) {
        if ([string]::IsNullOrWhiteSpace($TargetVersion)) { return $true }
        $sidecar = "$FilePath.version"
        if (Test-Path -LiteralPath $sidecar -PathType Leaf) {
            $rec = Get-Content -LiteralPath $sidecar -TotalCount 1 -Encoding UTF8
            if ($null -ne $rec -and -not [string]::IsNullOrWhiteSpace([string]$rec)) {
                $recVer = ([string]$rec).Trim()
                if ($recVer -ne $TargetVersion) {
                    Write-Warning "跳过旧版本二进制 $FilePath（当前 $recVer，目标 $TargetVersion）"
                    return $false
                }
                return $true
            }
        }
        if ([System.Environment]::OSVersion.Platform -eq [System.PlatformID]::Win32NT) {
            try {
                $out = & $FilePath --version 2>$null | Select-Object -First 1
                if ($null -ne $out) {
                    $outStr = [string]$out
                    if ($outStr -match '(v[0-9]+\.[0-9]+\.[0-9]+)') {
                        if ($Matches[1] -ne $TargetVersion) {
                            Write-Warning "跳过版本不匹配的二进制 $FilePath（当前 $($Matches[1])，目标 $TargetVersion）"
                            return $false
                        }
                    } else {
                        $cwdForBundle = Get-MooxCwdPath
                        if ($cwdForBundle -and (Test-Path -LiteralPath (Join-Path $cwdForBundle "moox-bundle.json") -PathType Leaf) -and ($env:MOOX_CLI_NO_DOWNLOAD -ne "1") -and ($outStr -like "*moox CLI dev*")) {
                            Write-Warning "产物包目录检测到本地 dev 版 $FilePath，跳过以匹配发布版 $TargetVersion"
                            return $false
                        }
                    }
                }
            } catch {}
        }
        return $true
    }

    function Test-MooxDirectoryWritable([string]$DirPath) {
        try {
            New-Item -ItemType Directory -Force -Path $DirPath -ErrorAction Stop | Out-Null
            $probe = Join-Path $DirPath (".moox-write-test-" + [System.Guid]::NewGuid().ToString("N"))
            [System.IO.File]::WriteAllBytes($probe, [byte[]]@())
            try { Remove-Item -LiteralPath $probe -Force -ErrorAction SilentlyContinue } catch {}
            return $true
        } catch {
            return $false
        }
    }

    function Get-MooxUpdateFile([string]$Url, [string]$OutFile, [int]$Seconds) {
        if ($Url.StartsWith("file://", [System.StringComparison]::OrdinalIgnoreCase)) {
            Copy-Item -LiteralPath ([System.Uri]$Url).LocalPath -Destination $OutFile -Force -ErrorAction Stop
        } else {
            Invoke-WebRequest -UseBasicParsing -TimeoutSec $Seconds -Uri $Url -OutFile $OutFile
        }
    }

    # 独立安装的 Skill 自动更新（只对带 RELEASE_PACKAGE 标记的发布包生效）；远端最新版本号缓存 3 小时，失败不影响本次加载
    function Update-MooxSkill {
        if (-not (Test-Path -LiteralPath (Join-Path $SkillDir "RELEASE_PACKAGE") -PathType Leaf)) { return }
        if ($env:MOOX_SKILL_AUTO_UPDATE -eq "0" -or $env:MOOX_CLI_NO_DOWNLOAD -eq "1") { return }
        if ($env:MOOX_CLI_VERSION -or $env:MOOX_CLI_BIN) { return }
        $cwdPath = Get-MooxCwdPath
        if ($cwdPath -and (Test-Path -LiteralPath (Join-Path $cwdPath "moox-bundle.json") -PathType Leaf)) { return }
        if ($env:MOOX_CLI_DOWNLOAD_BASE_URL -and -not $env:MOOX_SKILL_UPDATE_BASE_URL) { return }

        $old = ""
        $new = ""
        $tmp = ""
        try {
            $old = ([string](Get-Content -LiteralPath (Join-Path $SkillDir "VERSION") -TotalCount 1 -Encoding UTF8)).Trim()
            if (-not (Test-MooxSemver $old)) { return }
            $binDir = Join-Path $SkillDir "bin"
            if (-not (Test-MooxDirectoryWritable $binDir)) { return }
            $stamp = Join-Path $binDir ".latest-version"
            $now = [DateTimeOffset]::UtcNow.ToUnixTimeSeconds()
            $last = [int64]0
            if (Test-Path -LiteralPath $stamp -PathType Leaf) {
                [void][int64]::TryParse(([string](Get-Content -LiteralPath $stamp -TotalCount 1)).Trim(), [ref]$last)
            }
            if (($now - $last) -lt 10800) { return }
            Set-Content -LiteralPath $stamp -Value $now -Encoding ASCII

            $base = if ($env:MOOX_SKILL_UPDATE_BASE_URL) { $env:MOOX_SKILL_UPDATE_BASE_URL.TrimEnd("/") } else { "https://cnb.cool/mooyang-code/moox/-/releases" }
            $tmp = Join-Path $binDir (".update." + [System.Guid]::NewGuid().ToString("N"))
            New-Item -ItemType Directory -Force -Path $tmp | Out-Null
            $sums = Join-Path $tmp "SHA256SUMS"
            Get-MooxUpdateFile "$base/latest/download/SHA256SUMS" $sums 5
            $want = ""
            foreach ($line in Get-Content -LiteralPath $sums -Encoding UTF8) {
                if ($line -match '^\s*([0-9a-fA-F]{64})\s+\*?moox-skill_(v[0-9]+\.[0-9]+\.[0-9]+)\.zip\s*$') {
                    $want = $Matches[1].ToLowerInvariant()
                    $new = $Matches[2]
                    break
                }
            }
            if (-not $new) { return }
            Set-Content -LiteralPath $stamp -Value @($now, $new) -Encoding ASCII
            if ([version]$new.Substring(1) -le [version]$old.Substring(1)) { return }

            $zip = Join-Path $tmp "moox-skill_$new.zip"
            Get-MooxUpdateFile "$base/download/$new/moox-skill_$new.zip" $zip 60
            if ((Get-FileHash -Algorithm SHA256 -LiteralPath $zip).Hash.ToLowerInvariant() -ne $want) {
                throw "SHA-256 校验失败"
            }
            Expand-Archive -LiteralPath $zip -DestinationPath $tmp -Force
            $src = (Get-Item -LiteralPath (Join-Path $tmp "moox")).FullName
            $newVersionFile = Join-Path $src "VERSION"
            if (-not (Test-Path -LiteralPath (Join-Path $src "SKILL.md") -PathType Leaf) -or
                ([string](Get-Content -LiteralPath $newVersionFile -TotalCount 1 -Encoding UTF8)).Trim() -ne $new) {
                throw "更新包内容不完整"
            }
            foreach ($file in Get-ChildItem -LiteralPath $src -Recurse -File -Force) {
                $rel = $file.FullName.Substring($src.Length + 1)
                if ($rel -eq "VERSION") { continue }
                $dest = Join-Path $SkillDir $rel
                New-Item -ItemType Directory -Force -Path (Split-Path -Parent $dest) | Out-Null
                Copy-Item -LiteralPath $file.FullName -Destination $dest -Force -ErrorAction Stop
            }
            # VERSION 最后写：中途失败时下次会重试
            Copy-Item -LiteralPath $newVersionFile -Destination (Join-Path $SkillDir "VERSION") -Force -ErrorAction Stop
            Write-Warning "moox skill 已从 $old 自动更新到 $new。SKILL.md 和 references 可能有变化，请重新读取后再继续；服务器上部署的版本不会跟着升级，要升级时运行 setup install --keep（先不带 --yes 看预检）。"
        } catch {
            if ($new) { Write-Warning "moox skill 自动更新到 $new 失败，继续使用现有版本：$($_.Exception.Message)" }
        } finally {
            if ($tmp) {
                try { Remove-Item -Recurse -Force -ErrorAction SilentlyContinue -LiteralPath $tmp } catch {}
            }
        }
    }

    Update-MooxSkill
    $Version = Get-MooxVersion
    $localAppData = [Environment]::GetFolderPath("LocalApplicationData")
    if ([string]::IsNullOrWhiteSpace($localAppData)) {
        $localAppData = [System.IO.Path]::GetTempPath()
    }
    $CacheRoot = Join-Path (Join-Path $localAppData "moox") "cli"
    $CacheBin = if ($Version) { Join-Path (Join-Path $CacheRoot $Version) $BinName } else { "" }

    $Found = ""
    if (-not [string]::IsNullOrWhiteSpace($env:MOOX_CLI_BIN)) {
        if (-not (Test-Path -LiteralPath $env:MOOX_CLI_BIN -PathType Leaf)) {
            throw "MOOX_CLI_BIN 指定的文件不存在：$($env:MOOX_CLI_BIN)"
        }
        $binItem = Get-Item -LiteralPath $env:MOOX_CLI_BIN
        if ($binItem.Length -le 0) {
            throw "MOOX_CLI_BIN 指定的文件为空：$($env:MOOX_CLI_BIN)"
        }
        $Found = (Resolve-Path -LiteralPath $env:MOOX_CLI_BIN).ProviderPath
    }

    if (-not $Found) {
        $cwdPath = Get-MooxCwdPath
        $cwdBin = if ($cwdPath) { Join-Path $cwdPath "bin" } else { "" }
        $skillBin = Join-Path $SkillDir "bin"
        # 注意：必须用 @(...) 包裹整个 Where-Object 管道，防止单元素命中时自动解包为 [string] 导致 $candidates[0] 取首字符
        $candidates = @(
            @(
                $(if ($cwdBin) { Join-Path $cwdBin $BinName } else { "" }),
                (Join-Path $skillBin $BinName),
                (Join-Path $SkillDir $BinName),
                $CacheBin,
                $(if ($cwdBin) { Join-Path $cwdBin $GenericName } else { "" }),
                (Join-Path $skillBin $GenericName),
                (Join-Path $SkillDir $GenericName)
            ) | Where-Object {
                (-not [string]::IsNullOrWhiteSpace($_)) `
                -and (Test-Path -LiteralPath $_ -PathType Leaf) `
                -and (Test-MooxPeAmd64 $_) `
                -and (Test-MooxVersionMatch $_ $Version)
            }
        )

        if ($candidates.Length -gt 0) {
            $Found = (Resolve-Path -LiteralPath $candidates[0]).ProviderPath
        } else {
            $cmd = Get-Command $GenericName -CommandType Application -ErrorAction SilentlyContinue | Select-Object -First 1
            if ($null -ne $cmd -and $cmd.Source -and (Test-MooxPeAmd64 $cmd.Source) -and (Test-MooxVersionMatch $cmd.Source $Version)) {
                $Found = (Resolve-Path -LiteralPath $cmd.Source).ProviderPath
            }
        }
    }

    if (-not $Found) {
        if ($env:MOOX_CLI_NO_DOWNLOAD -eq "1") {
            throw "未找到适用于 $Platform 的 moox-cli（已设置 MOOX_CLI_NO_DOWNLOAD=1）"
        }
        if (-not $Version) {
            throw "无法自动下载：未找到有效版本号（缺少 moox-bundle.json、VERSION 或 MOOX_CLI_VERSION）"
        }

        $archiveName = "moox-cli_${Version}_windows_amd64.zip"
        $githubBase = "https://github.com/mooyang-code/moox/releases/download/$Version"
        $cnbBase = "https://cnb.cool/mooyang-code/moox/-/releases/download/$Version"
        if (-not [string]::IsNullOrWhiteSpace($env:MOOX_CLI_DOWNLOAD_BASE_URL)) {
            $bases = @($env:MOOX_CLI_DOWNLOAD_BASE_URL.TrimEnd("/"))
        } elseif ([string]::IsNullOrWhiteSpace($env:MOOX_CLI_DOWNLOAD_SOURCE) -or $env:MOOX_CLI_DOWNLOAD_SOURCE -eq "cnb") {
            $bases = @($cnbBase, $githubBase)
        } elseif ($env:MOOX_CLI_DOWNLOAD_SOURCE -eq "github") {
            $bases = @($githubBase, $cnbBase)
        } else {
            throw "MOOX_CLI_DOWNLOAD_SOURCE 取值无效（仅支持 cnb / github）：$($env:MOOX_CLI_DOWNLOAD_SOURCE)"
        }

        $destDir = Join-Path $SkillDir "bin"
        if (-not (Test-MooxDirectoryWritable $destDir)) {
            $destDir = Join-Path $CacheRoot $Version
            if (-not (Test-MooxDirectoryWritable $destDir)) {
                throw "无法创建可写缓存目录：$destDir"
            }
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
                    if ($base.StartsWith("file://", [System.StringComparison]::OrdinalIgnoreCase)) {
                        $localDir = ([System.Uri]$base).LocalPath
                        Copy-Item -LiteralPath (Join-Path $localDir $archiveName) -Destination $archiveFile -Force
                        Copy-Item -LiteralPath (Join-Path $localDir "SHA256SUMS") -Destination $sumsFile -Force
                    } else {
                        Invoke-WebRequest -UseBasicParsing -TimeoutSec 30 -Uri "$base/$archiveName" -OutFile $archiveFile
                        Invoke-WebRequest -UseBasicParsing -TimeoutSec 30 -Uri "$base/SHA256SUMS" -OutFile $sumsFile
                    }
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
            foreach ($line in Get-Content -LiteralPath $sumsFile -Encoding UTF8) {
                if ($line -match '^\s*([0-9a-fA-F]{64})\s+\*?(.+?)\s*$' -and $Matches[2] -eq $archiveName) {
                    $expected = $Matches[1].ToLowerInvariant()
                    break
                }
            }
            if (-not $expected) {
                throw "SHA256SUMS 中未找到 $archiveName"
            }
            $actual = (Get-FileHash -Algorithm SHA256 -LiteralPath $archiveFile).Hash.ToLowerInvariant()
            if ($actual -ne $expected) {
                throw "$archiveName SHA-256 校验失败（期望 $expected，实际 $actual）"
            }

            $extractDir = Join-Path $tmpDir "extract"
            Expand-Archive -LiteralPath $archiveFile -DestinationPath $extractDir -Force
            $extracted = Join-Path $extractDir $GenericName
            if (-not (Test-Path -LiteralPath $extracted -PathType Leaf) -or -not (Test-MooxPeAmd64 $extracted)) {
                throw "压缩包 $archiveName 内未找到有效的 x86_64 $GenericName"
            }
            $tmpDest = "$destPath.tmp.$PID"
            Move-Item -Force -LiteralPath $extracted -Destination $tmpDest
            try {
                Move-Item -Force -LiteralPath $tmpDest -Destination $destPath -ErrorAction Stop
            } catch {
                # 旧版 CLI 还在运行时无法覆盖，改放到带版本号的缓存目录
                $fallbackDir = Join-Path $CacheRoot $Version
                if (-not (Test-MooxDirectoryWritable $fallbackDir)) { throw }
                $destPath = Join-Path $fallbackDir $BinName
                Move-Item -Force -LiteralPath $tmpDest -Destination $destPath -ErrorAction Stop
            }
            try { Set-Content -LiteralPath "$destPath.version" -Value $Version -Encoding ASCII -NoNewline } catch {}
            $Found = (Resolve-Path -LiteralPath $destPath).ProviderPath
        } finally {
            try { Remove-Item -Recurse -Force -ErrorAction SilentlyContinue -LiteralPath $tmpDir } catch {}
        }
    }

    $env:MOOX_CLI = $Found
    $env:BIN = $Found
    $env:MOOX_SKILL_DIR = $SkillDir
    $env:SKILL_DIR = $SkillDir
    $env:MOOX_PLATFORM = $Platform
    $env:MOOX_OS = "windows"
    $env:MOOX_ARCH = "amd64"
} $PSCommandPath
