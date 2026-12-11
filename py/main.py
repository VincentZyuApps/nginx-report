import gzip
import importlib.metadata
import json
import os
import re
import sqlite3
import threading
import time
import zlib
from datetime import datetime, timedelta, timezone
from functools import cmp_to_key
from urllib.parse import quote_plus, urlencode

import uvicorn
from fastapi import FastAPI, Request
from fastapi.responses import HTMLResponse, Response
from fastapi.staticfiles import StaticFiles
from fastapi.templating import Jinja2Templates
from markupsafe import Markup
from starlette.exceptions import HTTPException as StarletteHTTPException

from api import fetch_location_with_source

# 📦 优先从 uv 项目元数据读取版本，源码直接运行时回退到 pyproject.toml。
try:
    VERSION = importlib.metadata.version("nginx-report-python")
except importlib.metadata.PackageNotFoundError:
    import pathlib
    import tomllib
    VERSION = tomllib.loads(pathlib.Path(__file__).with_name("pyproject.toml").read_text(encoding="utf-8"))["project"]["version"]

# ==================== 配置 ====================

CACHE_TTL = 30 * 24 * 3600  # IP→属地 缓存有效期
FAIL_TTL = 6 * 3600         # 查询失败冷却
MAX_RETRY = 3               # 单个 IP 最多重试轮数（每轮并发查全部来源）

UNKNOWN_REGION = "未查询"    # 属地分布里没有缓存结果的分组名


def env_or(k, def_):
    v = os.environ.get(k)
    return v if v else def_


LOG_DIR = env_or("LOG_DIR", "/var/log/nginx")
DB_PATH = env_or("DB_PATH", "data/data.db")
PORT = int(env_or("PORT", "60418"))
LOOKUP = env_or("LOOKUP", "1") != "0"
TZ_HOURS = env_or("TZ_OFFSET", "")  # 留空则从日志自身的 $time_local 偏移推断

EPOCH = datetime(1970, 1, 1, tzinfo=timezone.utc)

app = FastAPI(version=VERSION)
templates = Jinja2Templates(directory="templates")
# Go 的 html/template 保留模板文件末尾换行，这里对齐，保证两端逐字节可比。
templates.env.keep_trailing_newline = True
app.mount("/static", StaticFiles(directory="static"), "static")


# ==================== 全局状态 ====================

query_status = {"total": 0, "done": 0, "running": False, "api": "", "retry": 0, "next_retry": 0}
query_lock = threading.Lock()
cache_lock = threading.Lock()
ip_cache = {}

_db_local = threading.local()


def db_conn():
    """🧈 每线程一条 SQLite 连接，后台查询线程与请求线程互不干扰。"""
    c = getattr(_db_local, "conn", None)
    if c is None:
        c = _db_local.conn = sqlite3.connect(DB_PATH)
    return c


# ==================== 属地缓存 ====================

def init_db():
    d = os.path.dirname(DB_PATH)
    if d:
        os.makedirs(d, exist_ok=True)
    c = db_conn()
    c.execute("""CREATE TABLE IF NOT EXISTS ip_cache (
        ip TEXT PRIMARY KEY, location TEXT, api_source TEXT, timestamp INTEGER,
        country TEXT, province TEXT, isp TEXT, failed INTEGER DEFAULT 0)""")

    # 旧库缺列时补齐，与 Go 实现保持一致的迁移语义。
    have = {r[1] for r in c.execute("PRAGMA table_info(ip_cache)")}
    for col in ("country TEXT", "province TEXT", "isp TEXT", "failed INTEGER DEFAULT 0"):
        if col.split()[0] not in have:
            c.execute("ALTER TABLE ip_cache ADD COLUMN " + col)
    c.commit()

    backfill_regions()
    load_ip_cache()


def load_ip_cache():
    try:
        rows = db_conn().execute(
            "SELECT ip, location, api_source, timestamp, IFNULL(country,''), "
            "IFNULL(province,''), IFNULL(isp,''), IFNULL(failed,0) FROM ip_cache").fetchall()
    except sqlite3.Error:
        return
    cache = {}
    now = int(time.time())
    for ip, loc, api, ts, country, province, isp, failed in rows:
        if loc is None or api is None or ts is None:
            continue  # Go 把 NULL 扫描进字符串会报错，整行丢弃
        if now - ts > CACHE_TTL:
            continue
        if failed == 1 and now - ts > FAIL_TTL:
            continue  # 失败记录过期后重新排队
        cache[ip] = {"location": loc, "api": api, "failed": failed == 1,
                     "country": country, "province": province, "isp": isp}
    with cache_lock:
        ip_cache.clear()
        ip_cache.update(cache)


