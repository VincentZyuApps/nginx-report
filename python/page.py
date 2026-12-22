"""📄 页面组装：排序索引缓存、分页与模板数据（对应 Go 的 page.go）。"""

import threading
import time
from functools import cmp_to_key
from urllib.parse import quote_plus, urlencode

from markupsafe import Markup

from config import REPORT_CACHE_TTL
from locations import UNKNOWN_REGION as UNKNOWN_REGION_REF

# ==================== 排序索引缓存 ====================

_sort_lock = threading.Lock()
_sort_index = {}  # key -> (rows, expires)


def sorted_rows(agg, f):
    """返回按 f 排序的行切片；命中排序索引时复用，未命中时排序并登记。

    关键改动：不再原地修改共享 agg["rows"]（0.3.0 会污染其他并发请求）。
    """
    key = agg.get("cache_key", "") + "\x1f" + f["sort"] + "\x1f" + f["order"]
    now = time.monotonic()
    with _sort_lock:
        e = _sort_index.get(key)
        if e is not None and now < e[1]:
            return e[0]
        # 淘汰过期项
        for k in [k for k, v in _sort_index.items() if now >= v[1]]:
            del _sort_index[k]

    rows = _sort_copy(agg["rows"])
    _sort_rows(rows, f)

    with _sort_lock:
        while len(_sort_index) >= 32:
            oldest = min(_sort_index, key=lambda k: _sort_index[k][1])
            del _sort_index[oldest]
        _sort_index[key] = (rows, now + REPORT_CACHE_TTL)
    return rows


def _sort_copy(rows):
    return rows.copy()


def _sort_rows(rows, f):
    is_desc = f["order"] == "desc"

    def less(x, y):
        s = f["sort"]
        if s == "ip":
            if x["ip"] != y["ip"]:
                return (x["ip"] > y["ip"]) if is_desc else (x["ip"] < y["ip"])
            return x["count"] > y["count"]
        if s == "location":
            if x["region"] != y["region"]:
                return (x["region"] > y["region"]) if is_desc else (x["region"] < y["region"])
        elif s == "service":
            if x["service"] != y["service"]:
                return (x["service"] > y["service"]) if is_desc else (x["service"] < y["service"])
        else:
            if x["count"] != y["count"]:
                return (x["count"] > y["count"]) if is_desc else (x["count"] < y["count"])
        return x["ip"] < y["ip"]

    def cmp(x, y):
        if less(x, y):
            return -1
        if less(y, x):
            return 1
        return 0

    rows.sort(key=cmp_to_key(cmp))


# ==================== 通用小工具 ====================

def group_num(n):
    s = str(n if n >= 0 else -n)
    parts = []
    while len(s) > 3:
        parts.insert(0, s[-3:])
        s = s[:-3]
    return ",".join([s] + parts)


def go_text(s):
    """🔤 对齐 html/template 的转义表：额外把 + 转成 &#43;。"""
    s = str(s)
    for a, b in (("&", "&amp;"), ("<", "&lt;"), (">", "&gt;"),
                 ('"', "&#34;"), ("'", "&#39;"), ("+", "&#43;")):
        s = s.replace(a, b)
    return s


def go_href(s):
    """🔗 href="{{.URL ...}}" 是 html/template 的 URL 属性 + htmlEscaper 语境：
    & 转 &amp;、+ 转 &#43;，= 与 %XX 原样保留。返回 Markup 免得模板二次转义。"""
    return Markup(go_text(s))


def go_query_href(s):
    """🔗 html/template 会把 href="/?{{.Q.Encode}}" 的动态段当作单个查询片段转义，
    且使用小写十六位，这里逐字复现，保证两端 href 完全一致。"""
    return re_lower_hex(quote_plus(s, safe=""))


def re_lower_hex(s):
    import re
    return re.sub("%([0-9A-F]{2})", lambda m: m.group(0).lower(), s)


def tz_text(off):
    """把秒级偏移渲染成 UTC+8 / UTC-3 / UTC+5:30。"""
    if off == 0:
        return "UTC"
    sign = "+"
    if off < 0:
        sign = "-"
        off = -off
    h, m = off // 3600, (off % 3600) // 60
    return f"UTC{sign}{h}" if not m else f"UTC{sign}{h}:{m:02d}"


