#!/usr/bin/env python3
"""初始数据导入的 Storage 行数校验（流程见 references/initial-import.md）。

对导入包里的每个标的，比较 Storage 里 [尾部起点, 文件末根] 内的行数与 CSV / CSV.GZ 在同一区间内的行数。
尾部起点取自实际导入命令输出里每个文件的 tail_from（不要用早先预检的输出：
截止点 = 现在 − 保留期 + 1 天，每次运行都会重新计算，两步相隔久了窗口起点会后移）；输出文件由 --preflight 传入。
若某标的的全部历史都早于保留期（start > end，即 tail_rows == 0），预期 Storage 行数为 0，直接跳过查询通过。
只用标准库；每个标的调用一次 moox-cli data rows export，默认 8 个并发。

退出码：0 全部一致；1 有标的行数不一致或读取失败；2 参数或输入有问题。
"""
import argparse
import csv
import gzip
import json
import os
import re
import shutil
import subprocess
import sys
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime, timedelta, timezone


def parse_time(text):
    raw = text.strip()
    if raw.endswith("Z"):
        raw = raw[:-1] + "+00:00"
    value = datetime.fromisoformat(raw)
    if value.tzinfo is None:
        value = value.replace(tzinfo=timezone.utc)
    return value.astimezone(timezone.utc)


def cross_basename(raw_path):
    return str(raw_path).replace("\\", "/").rsplit("/", 1)[-1]


def resolve_pack_entry_path(pack_dir, raw_file):
    if not isinstance(raw_file, str) or not raw_file.strip():
        raise ValueError(f"清单 file 字段为空：{raw_file!r}")
    norm = raw_file.replace("\\", "/")
    if norm.startswith("/") or (len(norm) >= 2 and norm[1] == ":"):
        raise ValueError(f"{raw_file}：文件路径必须是相对导入包目录的路径")
    parts = []
    for part in norm.split("/"):
        if not part or part == ".":
            continue
        if part == "..":
            raise ValueError(f"{raw_file}：文件路径不能越出导入包目录")
        parts.append(part)
    if not parts:
        raise ValueError(f"{raw_file}：文件路径不能指向导入包目录自身")
    abs_pack = os.path.abspath(pack_dir)
    real_base = os.path.realpath(abs_pack)
    candidate = os.path.join(abs_pack, *parts)
    real_cand = os.path.realpath(candidate)
    try:
        rel = os.path.relpath(real_cand, real_base)
    except ValueError as err:
        raise ValueError(f"{raw_file}：文件路径不能越出导入包目录") from err
    if rel == "." or rel == ".." or rel.startswith(".." + os.sep):
        raise ValueError(f"{raw_file}：文件软链接不能越出导入包目录")
    return candidate


def convert_msys_drive_path(raw):
    """将 Git Bash / MSYS2 / Cygwin 导出的 /c/... 或 /cygdrive/c/... 虚拟路径转为原生 Win32 盘符路径。"""
    if not raw:
        return ""
    m = re.match(r"^/(?:cygdrive/)?([a-zA-Z])/(.+)$", raw)
    if not m:
        return raw
    return f"{m.group(1).upper()}:\\" + m.group(2).replace("/", "\\")


def normalize_win_cli_path(raw):
    if not raw or os.name != "nt":
        return raw
    if os.path.isfile(raw):
        return os.path.abspath(raw)
    converted = convert_msys_drive_path(raw)
    if converted != raw and os.path.isfile(converted):
        return os.path.abspath(converted)
    return converted


def normalize_version_tag(raw):
    val = (raw or "").strip()
    if not val:
        return ""
    if re.match(r"^[0-9]+\.[0-9]+\.[0-9]+", val):
        return "v" + val
    return val


def detect_target_version(skill_dir):
    env_ver = normalize_version_tag(os.environ.get("MOOX_CLI_VERSION", ""))
    if env_ver:
        return env_ver
    bundle_manifest = os.path.join(".", "moox-bundle.json")
    if os.path.isfile(bundle_manifest):
        try:
            with open(bundle_manifest, encoding="utf-8-sig") as fh:
                rel = normalize_version_tag(str(json.load(fh).get("release", "")))
                if rel:
                    return rel
        except (OSError, ValueError):
            pass
    ver_file = os.path.join(skill_dir, "VERSION")
    if os.path.isfile(ver_file):
        try:
            with open(ver_file, encoding="utf-8-sig") as fh:
                return normalize_version_tag(fh.readline())
        except OSError:
            return ""
    return ""