def db_get(ip):
    with cache_lock:
        return ip_cache.get(ip)


def db_set(ip, location, api_source):
    country, province, isp = normalize_location(location)
    c = db_conn()
    c.execute("INSERT OR REPLACE INTO ip_cache VALUES (?,?,?,?,?,?,?,0)",
              (ip, location, api_source, int(time.time()), country, province, isp))
    c.commit()
    with cache_lock:
        ip_cache[ip] = {"location": location, "api": api_source, "failed": False,
                        "country": country, "province": province, "isp": isp}


def db_fail(ip):
    c = db_conn()
    c.execute("INSERT OR REPLACE INTO ip_cache VALUES (?,?,?,?,?,?,?,1)",
              (ip, "", "", int(time.time()), "", "", ""))
    c.commit()
    with cache_lock:
        ip_cache[ip] = {"location": "", "api": "", "failed": True,
                        "country": "", "province": "", "isp": ""}


def backfill_regions():
    """复用已缓存的文本属地补齐结构化列，纯字符串处理、不产生网络请求。"""
    try:
        rows = db_conn().execute("SELECT ip, location FROM ip_cache "
                                 "WHERE (country IS NULL OR country='') AND location <> ''").fetchall()
    except sqlite3.Error:
        return
    if not rows:
        return
    c = db_conn()
    n = 0
    for ip, loc in rows:
        country, province, isp = normalize_location(loc)
        try:
            c.execute("UPDATE ip_cache SET country=?, province=?, isp=? WHERE ip=?",
                      (country, province, isp, ip))
            n += 1
        except sqlite3.Error:
            pass
    c.commit()
    if n:
        print(f"已为 {n} 条历史属地补齐结构化字段")


# ==================== 地区归一化 ====================

COUNTRY_LIST = [
    "中国", "美国", "英国", "俄罗斯", "德国", "日本", "韩国", "新加坡", "香港", "澳门", "台湾",
    "法国", "印度", "加拿大", "澳大利亚", "巴西", "荷兰", "爱尔兰", "瑞士", "南非",
    "意大利", "西班牙", "葡萄牙", "奥地利", "比利时", "瑞典", "挪威", "丹麦", "芬兰", "波兰",
    "捷克", "希腊", "土耳其", "泰国", "越南", "马来西亚", "印度尼西亚", "菲律宾", "新西兰",
    "乌克兰", "匈牙利", "罗马尼亚", "保加利亚", "克罗地亚", "塞尔维亚", "爱沙尼亚", "拉脱维亚", "立陶宛",
    "白俄罗斯", "阿塞拜疆", "哈萨克斯坦", "乌兹别克斯坦", "阿联酋", "沙特阿拉伯", "以色列", "伊朗", "伊拉克",
    "卡塔尔", "科威特", "埃及", "尼日利亚", "肯尼亚", "摩洛哥", "墨西哥", "阿根廷", "智利", "哥伦比亚",
    "秘鲁", "委内瑞拉", "巴基斯坦", "孟加拉国", "斯里兰卡", "尼泊尔", "柬埔寨", "缅甸", "老挝", "蒙古",
]

PROVINCE_LIST = [
    "北京", "上海", "天津", "重庆", "广东", "浙江", "江苏", "山东", "河南", "河北",
    "四川", "湖北", "湖南", "福建", "安徽", "辽宁", "吉林", "黑龙江", "山西", "陕西",
    "甘肃", "青海", "台湾", "内蒙古", "广西", "西藏", "宁夏", "新疆", "香港", "澳门",
    "海南", "江西", "贵州", "云南",
]

ISP_KEYWORDS = [
    "电信", "联通", "移动", "铁通", "教育网", "科技网", "广电", "鹏博士", "长城宽带",
    "阿里", "腾讯", "华为", "亚马逊", "谷歌", "微软", "Cloudflare", "Akamai",
]


