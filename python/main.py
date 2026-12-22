"""🚀 nginx-report Python Edition 入口：路由、渲染与启动（对应 Go 的 main.go）。

0.4.0 架构：config/version/parser/logs/cache/work/report/page/locations/api 各司其职。
"""

import json
import os
from urllib.parse import urlencode

import uvicorn
from fastapi import FastAPI, Request
from fastapi.responses import HTMLResponse, Response
from fastapi.staticfiles import StaticFiles
from fastapi.templating import Jinja2Templates
from markupsafe import Markup
from starlette.exceptions import HTTPException as StarletteHTTPException

from api import fetch_location_with_source  # noqa: F401  保持与 Go 的 api.go 对称导入
from config import (DB_PATH, LOG_DIR, LOOKUP, PORT, QUEUE_TIMEOUT, REPORT_QUEUE_SIZE,
                    REPORT_TIMEOUT, REPORT_WORKERS)
from locations import (cache_entries, db_get, init_db, lookup_queue,
                       region_key, snapshot_query_status, start_pending)
from logs import discover_log_files
from page import (bucket_href, buckets, go_query_href, go_text, group_num,
                  make_url, region_options, region_top, service_options,
                  sorted_rows, tz_text)
from report import build_agg, detect_offset, resolve_range
from version import VERSION
from work import BusyError, CanceledError, Sem, TimeoutError_, WorkCtx, report_sem

app = FastAPI(version=VERSION)
templates = Jinja2Templates(directory="templates")# Go 的 html/template 保留模板文件末尾换行，这里对齐，保证两端逐字节可比。
templates.env.keep_trailing_newline = True
app.mount("/static", StaticFiles(directory="static"), "static")

# 排队等待信号量：与计算信号量分离，等待阶段响应取消。
_queue_sem = Sem(REPORT_QUEUE_SIZE * 64, REPORT_QUEUE_SIZE * 64)  # 宽松占位：实际限流靠 report_sem


# ==================== 模板函数 ====================

# num/itoa 对齐 Go 的模板函数，nfmt 返回 template.HTML 等价物（不再转义）。
templates.env.globals.update(
    nfmt=lambda n: Markup(group_num(n)),
    num=group_num,
    itoa=str,
)


def go_escape(v):
    """|go 过滤器：逐字复现 html/template 的 htmlEscaper。

    Jinja 默认转义覆盖 & < > ' "，Go 还额外转义 + （例如 UTC+8 变成 UTC&#43;8）；
    模板里所有来自查询参数或日志数据的插值都要过这道过滤，两端才能逐字节对齐。
    已经是 Markup 的值（Go 侧 template.HTML 的等价物）原样放行，避免二次转义。
    """
    if isinstance(v, Markup):
        return v
    if v is True:
        return Markup("true")
    if v is False:
        return Markup("false")
    return Markup(go_text("" if v is None else v))


templates.env.filters["go"] = go_escape


# ==================== 渲染 ====================

def _get_q(params, key, default=""):
    return params[key] if key in params else default


