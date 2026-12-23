"""📄 页面组装：排序索引缓存、分页与模板数据（对应 Go 的 page.go）。"""

import heapq
from urllib.parse import urlencode

from markupsafe import Markup

from config import SORT_CACHE_MB
from cache import LRU
from locations import UNKNOWN_REGION as UNKNOWN_REGION_REF

# ==================== 排序索引缓存 ====================

_sort_index = LRU(SORT_CACHE_MB << 20)


def sorted_rows(agg, f, start, end, ctx):
    field, desc = f['sort'], f['order'] == 'desc'
    key = agg['cache_key'], field, desc
    indices = _sort_index.get(key)
    rows = agg['rows']
    if indices is None or len(indices) < end:
        def rank(i):
            if i % 1024 == 0:
                ctx.check()
            r = rows[i]
            return (-r['count'] if desc else r['count'], r['ip'])

        ids = range(len(rows))
        if field in ('ip', 'location', 'service'):
            attr = 'region' if field == 'location' else field
            indices = list(ids)
            if field != 'ip':
                indices.sort(key=lambda i: rows[i]['ip'])
            indices.sort(key=lambda i: rows[i][attr], reverse=desc)
        elif not start and end * 8 < len(rows):
            indices = heapq.nsmallest(2 * end, ids, key=rank)
        else:
            indices = sorted(ids, key=rank)
        ctx.check()
        _sort_index.put(key, indices, 256 + len(indices)*40 + len(field)*4)
    return [rows[i] for i in indices[start:end]]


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