def normalize_location(text):
    """兼容各来源不一致的文本格式：
    "中国 福建 厦门 [移动]"、"美国弗吉尼亚圣何塞"、"浙江省杭州市"、"北京市北京市 [BGP多线]"。"""
    s = (text or "").strip()
    if not s:
        return "", "", ""
    isp = ""
    i = s.find("[")
    if i >= 0:
        isp = s[i + 1:].strip().removesuffix("]")
        s = s[:i].strip()
    rest = s
    country = ""
    for c in COUNTRY_LIST:
        if rest.startswith(c):
            country = c
            rest = rest[len(c):].strip()
            break
    province = ""
    if country in ("", "中国"):
        for p in PROVINCE_LIST:
            if rest.startswith(p):
                province = p
                if not country:
                    country = "中国"
                break
    if not country and rest:
        # 未命中已知国家：取首个可读片段作为地区键，避免全部堆进"未知"。
        country = rest.split()[0]
    if isp:
        isp = simplify_isp(isp)
    return country, province, isp


def region_key(r):
    """下拉框与地区分布使用的分组键：中国按省，其余按国家。"""
    if r is None:
        return "未知地区"
    if r["country"] == "中国" and r["province"]:
        return r["province"]
    if r["country"]:
        return r["country"]
    if r["province"]:
        return r["province"]
    return "未知地区"


def simplify_isp(s):
    for k in ISP_KEYWORDS:
        if k in s:
            return k
    return s[:15] if len(s) > 15 else s


# ==================== 通用小工具 ====================

def _atoi(s):
    """对齐 Go 的 strconv.Atoi：不接受空串、空白、下划线与小数点。"""
    if not s:
        return None
    body = s[1:] if s[0] in "+-" else s
    return int(s) if body.isascii() and body.isdigit() else None


def _idiv(a, b):
    """Go 的整数除法：向零截断，负数结果与 Python 的 // 不同。"""
    q = abs(a) // abs(b)
    return q if (a >= 0) == (b >= 0) else -q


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


def go_query_href(s):
    """🔗 html/template 会把 href="/?{{.Q.Encode}}" 的动态段当作单个查询片段转义，
    且使用小写十六位，这里逐字复现，保证两端 href 完全一致。"""
    return re.sub("%([0-9A-F]{2})", lambda m: m.group(0).lower(), quote_plus(s, safe=""))


def day_start(ts, off):
    return _idiv(ts + off, 86400) * 86400


def zone(sec):
    return timezone(timedelta(seconds=sec))


def unix(dt):
    """Go time.Time.Unix() 的向下取整语义。"""
    d = dt - EPOCH
    return d.days * 86400 + d.seconds


def fmt_time(ts, off, layout):
    return datetime.fromtimestamp(ts, zone(off)).strftime(layout)


# ==================== 日志文件发现 ====================

# 匹配 access.log / mc_resource_access.log / foo.access.log 及其 .N / .N.gz 轮转
ACCESS_FILE_RE = re.compile(r"^(.*)\.(access|main)\.log(\.(\d+))?(\.gz)?$")
BARE_ACCESS_RE = re.compile(r"^access\.log(\.(\d+))?(\.gz)?$")
SKIP_FILE_RE = re.compile(r"(^|[._-])error([._-]|$)")


def discover_log_files():
    try:
        with os.scandir(LOG_DIR) as it:
            entries = sorted(it, key=lambda e: e.name)
    except OSError:
        return []
    out = []
    for e in entries:
        try:
            if e.is_dir():
                continue
        except OSError:
            continue
        name = e.name
        if SKIP_FILE_RE.search(name):
            continue
        stem, off, is_gz = "", 0, False
        m = BARE_ACCESS_RE.match(name)
        if m:
            off = _atoi(m.group(2)) or 0
            is_gz = m.group(3) == ".gz"
        else:
            m = ACCESS_FILE_RE.match(name)
            if not m:
                continue
            stem = m.group(1)
            off = _atoi(m.group(4)) or 0
            is_gz = m.group(5) == ".gz"
        svc = stem.removesuffix("_").removesuffix("-") if stem else ""
        out.append({
            "key": name,
            "label": name.removesuffix(".gz").removesuffix(f".{off}"),
            "filename": name,
            "service": svc,
            "offset": off,
            "is_gz": is_gz,
        })
    # 主日志在前，随后各服务按名字与轮转序号排序。
    out.sort(key=lambda lf: (lf["service"], lf["offset"]))
    return out


# ==================== 日志解析 ====================

