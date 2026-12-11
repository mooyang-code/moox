#!/usr/bin/env python3
"""在 CNB 上发布新版本并撤下旧版本（需要带 repo-release:rw 权限的 CNB_TOKEN 环境变量）。

用法：
  python3 cnb-release.py <新版本> <产物目录> <发布说明文件> <仓库目录>
    推送 main 与新 tag → 创建发布（不标记最新）→ 逐个上传附件 → 按 SHA256 核对。
  python3 cnb-release.py promote <新版本> <要删除的旧版本或 none>
    真机验收通过后运行：标记最新，删除旧版本的发布（保留旧 tag）。发布页保留最新与上一个版本，
    第三个参数只填上上个版本，不确定就填 none。
命名规范见 docs/部署与运维.md“发布新版本”：发布标题与 tag 相同，都是 vX.Y.Z。
"""
import getpass
import hashlib
import json
import os
import re
import subprocess
import sys

REPO = "mooyang-code/moox"


def cnb(*args):
    out = subprocess.run(["cnb", "releases", *args, "--repo", REPO, "-v"], capture_output=True, text=True)
    if out.returncode != 0:
        sys.exit(f"cnb releases {args[0]} 失败：{out.stderr.strip() or out.stdout.strip()}")
    payload = json.loads(out.stdout)
    status = payload.get("status")
    if status and int(status) >= 300:
        sys.exit(f"cnb releases {args[0]} 返回 {status}：{json.dumps(payload.get('data'), ensure_ascii=False)[:500]}")
    return payload.get("data")


def sha256(path):
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def asset_matches(asset, path):
    """没有哈希就不算一致：同版本重新构建的文件可能大小相同。"""
    if asset is None or asset.get("size") != os.path.getsize(path) or not asset.get("hash_value"):
        return False
    return asset["hash_value"].lower().split(":")[-1] == sha256(path)


def find_release(tag):
    try:
        out = subprocess.run(["cnb", "releases", "get-release-by-tag", "--repo", REPO, "--tag", tag, "-v"], capture_output=True, text=True)
    except OSError as err:
        sys.exit(f"执行 cnb CLI 失败：{err}")
    raw = (out.stdout or "").strip()
    payload = None
    if raw:
        try:
            payload = json.loads(raw)
        except json.JSONDecodeError:
            payload = None
    if payload is not None:
        status = int(payload.get("status") or 200)
        if status == 404:
            return None
        if status >= 300:
            sys.exit(f"cnb releases get-release-by-tag ({tag}) 返回 {status}：{json.dumps(payload.get('data'), ensure_ascii=False)[:500]}")
        if out.returncode == 0:
            return payload.get("data")
    # 兼容部分 cnb CLI 版本在 404 时以非 0 退出且 stderr/stdout 明确包含 404 / not found 的情况；其余错误一律中止报错。
    combined = f"{out.stderr}\n{out.stdout}".lower()
    if "404" in combined or "not found" in combined:
        return None
    sys.exit(f"查询 CNB 发布 {tag} 失败（退出码 {out.returncode}）：{(out.stderr or out.stdout).strip()[:500]}")


def ensure_cnb_token():
    if not os.environ.get("CNB_TOKEN"):
        if not sys.stdin.isatty():
            sys.exit("先设置 CNB_TOKEN（需要 repo-release:rw 权限），或在交互终端里运行以便输入")
        token = getpass.getpass("请输入 CNB_TOKEN（需要 repo-release:rw 权限，输入不回显）：").strip()
        if not token:
            sys.exit("未输入 CNB_TOKEN")
        # 写入环境变量，后续 cnb 子进程会继承
        os.environ["CNB_TOKEN"] = token


def check_version(version):
    """版本号与 tag 只用 vX.Y.Z（命名规范见 docs/部署与运维.md“发布新版本”）。"""
    if not re.fullmatch(r"v[0-9]+\.[0-9]+\.[0-9]+", version):
        sys.exit(f"版本号要写成 vX.Y.Z：{version}")


def promote(version, old):
    check_version(version)
    if old != "none":
        check_version(old)
    ensure_cnb_token()
    release = find_release(version)
    if release is None:
        sys.exit(f"CNB 上没有 {version} 的发布")
    print(f"==> 标记 {version} 为最新")
    cnb("patch-release", "--release-id", str(release["id"]), "--make-latest", "true")
    old_release = None if old == "none" else find_release(old)
    if old_release is None:
        print(f"==> 不删除旧发布（{old}）")
    else:
        print(f"==> 删除旧发布 {old}（id {old_release['id']}，保留 git tag）")
        cnb("delete-release", "--release-id", str(old_release["id"]))
    print("完成")