def win_candidate_matches_version(cand, target_ver, local_app_data):
    if not target_ver:
        return True
    if local_app_data:
        ver_cache_dir = os.path.normcase(os.path.abspath(os.path.join(local_app_data, "moox", "cli", target_ver)) + os.sep)
        if os.path.normcase(os.path.abspath(cand)).startswith(ver_cache_dir):
            return True
    sidecar = cand + ".version"
    if os.path.isfile(sidecar):
        try:
            with open(sidecar, encoding="utf-8-sig") as fh:
                rec = normalize_version_tag(fh.readline())
            if rec:
                return rec == target_ver
        except OSError:
            pass
    try:
        proc = subprocess.run([cand, "--version"], capture_output=True, text=True, encoding="utf-8", errors="replace", timeout=5)
        first_line = (proc.stdout or "").splitlines()[0] if proc.stdout else ""
        m = re.search(r"(v[0-9]+\.[0-9]+\.[0-9]+[^\s]*)", first_line)
        if m:
            return m.group(1) == target_ver
    except (OSError, subprocess.SubprocessError):
        pass
    return True


def resolve_moox_cli(explicit_cli):
    skill_dir = os.path.abspath(os.path.join(os.path.dirname(__file__), ".."))
    for raw in (explicit_cli, os.environ.get("MOOX_CLI_BIN", "")):
        if raw:
            cand = normalize_win_cli_path(raw)
            return cand
    if os.name == "nt":
        local_app_data = os.environ.get("LOCALAPPDATA") or ""
        ver = detect_target_version(skill_dir)
        win_candidates = [
            os.path.join(".", "bin", "moox-cli-windows-amd64.exe"),
            os.path.join(skill_dir, "bin", "moox-cli-windows-amd64.exe"),
            os.path.join(skill_dir, "moox-cli-windows-amd64.exe"),
            os.path.join(local_app_data, "moox", "cli", ver, "moox-cli-windows-amd64.exe") if (local_app_data and ver) else "",
            os.path.join(".", "bin", "moox-cli.exe"),
            os.path.join(skill_dir, "bin", "moox-cli.exe"),
            os.path.join(skill_dir, "moox-cli.exe"),
            shutil.which("moox-cli.exe") or "",
        ]
        for cand in win_candidates:
            if cand and os.path.isfile(cand) and os.path.getsize(cand) > 0:
                if win_candidate_matches_version(cand, ver, local_app_data):
                    return os.path.abspath(cand)
        return ""
    find_bin = os.path.join(skill_dir, "find_bin.sh")
    if os.path.isfile(find_bin):
        probe_env = dict(os.environ, MOOX_CLI_NO_DOWNLOAD="1")
        try:
            probed = subprocess.run(
                ["bash", find_bin, "--print"],
                capture_output=True,
                text=True,
                encoding="utf-8",
                errors="replace",
                env=probe_env,
            )
            if probed.returncode == 0 and probed.stdout.strip():
                cand = probed.stdout.strip().splitlines()[0]
                if os.path.isfile(cand):
                    return cand
        except OSError:
            pass
    return ""


def open_text_csv(path):
    # Go 导入器 seriesformat/csv.go 自动剥离 UTF-8 BOM 且不区分大小写识别 .csv.gz；这里统一对齐。
    if path.lower().endswith(".gz"):
        return gzip.open(path, mode="rt", newline="", encoding="utf-8-sig")
    return open(path, mode="r", newline="", encoding="utf-8-sig")


def csv_rows_in_window(path, start, end):
    if start > end:
        return 0
    count = 0
    with open_text_csv(path) as handle:
        for row in csv.DictReader(handle):
            at = parse_time(row["data_time"])
            if start <= at <= end:
                count += 1
    return count


def storage_rows_in_window(args, manifest, subject, start, end):
    if start > end:
        return 0
    command = [
        args.moox_cli, "data", "rows", "export",
    ]
    if args.moox_toml:
        command.extend(["--file", args.moox_toml])
    command.extend([
        "--space-id", manifest["space_id"],
        "--dataset-id", manifest["dataset_id"], "--frequency", manifest["frequency"], "--subject", subject,
        "--columns", args.column,
        "--from", start.strftime("%Y-%m-%dT%H:%M:%SZ"), "--to", (end + timedelta(seconds=1)).strftime("%Y-%m-%dT%H:%M:%SZ"),
        "--page-size", str(args.page_size),
    ])
    # moox-cli data rows export 省略 --series-tag 表示该标的全部序列，显式传空串 --series-tag "" 才表示默认序列。
    if "series_tag" in manifest and manifest["series_tag"] is not None:
        command.extend(["--series-tag", str(manifest["series_tag"])])
    env = {k: v for k, v in os.environ.items() if k.lower() not in ("http_proxy", "https_proxy")}
    result = subprocess.run(command, capture_output=True, text=True, encoding="utf-8", errors="replace", env=env, timeout=args.timeout)
    if result.returncode != 0:
        raise RuntimeError(result.stderr.strip().splitlines()[-1] if result.stderr.strip() else "moox-cli 失败")
    text = result.stdout
    # 导出达到 --page-size 上限时命令会提示「区间内还有更多数据」且 page_result.has_more 为 true：行数被截断，不能当作完整结果比较。
    if "达到 --page-size 上限" in result.stdout + result.stderr:
        raise RuntimeError(f"导出达到 --page-size {args.page_size} 上限，行数被截断，请调大 --page-size")
    start_at = text.find("{")
    if start_at < 0:
        raise RuntimeError("moox-cli 没有输出 JSON")
    document = json.loads(text[start_at:])
    page_result = document.get("page_result")
    if isinstance(page_result, dict) and page_result.get("has_more"):
        raise RuntimeError(f"导出达到 --page-size {args.page_size} 上限（has_more=true），行数被截断，请调大 --page-size")
    return len(document.get("rows", []))