def render_index(request: Request):
    params = request.query_params
    f = {
        "range": _get_q(params, "range", "7d"),
        "from": _get_q(params, "from"),
        "to": _get_q(params, "to"),
        "service": _get_q(params, "service"),
        "region": _get_q(params, "region"),
        "q": _get_q(params, "q").strip(),
        "sort": _get_q(params, "sort", "count"),
        "order": _get_q(params, "order", "desc"),
        "font": _get_q(params, "font", "enabled"),
        "theme": _get_q(params, "theme", "system"),
    }
    from parser import _atoi
    f["page"] = _atoi(_get_q(params, "page", "1")) or 0
    if f["page"] < 1:
        f["page"] = 1
    f["size"] = _atoi(_get_q(params, "page_size", "100")) or 0
    if f["size"] not in (25, 50, 100, 200, 500, 1000):
        f["size"] = 100
    if f["range"] not in ("today", "yesterday", "3d", "7d", "14d", "30d", "all", "custom"):
        f["range"] = "7d"
    if f["range"] == "custom" and not f["from"] and not f["to"]:
        f["range"] = "7d"

    files = discover_log_files(LOG_DIR)
    off = detect_offset(files, LOG_DIR)
    start, stop, range_label = resolve_range(f, off)

    # 0.4.0：有界并发 + 超时；过载/取消时降级为繁忙页。
    ctx = WorkCtx(REPORT_TIMEOUT)
    try:
        report_sem.acquire(QUEUE_TIMEOUT, ctx)
    except (BusyError, TimeoutError_, CanceledError):
        return _busy_page(f, params)
    try:
        agg = build_agg(LOG_DIR, files, f, start, stop, ctx)
    except (CanceledError, TimeoutError_):
        return _busy_page(f, params)
    finally:
        report_sem.release()
    if agg is None:
        return _busy_page(f, params)

    rows = sorted_rows(agg, f)

    total = len(rows)
    pages = (total + f["size"] - 1) // f["size"]
    if pages < 1:
        pages = 1
    if f["page"] > pages:
        f["page"] = pages
    first = (f["page"] - 1) * f["size"]
    if first > total:
        first = total
    view = rows[first:first + f["size"]]

    # 0.4.0：只把当前页的待查询 IP 交给后台队列。
    pending = sum(1 for r in view if r["status"] == "pending")
    if pending and LOOKUP:
        start_pending([r["ip"] for r in view if r["status"] == "pending"])

    coverage = "无可用日志"
    if agg["first"]:
        cover_fmt = "%Y-%m-%d %H:%M"
        from report import fmt_time
        coverage = fmt_time(agg["first"], off, cover_fmt) + " ~ " + fmt_time(agg["last"], off, cover_fmt)

    q = {k: params[k] for k in params}
    q.update({"range": f["range"], "sort": f["sort"], "order": f["order"], "page": str(f["page"]),
              "page_size": str(f["size"]), "font": f["font"], "theme": f["theme"]})
    for k in ("service", "region", "q", "from", "to"):
        if f[k]:
            q[k] = f[k]
        else:
            q.pop(k, None)
    q_encoded = urlencode(sorted(q.items()))

    bs = buckets(agg, off)
    max_bucket = 1
    for b in bs:
        if b["total"] > max_bucket:
            max_bucket = b["total"]
    for b in bs:
        b["href"] = bucket_href(f, b, off)

    lo, hi = f["page"] - 2, f["page"] + 2
    if hi - lo < 4:
        hi = lo + 4
    if lo < 1:
        hi += 1 - lo
        lo = 1
    if hi > pages:
        lo -= hi - pages
        hi = pages
    if lo < 1:
        lo = 1
    window = list(range(lo, hi + 1))

    url = make_url(q)

    def sort_url(col):
        order = "desc" if f["sort"] == col and f["order"] == "asc" else "asc"
        return url(sort=col, order=order, page="1")

    def arrow(col):
        if f["sort"] != col:
            return "↕"
        return "↓" if f["order"] == "desc" else "↑"

    qs = snapshot_query_status()

    return {
        "agg": agg,
        "rows": view,
        "total_rows": total,
        "pages": pages,
        "f": f,
        "q": q,
        "q_encoded": q_encoded,
        "q_href": Markup("/?" + go_query_href(q_encoded)),  # html/template 把 /? 后的动态段整段按查询片段转义
        "log_files": files,
        "tz_off": off,
        "tz_label": Markup(go_text(tz_text(off))),
        "range_label": range_label,
        "coverage": coverage,
        "buckets": bs,
        "region_top": region_top(agg, 8, q),
        "region_ops": region_options(agg),
        "service_ops": service_options(agg, q),
        "running": qs["running"],
        "qs": qs,
        "version": VERSION,
        "pending": pending,
        "max_bucket": max_bucket,
        "has_prev": f["page"] > 1,
        "has_next": f["page"] < pages,
        "prev_page": f["page"] - 1,
        "next_page": f["page"] + 1,
        "page_window": window,
        "show_jump": pages > 8,
        "url": url,
        "sort_url": sort_url,
        "arrow": arrow,
    }


