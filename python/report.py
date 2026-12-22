"""📊 报表聚合：筛选、时间范围与统计（对应 Go 的 report.go）。"""

import time
from datetime import datetime, timedelta, timezone

from config import LOOKUP, TZ_HOURS
from locations import cache_entries, db_get, region_key, UNKNOWN_REGION
from logs import load_file, data_version
from parser import _atoi, _idiv
from reportcache import report_cache_key, cached_report, store_report

EPOCH = datetime(1970, 1, 1, tzinfo=timezone.utc)


def zone(sec):
    return timezone(timedelta(seconds=sec))


def unix(dt):
    """Go time.Time.Unix() 的向下取整语义。"""
    d = dt - EPOCH
    return d.days * 86400 + d.seconds


def fmt_time(ts, off, layout):
    return datetime.fromtimestamp(ts, zone(off)).strftime(layout)


def day_start(ts, off):
    """0.4.0 修复：本地自然日边界需转换回 unix（0.3.0 缺少 -off 回转）。"""
    return _idiv(ts + off, 86400) * 86400 - off


def parse_date(s, off):
    """接受 "2026-12-11"（整天）与 "2026-12-11T14"（整小时），返回 [起, 止)。"""
    if not s:
        return None
    for layout, span in (("%Y-%m-%dT%H", 3600), ("%Y-%m-%d", 86400)):
        try:
            naive = datetime.strptime(s, layout)
        except ValueError:
            continue
        st = unix(naive.replace(tzinfo=timezone.utc)) - off
        return st, st + span
    return None


def range_text(start, stop, off, f):
    """把自定义区间渲染成可读标签，小时精度和整天精度分开处理。"""
    hourly = "T" in f["from"] or "T" in f["to"]
    layout = "%Y-%m-%d %H时" if hourly else "%Y-%m-%d"
    short = "%m-%d %H时" if hourly else "%m-%d"
    a = fmt_time(start, off, layout)
    b = fmt_time(stop - 1, off, layout)
    if not f["from"] and f["to"]:
        return "最早 → " + b
    if not f["to"] and f["from"]:
        return a + " → 最新"
    if a == b:
        return fmt_time(stop - 1, off, short)
    return fmt_time(start, off, short) + " → " + fmt_time(stop - 1, off, short)


def resolve_range(f, off):
    """统一成半开区间 [from, to)，边界按日志时区计算。"""
    day = lambda n: day_start(int(time.time()), off) + n * 86400
    r = f["range"]
    if r == "today":
        return day(0), day(1), "今天"
    if r == "yesterday":
        return day(-1), day(0), "昨天"
    if r == "3d":
        return day(-2), day(1), "近 3 天"
    if r == "7d":
        return day(-6), day(1), "近 7 天"
    if r == "14d":
        return day(-13), day(1), "近 14 天"
    if r == "30d":
        return day(-29), day(1), "近 30 天"
    if r == "all":
        return 0, 1 << 61, "全部日志"
    if r == "custom":
        a, b = parse_date(f["from"], off), parse_date(f["to"], off)
        if not a and not b:
            return day(-6), day(1), "近 7 天"
        start = a[0] if a else 0
        stop = b[1] if b else day(1)
        if stop <= start:
            start, stop = stop, start
        if stop <= start:
            stop = start + 1
        return start, stop, range_text(start, stop, off, f)
    return day(-6), day(1), "近 7 天"


def detect_offset(files, log_dir):
    """日志时区：优先环境变量，其次日志自身 $time_local 的偏移，最后退回 UTC+8。"""
    h = _atoi(TZ_HOURS)
    if h is not None and -14 <= h <= 14:
        return h * 3600
    for lf in files:
        fa = load_file(log_dir, lf)
        if fa and fa.off_set and fa.offset:
            return fa.offset
    return 8 * 3600