MONTH_NUM = {"Jan": 1, "Feb": 2, "Mar": 3, "Apr": 4, "May": 5, "Jun": 6,
             "Jul": 7, "Aug": 8, "Sep": 9, "Oct": 10, "Nov": 11, "Dec": 12}

IPV4_RE = re.compile(r"^\d{1,3}(\.\d{1,3}){3}$")

file_lock = threading.Lock()
file_cache = {}


def parse_time_local(s):
    """解析 nginx $time_local："11/Dec/2026:00:01:02 +0800"，返回 (unix 秒, 偏移秒)。"""
    if len(s) < 20:
        return None
    dd, mo = _atoi(s[0:2]), MONTH_NUM.get(s[3:6])
    yyyy, hh = _atoi(s[7:11]), _atoi(s[12:14])
    mm, ss = _atoi(s[15:17]), _atoi(s[18:20])
    if dd is None or mo is None or yyyy is None or hh is None or mm is None or ss is None:
        return None
    off = 0
    if len(s) >= 26 and s[20] == " " and s[21] in "+-":
        sh, sm = _atoi(s[22:24]), _atoi(s[24:26])
        if sh is not None and sm is not None:
            off = sh * 3600 + sm * 60
            if s[21] == "-":
                off = -off
    if hh > 23 or mm > 59 or ss > 59 or dd > 31:
        return None
    try:
        dt = datetime(yyyy, mo, dd, hh, mm, ss, tzinfo=zone(off))
    except ValueError:
        return None
    return unix(dt), off


def valid_ip(s):
    if IPV4_RE.match(s):
        for p in s.split("."):
            if len(p) > 1 and p[0] == "0":
                return False
            n = _atoi(p)
            if n is not None and n > 255:
                return False
        return True
    if ":" in s and len(s) <= 45 and not any(c in ' \t"[]%' for c in s):
        for ch in s:
            if not (ch in ":." or "0" <= ch <= "9" or "a" <= ch <= "f" or "A" <= ch <= "F"):
                return False
        return True
    return False


def parse_access_line(line):
    """提取 IP / 时间 / 状态码类别；若行尾带扩展字段 host=xxx 一并取出。"""
    sp = line.find(" ")
    if sp <= 0:
        return None
    cand = line[:sp]
    if not valid_ip(cand):
        return None
    lb = line.find("[")
    if lb < 0 or len(line) < lb + 21:
        return None
    parsed = parse_time_local(line[lb + 1:min(len(line), lb + 27)])
    if not parsed:
        return None
    ts, off = parsed
    cls, host = 0, ""
    q1 = line.find('"')
    if q1 > 0:
        rel = line.find('"', q1 + 1) - (q1 + 1)  # Go 用相对第一段引号的偏移，这里对齐
        if rel > 0:
            fld = line[q1 + 1 + rel + 1:].split()
            if fld:
                n = _atoi(fld[0])
                if n is not None and 99 < n < 600:
                    cls = n // 100
    i = line.rfind(" host=")
    if i >= 0:
        h = line[i + 6:].strip()
        j = h.find(" ")
        if j > 0:
            h = h[:j]
        if len(h) <= 253 and not any(c in '"[ ]' for c in h):
            host = h
    return cand, ts, cls, host, off


def load_file(lf):
    """解析单个日志文件，按 size+mtime 复用缓存。"""
    path = os.path.join(LOG_DIR, lf["filename"])
    try:
        st = os.stat(path)
    except OSError:
        return None
    with file_lock:
        c = file_cache.get(path)
        if c and c["size"] == st.st_size and c["mtime_ns"] == st.st_mtime_ns:
            return c

    t0 = time.monotonic()
    agg = {"path": path, "size": st.st_size, "mtime_ns": st.st_mtime_ns, "recs": [],
           "first": 0, "last": 0, "offset": 0, "bad": 0, "load_ms": 0}
    recs = agg["recs"]
    off_sum = off_cnt = 0
    try:
        opener = (gzip.open(path, "rt", encoding="utf-8", errors="ignore") if lf["is_gz"]
                  else open(path, "rt", encoding="utf-8", errors="ignore", newline=""))
        with opener as fh:
            for line in fh:
                if line.endswith("\n"):
                    line = line[:-1]
                if line.endswith("\r"):
                    line = line[:-1]  # 对齐 bufio.Scanner 的 ScanLines
                if not line:
                    continue
                parsed = parse_access_line(line)
                if not parsed:
                    agg["bad"] += 1
                    continue
                ip, ts, cls, host, off = parsed
                hour = _idiv(ts, 3600) * 3600  # 小时对齐，等价 Go 的 ts - ts%3600
                recs.append((ip, hour, cls, host, off))
                if not agg["first"] or ts < agg["first"]:
                    agg["first"] = ts
                if ts > agg["last"]:
                    agg["last"] = ts
                off_sum += off
                off_cnt += 1
    except (OSError, EOFError, zlib.error, ValueError) as e:
        print(f"[log] {path}: {e}")
    if off_cnt:
        agg["offset"] = _idiv(off_sum, off_cnt)
    agg["load_ms"] = int((time.monotonic() - t0) * 1000)

    with file_lock:
        if len(file_cache) > 96:
            file_cache.clear()
        file_cache[path] = agg
    return agg


