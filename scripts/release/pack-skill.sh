#!/usr/bin/env bash
# 构建轻量级独立 MooX Skill 发布包（纯文档与跨平台自举脚本，不含任何编译二进制或私密配置）：
#   moox-skill_<版本>.tar.gz
#   moox-skill_<版本>.zip
#
# 包内顶层目录固定为 moox/（符合 Claude Code / Codex 等 Agent 的 <skills-dir>/moox/SKILL.md 规范），
# 用户解压后首次 source moox/find_bin.sh（或 PowerShell . moox\find_bin.ps1）会自动优先从 CNB Releases
# 按当前平台与版本下载并校验对应的 moox-cli。
#
# 用法：scripts/release/pack-skill.sh v0.2.0 [输出目录，默认 dist/<版本>] [Skill 源目录，默认 skills/moox]
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
die() { echo "pack-skill: $*" >&2; exit 1; }

VERSION="${1:-}"
[[ "${VERSION}" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "版本号要写成 vX.Y.Z"
OUT="${2:-${ROOT}/dist/${VERSION}}"
SKILL_SRC="${3:-${ROOT}/skills/moox}"

[[ -d "${SKILL_SRC}" ]] || die "Skill 源目录不存在：${SKILL_SRC}"
mkdir -p "${OUT}"
OUT="$(cd "${OUT}" && pwd)"
SKILL_SRC="$(cd "${SKILL_SRC}" && pwd)"

python3 -I - "${VERSION}" "${SKILL_SRC}" "${OUT}" <<'PY'
import fnmatch
import gzip
import io
import os
import re
import stat
import sys
import tarfile
import zipfile

version, src_root, out_dir = sys.argv[1:4]

if os.path.lexists(os.path.join(src_root, "config")):
    sys.exit("pack-skill: Skill 目录中存在已禁止的 config/ 目录，拒绝打包")

FORBIDDEN_PATTERNS = (
    "*.toml",
    "*.key",
    "*.pem",
    "*.crt",
    "*.p12",
    "*.pfx",
    "*.secret",
    "*.secret.*",
    "*.secrets",
    "*.secrets.*",
    "*secret*",
    "moox.backup",
    "moox.backup.*",
    "*.backup",
    "*.bak",
    "id_rsa",
    "id_rsa.*",
    "id_ed25519",
    "id_ed25519.*",
    "moox_ed25519",
    "moox_ed25519.*",
    "*.token",
    "*.token.*",
    "*.env",
    "*.env.*",
    "*.db",
    "*.db-*",
    "*.sqlite*",
    "*.exe",
    "*.dll",
    "*.so",
    "*.dylib",
    "*.wasm",
    "*.tar.gz",
    "*.tgz",
    "*.zip",
)

BINARY_MAGICS = (
    b"\x7fELF",
    b"\xcf\xfa\xed\xfe",
    b"\xfe\xed\xfa\xcf",
    b"\xce\xfa\xed\xfe",
    b"\xfe\xed\xfa\xce",
    b"\xca\xfe\xba\xbe",
    b"MZ",
)

REQUIRED_FILES = {
    "SKILL.md",
    "VERSION",
    "find_bin.sh",
    "find_bin.ps1",
    "references/install.md",
    "references/cli-bootstrap.md",
}

VER_LINE_RE = re.compile(r"^VER=v[0-9]+\.[0-9]+\.[0-9]+$", re.MULTILINE)
PS_VER_LINE_RE = re.compile(r'^\$Ver = "v[0-9]+\.[0-9]+\.[0-9]+"$', re.MULTILINE)


def should_skip(rel_posix: str, name: str, is_dir: bool) -> bool:
    if name.startswith(".") or name == "__pycache__":
        return True
    if is_dir and rel_posix == "bin":
        return True
    if not is_dir:
        if name.endswith((".pyc", ".pyo", ".tmp")):
            return True
        if rel_posix == "RELEASE_PACKAGE":
            return True
        if rel_posix in ("moox-cli", "moox-cli.exe") or fnmatch.fnmatch(rel_posix, "moox-cli-*"):
            return True
        if fnmatch.fnmatch(rel_posix, "scripts/test-*.sh") or fnmatch.fnmatch(rel_posix, "scripts/test_*.py"):
            return True
    return False


def check_safe_file(rel_posix: str, name: str, raw: bytes) -> None:
    lower_name = name.lower()
    for pat in FORBIDDEN_PATTERNS:
        # 仅允许 .md 参考文档文件名中出现 secret（如讲解密钥管理的文档），绝不豁免 .sh/.py/.ps1 或其他文件
        if fnmatch.fnmatch(lower_name, pat):
            if pat == "*secret*" and lower_name.endswith(".md"):
                continue
            sys.exit(f"pack-skill: 检测到禁止打入独立 Skill 包的敏感或二进制文件：{rel_posix}")
    if b"PRIVATE KEY-----" in raw:
        sys.exit(f"pack-skill: 检测到疑似私钥内容（PRIVATE KEY）：{rel_posix}")
    for magic in BINARY_MAGICS:
        if raw.startswith(magic):
            sys.exit(f"pack-skill: 检测到原生编译二进制文件（独立 Skill 包必须为纯脚本与文档）：{rel_posix}")


entries = []  # (rel_posix, mode, bytes)
dirs_seen = [""]

for cur_root, dirnames, filenames in os.walk(src_root, followlinks=False):
    rel_dir = os.path.relpath(cur_root, src_root)
    rel_dir_posix = "" if rel_dir == "." else rel_dir.replace(os.sep, "/")

    kept_dirs = []
    for d in sorted(dirnames):
        d_full = os.path.join(cur_root, d)
        d_rel = f"{rel_dir_posix}/{d}" if rel_dir_posix else d
        if os.path.islink(d_full):
            sys.exit(f"pack-skill: Skill 包内不允许符号链接目录：{d_rel}")
        if should_skip(d_rel, d, is_dir=True):
            continue
        if d_rel == "config" or d_rel.startswith("config/"):
            sys.exit(f"pack-skill: 检测到禁止的 config 目录：{d_rel}")
        kept_dirs.append(d)
        dirs_seen.append(d_rel)
    dirnames[:] = kept_dirs

    for f in sorted(filenames):
        f_full = os.path.join(cur_root, f)
        f_rel = f"{rel_dir_posix}/{f}" if rel_dir_posix else f
        if os.path.islink(f_full):
            sys.exit(f"pack-skill: Skill 包内不允许符号链接文件：{f_rel}")
        if should_skip(f_rel, f, is_dir=False):
            continue
        with open(f_full, "rb") as fh:
            raw = fh.read()
        check_safe_file(f_rel, f, raw)

        # 统一剥离首部 UTF-8 BOM 并规范化 CRLF -> LF（防止 autocrlf 工作区导致正则失配或产出不可运行的 CRLF .sh 脚本）；
        # 对 .ps1 文件统一补回 UTF-8 BOM 以确保 Windows PowerShell 5.1 正确按 UTF-8 解析中文提示。
        body_bytes = raw[3:] if raw.startswith(b"\xef\xbb\xbf") else raw
        text = body_bytes.decode("utf-8").replace("\r\n", "\n").replace("\r", "\n")

        if f_rel == "VERSION":
            raw = f"{version}\n".encode("utf-8")
        elif f_rel.startswith("references/") and f_rel.endswith(".md"):
            text, n_ver = VER_LINE_RE.subn(f"VER={version}", text)
            text, n_ps = PS_VER_LINE_RE.subn(f'$Ver = "{version}"', text)
            if f_rel == "references/install.md" and n_ver < 1:
                sys.exit("pack-skill: references/install.md 未找到可印章的 VER=vX.Y.Z 行")
            if f_rel == "references/cli-bootstrap.md" and (n_ver < 1 or n_ps < 1):
                sys.exit("pack-skill: references/cli-bootstrap.md 未找到可印章的 VER=vX.Y.Z 或 $Ver 行")
            raw = text.encode("utf-8")
        elif f_rel.endswith(".ps1"):
            raw = b"\xef\xbb\xbf" + text.encode("utf-8")
        else:
            raw = text.encode("utf-8")

        is_exec = f_rel.endswith(".sh") or (f_rel.startswith("scripts/") and raw.startswith(b"#!"))
        mode = 0o755 if is_exec else 0o644
        entries.append((f_rel, mode, raw))

# 发布包标记：只有带它的安装才会自动更新，源码目录和部署产物包里的 Skill 不带
entries.append(("RELEASE_PACKAGE", 0o644, f"{version}\n".encode("utf-8")))

present = {rel for rel, _, _ in entries}
missing = sorted(REQUIRED_FILES - present)
if missing:
    sys.exit(f"pack-skill: 缺少必需的 Skill 核心文件：{', '.join(missing)}")

entries.sort(key=lambda item: item[0])
dirs_sorted = sorted(set(dirs_seen))

tar_final = os.path.join(out_dir, f"moox-skill_{version}.tar.gz")
zip_final = os.path.join(out_dir, f"moox-skill_{version}.zip")
tar_tmp = f"{tar_final}.tmp.{os.getpid()}"
zip_tmp = f"{zip_final}.tmp.{os.getpid()}"

try:
    with open(tar_tmp, "wb") as raw_out:
        with gzip.GzipFile(filename="", mode="wb", fileobj=raw_out, mtime=0) as gz_out:
            with tarfile.open(mode="w", fileobj=gz_out, format=tarfile.PAX_FORMAT) as tf:
                for d_rel in dirs_sorted:
                    arc_dir = f"moox/{d_rel}".rstrip("/")
                    ti = tarfile.TarInfo(name=arc_dir)
                    ti.type = tarfile.DIRTYPE
                    ti.mode = 0o755
                    ti.uid = 0
                    ti.gid = 0
                    ti.uname = ""
                    ti.gname = ""
                    ti.mtime = 0
                    ti.pax_headers = {}
                    tf.addfile(ti)
                for f_rel, mode, data in entries:
                    ti = tarfile.TarInfo(name=f"moox/{f_rel}")
                    ti.type = tarfile.REGTYPE
                    ti.size = len(data)
                    ti.mode = mode
                    ti.uid = 0
                    ti.gid = 0
                    ti.uname = ""
                    ti.gname = ""
                    ti.mtime = 0
                    ti.pax_headers = {}
                    tf.addfile(ti, io.BytesIO(data))

    fixed_dt = (2026, 1, 1, 0, 0, 0)
    with zipfile.ZipFile(zip_tmp, mode="w", compression=zipfile.ZIP_DEFLATED) as zf:
        for d_rel in dirs_sorted:
            arc_dir = f"moox/{d_rel}".rstrip("/") + "/"
            zi = zipfile.ZipInfo(filename=arc_dir, date_time=fixed_dt)
            zi.create_system = 3
            zi.external_attr = ((stat.S_IFDIR | 0o755) & 0xFFFF) << 16 | 0x10
            zf.writestr(zi, b"")
        for f_rel, mode, data in entries:
            zi = zipfile.ZipInfo(filename=f"moox/{f_rel}", date_time=fixed_dt)
            zi.create_system = 3
            zi.compress_type = zipfile.ZIP_DEFLATED
            zi.external_attr = ((stat.S_IFREG | mode) & 0xFFFF) << 16
            zf.writestr(zi, data)

    os.replace(tar_tmp, tar_final)
    os.replace(zip_tmp, zip_final)
finally:
    for tmp in (tar_tmp, zip_tmp):
        if os.path.exists(tmp):
            try:
                os.remove(tmp)
            except OSError:
                pass
PY