def build_agg(log_dir, files, f, start, stop, ctx=None):
    """扫描范围内的记录，一次产出表格、趋势、状态码与服务分布。

    0.4.0：命中报表缓存直接复用；未命中时聚合并在成功后写入缓存。
    ctx 用于请求取消/超时检查；取消时不写缓存。
    """
    version = data_version(files, log_dir)
    key = report_cache_key(f, start, stop, version)
    hit = cached_report(key)
    if hit is not None:
        return hit

    t0 = time.monotonic()
    a = {"rows": [], "hourly": {}, "hour_err": {}, "status": [0] * 6, "services": {},
         "total": 0, "bad": 0, "files": 0, "first": 0, "last": 0, "offset": 0,
         "spend_ms": 0, "scanned": 0}
    q_lower = f["q"].lower()
    with cache_entries() as cached_ctx:
        cached = cached_ctx

    # 地区/关键词筛选先折成允许的 IP 集合，让卡片、图表、表格口径一致。
    allowed = set()
    need_allow = (f["region"] and f["region"] != "all") or q_lower != ""
    if need_allow:
        for ip, r in cached.items():
            if r is None:
                continue
            if f["region"] and f["region"] != "all":
                rk = region_key(r)
                if f["region"] == UNKNOWN_REGION:
                    if rk:
                        continue
                elif rk != f["region"]:
                    continue
            if q_lower and q_lower not in \
                    f'{r["location"]} {r["country"]} {r["province"]} {r["isp"]}'.lower():
                continue
            allowed.add(ip)

    by_ip = {}

    for lf in files:
        if ctx is not None:
            ctx.check()
        fa = load_file(log_dir, lf)
        if not fa or not fa.last:
            continue
        if fa.last < start or fa.first >= stop:
            continue
        a["files"] += 1
        if not a["first"] or fa.first < a["first"]:
            a["first"] = fa.first
        if fa.last > a["last"]:
            a["last"] = fa.last
        a["bad"] += fa.bad
        svc_file = lf["service"]
        hour_err = {}
        for ip, hour, cls, host, _off in fa.records():
            if hour < start or hour >= stop:
                continue
            a["scanned"] += 1
            svc = host or svc_file or "未标注"
            if f["service"] and f["service"] != "all" and f["service"] != svc:
                continue
            if need_allow:
                in_set = ip in allowed
                if not in_set and f["region"] == UNKNOWN_REGION and cached.get(ip) is None:
                    in_set = True  # 完全没有缓存行的 IP 也属于"未查询"
                if not in_set and q_lower and q_lower in ip.lower():
                    in_set = True
                if not in_set:
                    continue
            r = by_ip.get(ip)
            if r is None:
                r = {"ip": ip, "count": 0, "status": "", "location": "", "api_src": "",
                     "region": "", "country": "", "province": "", "isp": "",
                     "service": "", "services": {}, "bar_pct": 0}
                by_ip[ip] = r
                a["rows"].append(r)
            r["count"] += 1
            r["services"][svc] = r["services"].get(svc, 0) + 1
            a["total"] += 1
            a["hourly"][hour] = a["hourly"].get(hour, 0) + 1
            if cls in (4, 5):
                hour_err[hour] = hour_err.get(hour, 0) + 1
            a["status"][cls] += 1
            a["services"][svc] = a["services"].get(svc, 0) + 1
        for h, n in hour_err.items():
            a["hour_err"][h] = a["hour_err"].get(h, 0) + n

    for r in by_ip.values():
        hit = db_get(r["ip"])
        if hit is not None:
            r["api_src"] = hit["api"]
            r["country"] = hit["country"]
            r["province"] = hit["province"]
            r["isp"] = hit["isp"]
            if hit["failed"]:
                r["status"] = "failed"
                r["location"] = "查询失败"
            else:
                r["status"] = "done"
                r["location"] = hit["location"]
                r["region"] = region_key(hit)
        if not r["status"]:
            if LOOKUP:
                r["status"] = "pending"
            else:
                r["status"] = "off"
                r["location"] = "未启用查询"
        elif r["status"] == "failed":
            r["location"] = "查询失败"
        if len(r["services"]) == 1:
            r["service"] = next(iter(r["services"]))
        elif len(r["services"]) > 1:
            r["service"] = "多服务"
        else:
            r["service"] = "未标注"

    top = 0
    for r in a["rows"]:
        if r["count"] > top:
            top = r["count"]
    if not top:
        top = 1
    for r in a["rows"]:
        r["bar_pct"] = r["count"] * 100 // top

    a["spend_ms"] = int((time.monotonic() - t0) * 1000)
    a["cache_key"] = key
    store_report(key, a)
    return a