def _busy_page(f, params):
    """过载或取消时的降级页：保留筛选参数，提示稍后重试。"""
    q = {k: params[k] for k in params}
    return {
        "agg": {"rows": [], "hourly": {}, "hour_err": {}, "status": [0] * 6,
                "services": {}, "total": 0, "bad": 0, "files": 0, "first": 0,
                "last": 0, "spend_ms": 0, "scanned": 0},
        "rows": [],
        "total_rows": 0,
        "pages": 1,
        "f": f,
        "q": q,
        "q_encoded": "",
        "q_href": Markup("/?"),
        "log_files": [],
        "tz_off": 8 * 3600,
        "tz_label": Markup("UTC+8"),
        "range_label": "服务器繁忙",
        "coverage": "当前计算资源紧张，请稍后刷新重试",
        "buckets": [],
        "region_top": [],
        "region_ops": [],
        "service_ops": [],
        "running": False,
        "qs": snapshot_query_status(),
        "version": VERSION,
        "pending": 0,
        "max_bucket": 1,
        "has_prev": False,
        "has_next": False,
        "prev_page": 1,
        "next_page": 1,
        "page_window": [1],
        "show_jump": False,
        "url": make_url(q),
        "sort_url": lambda col: "/?",
        "arrow": lambda col: "↕",
    }


# ==================== 路由 ====================

@app.get("/", response_class=HTMLResponse)
def index(request: Request):
    return templates.TemplateResponse(request, "index.html", render_index(request))


@app.get("/partial", response_class=HTMLResponse)
def partial(request: Request):
    return templates.TemplateResponse(request, "main.html", render_index(request))


@app.get("/status")
def status():
    return go_json(snapshot_query_status())


@app.get("/locations")
def locations(request: Request):
    result = {}
    for ip in (params_first(request, "ips") or "").split(","):
        ip = ip.strip()
        if not ip:
            continue
        # 每个请求的 IP 都要有回话，否则前端会一直轮询未命中的地址。
        r = db_get(ip)
        if r is not None and r["failed"]:
            result[ip] = {"api_source": r["api"], "location": "查询失败", "status": "failed"}
        elif r is not None and r["location"]:
            result[ip] = {"api_source": r["api"], "location": r["location"],
                          "region": region_key(r), "status": "done"}
        elif not LOOKUP:
            result[ip] = {"location": "未启用查询", "status": "off"}
        else:
            result[ip] = {"status": "pending"}
    return go_json(result, sort_keys=True)


def params_first(request, key):
    v = request.query_params.getlist(key)
    return v[0] if v else None


def go_json(data, sort_keys=False):
    """🧾 与 Go encoding/json 一致的紧凑输出：无多余空格、键序稳定。"""
    return Response(json.dumps(data, ensure_ascii=False, separators=(",", ":"), sort_keys=sort_keys),
                    media_type="application/json; charset=utf-8")


@app.middleware("http")
async def static_cache_headers(request, call_next):
    """📦 静态资源给一天强缓存，与 Go 实现一致。"""
    response = await call_next(request)
    if request.url.path.startswith("/static/"):
        response.headers["Cache-Control"] = "public, max-age=86400"
    return response


@app.exception_handler(StarletteHTTPException)
async def go_style_http_error(request: Request, exc: StarletteHTTPException):
    """🚫 对齐 gin 的错误响应，免得 404 页面两边结构不同。

    * 未注册路径：gin 的 NoRoute 给 `text/plain` + "404 page not found"（无 charset）。
    * /static/ 找不到文件：gin 走 http.FileServer，空 body、不下发 Content-Type。
    * 方法不匹配：gin 一律 404，FastAPI 给 405，这里保留 405 语义但统一响应体格式。
    """
    if exc.status_code == 404 and request.url.path.startswith("/static/"):
        return Response(status_code=404, headers={"content-length": "0"})
    body = "404 page not found" if exc.status_code == 404 else f"{exc.status_code} {exc.detail}"
    return Response(content=body, status_code=exc.status_code,
                    headers={"content-type": "text/plain"})


# ==================== main ====================

if __name__ == "__main__":
    init_db()
    print(f"nginx-report {VERSION} on :{PORT} (log_dir={LOG_DIR} db={DB_PATH} lookup={LOOKUP} "
          f"workers={REPORT_WORKERS} queue={REPORT_QUEUE_SIZE} fileCacheMB={os.getenv('FILE_CACHE_MB', '96')})")
    uvicorn.run(app, host="0.0.0.0", port=PORT)