def main():
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--pack", required=True, help="导入包目录（含 manifest.json）")
    parser.add_argument("--preflight", required=True, help="导入命令输出的 JSON 文件（moox-cli import --pack … --tail-rows N 的 stdout，每个文件带 tail_from）")
    parser.add_argument("--moox-cli", default=os.environ.get("MOOX_CLI", ""), help="moox-cli 路径（默认读 $MOOX_CLI / $MOOX_CLI_BIN 或自动定位）")
    parser.add_argument("--moox-toml", default="", help="moox.toml 路径（留空时由 moox-cli 自动按 $MOOX_CONFIG > ./moox.toml > ~/.config/moox/moox.toml 解析）")
    parser.add_argument("--column", default="close", help="查询 Storage 行数时拉取的字段名（默认 close，无 close 列的数据集请指定其他字段）")
    parser.add_argument("--workers", type=int, default=8)
    parser.add_argument("--page-size", type=int, default=50000, help="每个标的最多导出的行数，要大于尾部窗口行数")
    parser.add_argument("--timeout", type=int, default=300)
    args = parser.parse_args()

    args.moox_cli = resolve_moox_cli(args.moox_cli)
    if not args.moox_cli:
        print('未找到可用的 moox-cli：请先执行 source "<SKILL_DIR>/find_bin.sh"（Windows PowerShell 执行 . "<SKILL_DIR>\\find_bin.ps1"）或显式传入 --moox-cli', file=sys.stderr)
        return 2

    try:
        with open(os.path.join(args.pack, "manifest.json"), encoding="utf-8-sig") as handle:
            manifest = json.load(handle)
        with open(args.preflight, encoding="utf-8-sig") as handle:
            text = handle.read()
        brace = text.find("{")
        if brace < 0:
            raise ValueError("未找到 JSON 对象")
        preflight = json.loads(text[brace:])
    except (OSError, ValueError) as err:
        print(f"读取输入失败：{err}", file=sys.stderr)
        return 2

    status = preflight.get("status")
    if status is not None and status != "imported":
        print(f"导入结果状态不是 imported（当前 status={status!r}）：请传入实际导入成功后的输出，不要传 --dry-run 预检或失败输出", file=sys.stderr)
        return 2

    tail_info = {}
    for entry in preflight.get("files", []):
        name = cross_basename(entry["file"])
        tail_rows = entry.get("tail_rows")
        tail_from_val = entry.get("tail_from")
        if not tail_from_val and tail_rows != 0:
            print("输入里没有 tail_from：导入要带 --tail-rows 运行", file=sys.stderr)
            return 2
        tail_info[name] = (tail_from_val, tail_rows)

    jobs = []
    try:
        for entry in manifest["files"]:
            name = cross_basename(entry["file"])
            if name not in tail_info:
                print(f"输入里没有 {name}", file=sys.stderr)
                return 2
            tail_from_val, tail_rows = tail_info[name]
            end = parse_time(entry["last_utc"])
            if tail_rows == 0 or not tail_from_val:
                # 整个文件均早于保留期（tail_rows == 0）：预期 0 行，无需发 --from > --to 的无效查询。
                start = end + timedelta(seconds=1)
            else:
                start = parse_time(tail_from_val)
            entry_path = resolve_pack_entry_path(args.pack, entry["file"])
            jobs.append((entry["subject_id"], entry_path, start, end))
    except (KeyError, ValueError) as err:
        print(f"清单条目不合法：{err}", file=sys.stderr)
        return 2

    def check(job):
        subject, path, start, end = job
        try:
            expected = csv_rows_in_window(path, start, end)
            actual = storage_rows_in_window(args, manifest, subject, start, end)
        except Exception as err:  # noqa: BLE001 - 单个标的失败要报告而不是中断全部
            return subject, None, None, str(err)
        return subject, expected, actual, ""

    bad = 0
    with ThreadPoolExecutor(max_workers=max(1, args.workers)) as pool:
        for subject, expected, actual, error in pool.map(check, jobs):
            if error:
                bad += 1
                print(f"读取失败 {subject}：{error}")
            elif expected != actual:
                bad += 1
                print(f"行数不一致 {subject}：CSV {expected}，Storage {actual}")
    print(f"共核对 {len(jobs)} 个标的，{bad} 个有问题")
    return 1 if bad else 0


if __name__ == "__main__":
    sys.exit(main())