# 日志时区：优先环境变量，其次日志自身 $time_local 的偏移，最后退回 UTC+8。
def detect_offset(files):
    h = _atoi(TZ_HOURS)
    if h is not None and -14 <= h <= 14:
        return h * 3600
    for lf in files:
        fa = load_file(lf)
        if fa and fa["offset"]:
            return fa["offset"]
    return 8 * 3600


# ==================== 筛选与时间区间 ====================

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
    b = fmt_time(stop - 1, off, layout)  # 闭区间末点，便于判断是否同一天/同一小时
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


# ==================== 聚合 ====================

def build_agg(files, f, start, stop):
    """扫描范围内的记录，一次产出表格、趋势、状态码与服务分布。"""
    t0 = time.monotonic()
    a = {"rows": [], "hourly": {}, "hour_err": {}, "status": [0] * 6, "services": {},
         "total": 0, "bad": 0, "files": 0, "first": 0, "last": 0, "offset": 0,
         "spend_ms": 0, "scanned": 0}
    q_lower = f["q"].lower()
    with cache_lock:
        cached = dict(ip_cache)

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
        fa = load_file(lf)
        if not fa or not fa["last"]:
            continue
        if fa["last"] < start or fa["first"] >= stop:
            continue
        a["files"] += 1
        if not a["first"] or fa["first"] < a["first"]:
            a["first"] = fa["first"]
        if fa["last"] > a["last"]:
            a["last"] = fa["last"]
        a["bad"] += fa["bad"]
        for ip, hour, cls, host, _off in fa["recs"]:
            if hour < start or hour >= stop:
                continue
            a["scanned"] += 1
            svc = host or lf["service"] or "未标注"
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
                a["hour_err"][hour] = a["hour_err"].get(hour, 0) + 1
            a["status"][cls] += 1
            a["services"][svc] = a["services"].get(svc, 0) + 1

    for r in by_ip.values():
        hit = cached.get(r["ip"])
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
    return a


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
            k = UNKNOWN_REGION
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
            m[UNKNOWN_REGION] = m.get(UNKNOWN_REGION, 0) + r["count"]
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
    hourly = a["last"] - a["first"] <= 72 * 3600
    sums, errs = {}, {}
    for k, v in a["hourly"].items():
        key = k if hourly else day_start(k, off)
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
        t = datetime.fromtimestamp(k, zone(off))
        total, err = sums[k], errs[k]
        h = total * 100 // mx
        if h < 1 and total:
            h = 1
        out.append({
            "key": k, "total": total, "err": err, "h": h,
            "label": t.strftime("%H") if hourly else t.strftime("%m-%d"),
            "sub": t.strftime("%m-%d %H时") if hourly else t.strftime("%Y-%m-%d"),
            "eh": err * 100 // total if total else 0,  # 错误段占自身柱高，而非按最大值归一
            "href": "",
        })
    return out


def bucket_href(f, b, off):
    """点击趋势柱：小时桶落到该小时，天桶落到该天。"""
    v = {"range": "custom", "sort": f["sort"], "order": f["order"], "font": f["font"],
         "theme": f["theme"], "page": "1", "page_size": str(f["size"])}
    if f["service"] and f["service"] != "all":
        v["service"] = f["service"]
    if f["region"] and f["region"] != "all":
        v["region"] = f["region"]
    if f["q"]:
        v["q"] = f["q"]
    fmt = "%Y-%m-%dT%H" if "时" in b["sub"] else "%Y-%m-%d"
    v["from"] = v["to"] = fmt_time(b["key"], off, fmt)
    return go_href("/?" + urlencode(sorted(v.items())))


