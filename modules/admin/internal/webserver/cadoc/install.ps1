# 把 MooX 管理台的 HTTPS 根证书导入当前用户的“受信任的根证书颁发机构”。
# 先核对单张 PEM CA 证书结构及 SHA-256 指纹（若存在同目录 root.sha256 则一并比对）；Windows 会弹出确认框，需要用户确认。
param(
    [string]$CaFile = (Join-Path $PSScriptRoot 'moox-ca.crt'),
    [string]$FingerprintFile = (Join-Path $PSScriptRoot 'root.sha256'),
    [switch]$Check
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

if ([string]::IsNullOrWhiteSpace($CaFile) -or -not (Test-Path -LiteralPath $CaFile -PathType Leaf)) {
    throw "找不到证书文件：$CaFile"
}
$caResolved = Resolve-Path -LiteralPath $CaFile
if ($caResolved.Provider.Name -ne 'FileSystem') {
    throw "证书路径必须位于本地文件系统：$CaFile"
}
$caFullPath = $caResolved.ProviderPath

$raw = [System.IO.File]::ReadAllText($caFullPath, [System.Text.Encoding]::UTF8)
if ($raw -match 'PRIVATE KEY') {
    throw '证书文件里含有私钥，拒绝处理'
}
if (([regex]::Matches($raw, '(?m)^-----BEGIN ')).Count -ne 1 -or
    $raw -notmatch '\A\s*-----BEGIN CERTIFICATE-----\r?\n[A-Za-z0-9+/=\r\n]+-----END CERTIFICATE-----\s*\z') {
    throw 'CA 证书文件必须恰好只包含一张 PEM 证书'
}

function Test-MooxCaTrusted([string]$ExpectedHex) {
    $sha = [System.Security.Cryptography.SHA256]::Create()
    try {
        $found = Get-ChildItem Cert:\CurrentUser\Root, Cert:\LocalMachine\Root -ErrorAction SilentlyContinue |
            Where-Object { $_.RawData } |
            ForEach-Object { ([System.BitConverter]::ToString($sha.ComputeHash($_.RawData)) -replace '-', '').ToUpperInvariant() } |
            Where-Object { $_ -eq $ExpectedHex } |
            Select-Object -First 1
        return ($null -ne $found)
    } finally {
        $sha.Dispose()
    }
}

$certificate = $null
$sha256 = $null
try {
    $certificate = New-Object System.Security.Cryptography.X509Certificates.X509Certificate2 -ArgumentList $caFullPath
    $basicConstraints = $certificate.Extensions |
        Where-Object { $_ -is [System.Security.Cryptography.X509Certificates.X509BasicConstraintsExtension] } |
        Select-Object -First 1
    if (-not $basicConstraints -or -not $basicConstraints.CertificateAuthority) {
        throw '证书不是 CA 根证书，拒绝安装'
    }
    $sha256 = [System.Security.Cryptography.SHA256]::Create()
    $hashBytes = $sha256.ComputeHash($certificate.RawData)
    $actual = ($hashBytes | ForEach-Object { $_.ToString('X2') }) -join ':'
    $actualHex = ($hashBytes | ForEach-Object { $_.ToString('X2') }) -join ''
} finally {
    if ($certificate -is [System.IDisposable]) {
        $certificate.Dispose()
    } elseif ($null -ne $certificate) {
        $certificate.Reset()
    }
    if ($null -ne $sha256) {
        $sha256.Dispose()
    }
}

Write-Output "SHA256 Fingerprint=$actual"

if ($PSBoundParameters.ContainsKey('FingerprintFile') -and ([string]::IsNullOrWhiteSpace($FingerprintFile) -or -not (Test-Path -LiteralPath $FingerprintFile -PathType Leaf))) {
    throw "找不到指纹文件：$FingerprintFile"
}
if (-not [string]::IsNullOrWhiteSpace($FingerprintFile) -and (Test-Path -LiteralPath $FingerprintFile -PathType Leaf)) {
    $fpResolved = Resolve-Path -LiteralPath $FingerprintFile
    if ($fpResolved.Provider.Name -ne 'FileSystem') {
        throw "指纹文件路径必须位于本地文件系统：$FingerprintFile"
    }
    $expected = [System.IO.File]::ReadAllText($fpResolved.ProviderPath, [System.Text.Encoding]::UTF8).Trim().ToUpperInvariant()
    if ($expected -ne $actual) {
        throw "指纹与 $FingerprintFile 不一致（期望 $expected），拒绝安装"
    }
}

if (Test-MooxCaTrusted -ExpectedHex $actualHex) {
    Write-Output '证书已被信任，无需改动。'
    exit 0
}
if ($Check) {
    exit 1
}

Import-Certificate -FilePath $caFullPath -CertStoreLocation Cert:\CurrentUser\Root -ErrorAction Stop | Out-Null
if (-not (Test-MooxCaTrusted -ExpectedHex $actualHex)) {
    throw "Windows 系统证书库未生效或拒绝导入：$caFullPath"
}
Write-Output '已导入当前用户的受信任根证书颁发机构。请彻底退出并重新打开浏览器。'
