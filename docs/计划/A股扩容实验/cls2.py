# 只读：从 A 股采集云函数的环境变量取 CLS 主题，查今天批次摘要里各数据源的新建连接、重试、失败计数；不打印任何密钥
import hashlib, hmac, json, os, sys, time, urllib.request, datetime
SID, SKEY = os.environ["TC_SID"], os.environ["TC_SKEY"]
def call(service, host, version, region, action, params):
    payload = json.dumps(params); ts = int(time.time()); date = time.strftime("%Y-%m-%d", time.gmtime(ts))
    ch = f"content-type:application/json; charset=utf-8\nhost:{host}\nx-tc-action:{action.lower()}\n"; sh = "content-type;host;x-tc-action"
    creq = f"POST\n/\n\n{ch}\n{sh}\n{hashlib.sha256(payload.encode()).hexdigest()}"
    scope = f"{date}/{service}/tc3_request"
    sts = f"TC3-HMAC-SHA256\n{ts}\n{scope}\n{hashlib.sha256(creq.encode()).hexdigest()}"
    h = lambda k, m: hmac.new(k, m.encode(), hashlib.sha256).digest()
    sig = hmac.new(h(h(h(("TC3" + SKEY).encode(), date), service), "tc3_request"), sts.encode(), hashlib.sha256).hexdigest()
    hd = {"Authorization": f"TC3-HMAC-SHA256 Credential={SID}/{scope}, SignedHeaders={sh}, Signature={sig}", "Content-Type": "application/json; charset=utf-8",
          "Host": host, "X-TC-Action": action, "X-TC-Timestamp": str(ts), "X-TC-Version": version, "X-TC-Region": region}
    with urllib.request.urlopen(urllib.request.Request(f"https://{host}", data=payload.encode(), headers=hd), timeout=60) as r:
        resp = json.load(r)["Response"]
    if "Error" in resp: raise SystemExit(f"{action}: {resp['Error']['Code']} {resp['Error']['Message']}")
    return resp
scf = lambda a, p: call("scf", "scf.tencentcloudapi.com", "2018-04-16", "ap-nanjing", a, p)
fs = scf("ListFunctions", {"Namespace": "moox-stockcn-plan", "Limit": 5})["Functions"]
print("函数数（前5）", [f["FunctionName"] for f in fs])
env = scf("GetFunction", {"FunctionName": fs[0]["FunctionName"], "Namespace": "moox-stockcn-plan"})["Environment"]["Variables"]
kv = {v["Key"]: v["Value"] for v in env}
print("CLS 相关环境变量名", [k for k in kv if "CLS" in k])
topic = kv.get("MOOX_CLS_TOPIC_ID"); ep = next((kv[k] for k in kv if "CLS" in k and "ENDPOINT" in k), "")
region = next((p for p in ep.replace("https://", "").split(".") if p.startswith("ap-")), "ap-nanjing")
print("主题", topic[:8] + "…" if topic else None, "地域", region)
tz = datetime.timezone(datetime.timedelta(hours=8))
frm = int(datetime.datetime(2026, 11, 13, 9, 30, tzinfo=tz).timestamp() * 1000); to = int(datetime.datetime(2026, 11, 13, 15, 5, tzinfo=tz).timestamp() * 1000)
def search(q, limit=100):
    return call("cls", "cls.tencentcloudapi.com", "2020-10-16", region, "SearchLog", {"TopicId": topic, "From": frm, "To": to, "Query": q, "Limit": limit, "SyntaxRule": 1, "UseNewAnalysis": True})
def show(title, q):
    try:
        r = search(q); print("==", title)
        for rec in (r.get("AnalysisRecords") or [])[:20]: print("  ", rec)
    except SystemExit as e: print("==", title, "失败", str(e)[:200])
B = 'log_type:"market_fetch_batch" AND space_id:"stockcn" AND frequency:"5m" AND batch_kind:"realtime"'
show("一批的耗时分布（毫秒）", B + ' | SELECT count(*) AS batches, avg(cast(planned AS double)) AS planned_avg, approx_percentile(cast(fetch_ms AS double),0.5) AS fetch_p50, approx_percentile(cast(fetch_ms AS double),0.9) AS fetch_p90, max(cast(fetch_ms AS double)) AS fetch_max, approx_percentile(cast(queue_max_ms AS double),0.9) AS queue_p90, approx_percentile(cast(item_p50_ms AS double),0.5) AS item_p50_med, approx_percentile(cast(item_p90_ms AS double),0.5) AS item_p90_med, approx_percentile(cast(timer_late_ms AS double),0.9) AS timer_late_p90, approx_percentile(cast(entry_to_start_ms AS double),0.5) AS entry_p50, approx_percentile(cast(since_close_start_ms AS double),0.5) AS start_p50, approx_percentile(cast(since_close_fetch_end_ms AS double),0.5) AS end_p50, approx_percentile(cast(since_close_fetch_end_ms AS double),0.9) AS end_p90, approx_percentile(cast(since_close_fetch_end_ms AS double),0.99) AS end_p99, sum(cast(retried AS double))/sum(cast(attempts_total AS double)) AS retry_ratio')
show("按每函数标的数分档的取数耗时", B + ' | SELECT cast(planned AS bigint) AS planned, count(*) AS n, approx_percentile(cast(fetch_ms AS double),0.5) AS fetch_p50, approx_percentile(cast(fetch_ms AS double),0.9) AS fetch_p90, approx_percentile(cast(queue_max_ms AS double),0.5) AS queue_med GROUP BY planned ORDER BY planned LIMIT 20')
show("各函数", B + ' | SELECT function, count(*) AS n, avg(cast(planned AS double)) AS planned, approx_percentile(cast(since_close_fetch_end_ms AS double),0.9) AS end_p90, approx_percentile(cast(item_p90_ms AS double),0.5) AS item_p90 GROUP BY function ORDER BY function LIMIT 20')
show("取数结束时刻分布（收盘后毫秒）", B + ' | SELECT count(*) AS n, count_if(cast(since_close_fetch_end_ms AS double) < 1500) AS lt1500, count_if(cast(since_close_fetch_end_ms AS double) < 2000) AS lt2000, count_if(cast(since_close_fetch_end_ms AS double) < 3000) AS lt3000, count_if(cast(since_close_fetch_end_ms AS double) >= 5000) AS ge5000')
