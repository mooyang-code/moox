#!/bin/bash
# 取云账户密钥放进环境变量后调用 tc.py；密钥不落盘、不打印
cd /Users/mooyang/Documents/go/src/github.com/mooyang-code/moox
strip(){ python3 -c 'import sys,json;s=sys.stdin.read().strip();print(json.loads(s) if s.startswith("\"") else s)'; }
export TC_SID="$(./bin/moox-cli config get tencent_cloud.secret_id --reveal | strip)" TC_SKEY="$(./bin/moox-cli config get tencent_cloud.secret_key --reveal | strip)"
exec python3 -I "$(dirname "$0")/cls2.py" "$@"