def main():
    if len(sys.argv) == 4 and sys.argv[1] == "promote":
        promote(sys.argv[2], sys.argv[3])
        return
    if len(sys.argv) != 5:
        sys.exit(__doc__)
    version, dist, notes, repo_dir = sys.argv[1:]
    check_version(version)
    ensure_cnb_token()
    # 只传发布产物：产物目录里常放着构建日志、发布说明和本脚本正在写的日志，不能当附件传上去。
    files = sorted(f for f in os.listdir(dist) if f == "SHA256SUMS" or f.startswith("moox-"))
    if not files:
        sys.exit(f"产物目录为空：{dist}")

    print(f"==> 推送 main 与 {version} 到 CNB")
    remote = f"https://cnb.cool/{REPO}.git"
    # 通过临时 GIT_ASKPASS 从环境变量提供凭据，避免明文 CNB_TOKEN 出现在子进程 argv（ps aux）或报错信息中。
    import stat
    import tempfile
    with tempfile.TemporaryDirectory(prefix="moox-cnb-askpass-") as askpass_dir:
        askpass_script = os.path.join(askpass_dir, "askpass.sh")
        with open(askpass_script, "w", encoding="utf-8") as handle:
            handle.write('#!/bin/sh\ncase "$1" in\n  *Username*) printf "%s\\n" "cnb" ;;\n  *) printf "%s\\n" "${CNB_TOKEN}" ;;\nesac\n')
        os.chmod(askpass_script, stat.S_IRWXU)
        git_env = dict(os.environ, GIT_ASKPASS=askpass_script, GIT_TERMINAL_PROMPT="0")
        pushed = subprocess.run(
            ["git", "-C", repo_dir, "push", remote, "refs/remotes/origin/main:refs/heads/main", f"refs/tags/{version}"],
            env=git_env,
            capture_output=True,
            text=True,
        )
    if pushed.returncode != 0:
        sys.exit("推送到 CNB 失败")

    release = find_release(version)
    if release is None:
        print(f"==> 创建发布 {version}")
        release = cnb("post-release", "--tag-name", version, "--name", version, "--body-file", notes, "--make-latest", "false")
        release = release if release and release.get("id") else find_release(version)
    rid = str(release["id"])
    print(f"    发布 id {rid}")

    existing = {a["name"]: a for a in release.get("assets") or []}
    for name in files:
        path = os.path.join(dist, name)
        size = os.path.getsize(path)
        if asset_matches(existing.get(name), path):
            print(f"==> 跳过 {name}：CNB 上已有相同文件")
            continue
        print(f"==> 上传 {name}（{size / 1048576:.1f}MB）")
        info = cnb("post-release-asset-upload-url", "--release-id", rid, "--asset-name", name, "--size", str(size), "--overwrite")
        upload_url, verify_url = info["upload_url"], info["verify_url"]
        # 大文件走 HTTP/2 偶尔报 framing 错误，整个发布不能因为一次失败停在半路。地址带签名，捕获 stderr 禁止将签名 URL 打印到日志。
        uploaded = subprocess.run(
            ["curl", "-sS", "--fail", "--http1.1", "--retry", "5", "--retry-all-errors", "--retry-delay", "5", "-X", "PUT", "-T", path, upload_url, "-o", "/dev/null"],
            capture_output=True,
            text=True,
        )
        if uploaded.returncode != 0:
            sys.exit(f"上传 {name} 失败（curl 退出码 {uploaded.returncode}），重新运行会接着传")
        m = re.search(r"/asset-upload-confirmation/([^/]+)/(.+?)(?:\?|$)", verify_url)
        if not m:
            sys.exit("无法从 verify_url 解析确认参数")
        cnb("post-release-asset-upload-confirmation", "--release-id", rid, "--upload-token", m.group(1), "--asset-path", m.group(2), "--ttl", "0")

    print("==> 核对附件")
    release = find_release(version)
    if release is None:
        sys.exit(f"附件核对失败：未找到刚发布的 {version}")
    remote_assets = {a["name"]: a for a in (release.get("assets") or [])}
    bad = False
    for name in files:
        ok = asset_matches(remote_assets.get(name), os.path.join(dist, name))
        print(f"    {'OK ' if ok else '不一致'} {name}")
        bad |= not ok
    if bad:
        sys.exit("附件核对不一致")
    print("完成。真机验收通过后再运行 promote")


if __name__ == "__main__":
    main()