# ==================== 页面 ====================

def go_href(s):
    """🔗 href="{{.URL ...}}" 是 html/template 的 URL 属性 + htmlEscaper 语境：
    & 转 &amp;、+ 转 &#43;，= 与 %XX 原样保留。返回 Markup 免得模板二次转义。"""
    return Markup(go_text(s))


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


def sort_rows(rows, f):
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


def render_index(request):
    params = request.query_params
    get = lambda k, d="": params[k] if k in params else d
    f = {
        "range": get("range", "7d"),
        "from": get("from"),
        "to": get("to"),
        "service": get("service"),
        "region": get("region"),
        "q": get("q").strip(),
        "sort": get("sort", "count"),
        "order": get("order", "desc"),
        "font": get("font", "enabled"),
        "theme": get("theme", "system"),
    }
    f["page"] = _atoi(get("page", "1")) or 0
    if f["page"] < 1:
        f["page"] = 1
    f["size"] = _atoi(get("page_size", "100")) or 0
    if f["size"] not in (25, 50, 100, 200, 500, 1000):
        f["size"] = 100
    if f["range"] not in ("today", "yesterday", "3d", "7d", "14d", "30d", "all", "custom"):
        f["range"] = "7d"
    if f["range"] == "custom" and not f["from"] and not f["to"]:
        f["range"] = "7d"

    files = discover_log_files()
    off = detect_offset(files)
    start, stop, range_label = resolve_range(f, off)
    agg = build_agg(files, f, start, stop)

    sort_rows(agg["rows"], f)

    total = len(agg["rows"])
    pages = (total + f["size"] - 1) // f["size"]
    if pages < 1:
        pages = 1
    if f["page"] > pages:
        f["page"] = pages
    first = (f["page"] - 1) * f["size"]
    if first > total:
        first = total
    view = agg["rows"][first:first + f["size"]]

    pending = sum(1 for r in view if r["status"] == "pending")
    if pending and LOOKUP:
        start_pending(agg["rows"])

    coverage = "无可用日志"
    if agg["first"]:
        cover_fmt = "%Y-%m-%d %H:%M"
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

    with query_lock:
        qs = dict(query_status)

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


def start_pending(rows):
    with query_lock:
        if query_status["running"]:
            return
    ips = [r["ip"] for r in rows if r["status"] == "pending"]
    if not ips:
        return
    threading.Thread(target=query_ips_background, args=(ips,), daemon=True).start()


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


# ==================== 路由 ====================

@app.get("/", response_class=HTMLResponse)
def index(request: Request):
    return templates.TemplateResponse(request, "index.html", render_index(request))


@app.get("/partial", response_class=HTMLResponse)
def partial(request: Request):
    return templates.TemplateResponse(request, "main.html", render_index(request))


@app.get("/status")
def status():
    with query_lock:
        return go_json(dict(query_status))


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


# ==================== 后台查询 ====================

def query_ips_background(ips):
    global query_status
    with query_lock:
        if query_status["running"]:
            return
        query_status = {"total": len(ips), "done": 0, "running": True, "api": "", "retry": 0, "next_retry": 0}

    for idx, ip in enumerate(ips):
        r = db_get(ip)
        if r is not None and (r["location"] or r["failed"]):
            with query_lock:
                query_status["done"] = idx + 1
            continue
        delay = 1
        loc, api = "", ""
        for attempt in range(MAX_RETRY):
            loc, api = fetch_location_with_source(ip)
            with query_lock:
                if api:
                    query_status["api"] = api
                query_status["retry"] = attempt
                query_status["next_retry"] = 0
            if loc:
                break
            with query_lock:
                query_status["next_retry"] = delay
            time.sleep(delay)
            if delay < 8:
                delay *= 2
        if loc:
            db_set(ip, loc, api)
        else:
            db_fail(ip)
        with query_lock:
            query_status["done"] = idx + 1
        time.sleep(0.02)

    with query_lock:
        query_status["running"] = False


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
    print(f"nginx-report {VERSION} on :{PORT} (log_dir={LOG_DIR} db={DB_PATH} lookup={LOOKUP})")
    uvicorn.run(app, host="0.0.0.0", port=PORT)
