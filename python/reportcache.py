"""🗄️ 报表聚合缓存（对应 Go 的 report.go 缓存层）。"""

import threading
import time

from config import REPORT_CACHE_MB, REPORT_CACHE_TTL

_lock = threading.Lock()
_cache = {}  # key -> (agg, expires)


def report_cache_key(f, start, stop, version):
    """只包含影响聚合口径的参数；页码/主题/字体/排序不参与。"""
    return "\x1f".join((
        str(start), str(stop),
        f["range"], f["from"] or "", f["to"] or "",
        f["service"] or "", f["region"] or "", f["q"] or "",
        str(version),
    ))


def cached_report(key):
    now = time.monotonic()
    with _lock:
        e = _cache.get(key)
        if e is None:
            return None
        agg, expires = e
        if now > expires:
            del _cache[key]
            return None
        return agg


def store_report(key, agg):
    if REPORT_CACHE_MB <= 0 or agg is None:
        return
    now = time.monotonic()
    with _lock:
        # 按条数控制（每条估算 8 MiB 预算），超限淘汰最早过期者。
        max_entries = max(1, (REPORT_CACHE_MB << 20) // (8 << 20))
        while len(_cache) >= max_entries:
            oldest = min(_cache, key=lambda k: _cache[k][1])
            del _cache[oldest]
        _cache[key] = (agg, now + REPORT_CACHE_TTL)