def make_url(q):
    """基于当前查询参数覆盖指定键，空值表示删除该键。

    与 Go 的 (p *PageData) URL(pairs ...string) 同签名：模板里按 "k" "v" 交替传参，
    这样 from/to 这类 Python 关键字也能作为参数名出现。
    """
    def url(*pairs, **overrides):
        v = dict(q)
        args = list(pairs) + [kv for ov in overrides.items() for kv in ov]
        if len(args) % 2:
            raise TypeError("url() 需要成对的键值参数")
        for k, val in zip(args[0::2], args[1::2]):
            val = val if isinstance(val, str) else str(val)
            if val == "":
                v.pop(k, None)
            else:
                v[k] = val
        return go_href("/?" + urlencode(sorted(v.items())))
    return url


def _sorted_counts(m, limit=None):
    """按次数倒序、同次数按名字升序；Go 侧同样只用这两个键排序。"""
    lst = [{"name": k, "count": v, "pct": 0, "href": ""} for k, v in m.items()]
    lst.sort(key=lambda x: (-x["count"], x["name"]))
    if limit is not None and len(lst) > limit:
        lst = lst[:limit]
    return lst


def region_top(a, limit, q):
    m = {}
    for r in a["rows"]:
        k = r["region"]
        if not k:
            if r["status"] == "pending":
                continue
            k = UNKNOWN_REGION_REF
        m[k] = m.get(k, 0) + r["count"]
    lst = _sorted_counts(m, limit)
    top = 1
    for x in lst:
        if x["count"] > top:
            top = x["count"]
    for x in lst:
        x["pct"] = x["count"] * 100 // top
        x["href"] = go_href("/?" + urlencode(sorted(_q_with(q, region=x["name"], page="1").items())))
    return lst


def region_options(a):
    m = {}
    for r in a["rows"]:
        if r["region"]:
            m[r["region"]] = m.get(r["region"], 0) + r["count"]
        elif r["status"] != "pending":
            m[UNKNOWN_REGION_REF] = m.get(UNKNOWN_REGION_REF, 0) + r["count"]
    return _sorted_counts(m, 60)


def service_options(a, q):
    lst = _sorted_counts(a["services"], 60)
    top = 1
    for x in lst:
        if x["count"] > top:
            top = x["count"]
    for x in lst:
        x["pct"] = x["count"] * 100 // top
        x["href"] = go_href("/?" + urlencode(sorted(_q_with(q, service=x["name"], page="1").items())))
    return lst


def _q_with(q, **overrides):
    v = dict(q)
    v.update(overrides)
    return v


def buckets(a, off):
    """跨度 ≤72 小时用小时桶，否则按天聚合。"""
    if not a["first"]:
        return []
    from report import day_start, fmt_time
    hourly = a["last"] - a["first"] <= 72 * 3600
    sums, errs = {}, {}
    for k, v in a["hourly"].items():
        key = k if hourly else day_start(k, off) + off
        sums[key] = sums.get(key, 0) + v
        errs[key] = errs.get(key, 0) + a["hour_err"].get(k, 0)
    order = sorted(sums)
    if len(order) > 240:
        order = order[-240:]
    mx = 1
    for k in order:
        if sums[k] > mx:
            mx = sums[k]
    out = []
    for k in order:
        total, err = sums[k], errs[k]
        h = total * 100 // mx
        if h < 1 and total:
            h = 1
        out.append({
            "key": k, "total": total, "err": err, "h": h,
            "label": fmt_time(k, off, "%H") if hourly else fmt_time(k - off, off, "%m-%d"),
            "sub": fmt_time(k, off, "%m-%d %H时") if hourly else fmt_time(k - off, off, "%Y-%m-%d"),
            "eh": err * 100 // total if total else 0,  # 错误段占自身柱高，而非按最大值归一
            "href": "",
        })
    return out


def bucket_href(f, b, off):
    """点击趋势柱：小时桶落到该小时，天桶落到该天。"""
    from report import fmt_time
    v = {"range": "custom", "sort": f["sort"], "order": f["order"], "font": f["font"],
         "theme": f["theme"], "page": "1", "page_size": str(f["size"])}
    if f["service"] and f["service"] != "all":
        v["service"] = f["service"]
    if f["region"] and f["region"] != "all":
        v["region"] = f["region"]
    if f["q"]:
        v["q"] = f["q"]
    fmt = "%Y-%m-%dT%H" if "时" in b["sub"] else "%Y-%m-%d"
    v["from"] = v["to"] = fmt_time(b["key"], off, fmt) if "时" in b["sub"] else fmt_time(b["key"] - off, off, fmt)
    return go_href("/?" + urlencode(sorted(v.items())))
