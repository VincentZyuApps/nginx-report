"""🌍 IP 属地：SQLite 缓存、地区归一化与后台去重查询队列（对应 Go 的 locations.go/api.go）。"""

import os
import sqlite3
import threading
import time

from config import DB_PATH, LOOKUP_QUEUE_SIZE, LOCATION_CACHE_MB
from cache import LRU
from collections import deque

CACHE_TTL = 30 * 24 * 3600  # IP→属地 缓存有效期
FAIL_TTL = 6 * 3600         # 查询失败冷却
MAX_RETRY = 3               # 单个 IP 最多重试轮数（每轮并发查全部来源）

UNKNOWN_REGION = "未查询"    # 属地分布里没有缓存结果的分组名

query_status = {"total": 0, "done": 0, "running": False, "api": "", "retry": 0, "next_retry": 0}
query_lock = threading.Lock()
cache_lock = threading.Lock()
ip_cache = LRU(LOCATION_CACHE_MB << 20)
_version = 0
_ready = False


def location_version():
    with cache_lock:
        return _version


def _remember(ip, row):
    ip_cache.put(ip, row, 768 + 4 * sum(len(x) for x in row.values() if isinstance(x, str)))


def _changed():
    global _version
    with cache_lock:
        _version += 1

_db_local = threading.local()


def db_conn():
    """🧈 每线程一条 SQLite 连接，后台查询线程与请求线程互不干扰。"""
    c = getattr(_db_local, "conn", None)
    if c is None:
        c = _db_local.conn = sqlite3.connect(DB_PATH)
    return c


def init_db():
    global _ready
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
    _ready = True
    _changed()


def db_get(ip):
    now = int(time.time())
    row = ip_cache.get(ip)
    if row is not None and row['expires'] > now:
        return None if row.get('missing') else row
    if not _ready:
        return None
    with cache_lock:
        data = db_conn().execute("SELECT location, api_source, timestamp, IFNULL(country,''), "
                                 "IFNULL(province,''), IFNULL(isp,''), IFNULL(failed,0) "
                                 "FROM ip_cache WHERE ip=?", (ip,)).fetchone()
        if data:
            loc, api, ts, country, province, isp, failed = data
            expires = (ts or 0) + (FAIL_TTL if failed else CACHE_TTL)
            if now < expires:
                row = dict(location=loc or '', api=api or '', failed=bool(failed), country=country,
                           province=province, isp=isp, expires=expires)
                _remember(ip, row)
                return row
        _remember(ip, dict(missing=True, expires=now+60))
    return None


def db_set(ip, location, api_source):
    global _version
    country, province, isp = normalize_location(location)
    c = db_conn()
    now = int(time.time())
    with cache_lock:
        with c:
            c.execute('INSERT OR REPLACE INTO ip_cache (ip,location,api_source,timestamp,country,province,isp,failed) '
                      'VALUES (?,?,?,?,?,?,?,?)', (ip, location, api_source, now, country, province, isp, not location))
        _remember(ip, dict(location=location, api=api_source, failed=not location, country=country,
                           province=province, isp=isp, expires=now+(CACHE_TTL if location else FAIL_TTL)))
        _version += 1


def db_fail(ip):
    db_set(ip, '', '')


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


# ==================== 后台查询队列（0.4.0：去重 + 有界 + 持续工作线程） ====================

class LookupQueue:
    def __init__(self, cap):
        self.cap = cap
        self._lock = threading.Lock()
        self._cond = threading.Condition(self._lock)
        self._pending = deque()
        self._queued = set()
        self._stopped = False

    def enqueue(self, ips):
        """把未缓存且未在队列中的 IP 加入队尾；返回丢弃数。"""
        dropped = 0
        with self._cond:
            for ip in ips:
                if ip in self._queued or len(self._pending) >= self.cap:
                    dropped += 1
                    continue
                self._queued.add(ip)
                self._pending.append(ip)
                with query_lock:
                    if not query_status['running']:
                        query_status.update(total=0, done=0, running=True, api='')
                    query_status['total'] += 1
            self._cond.notify()
        return dropped

    def take(self):
        with self._cond:
            while not self._pending and not self._stopped:
                self._cond.wait()
            if not self._pending:
                return None
            return self._pending.popleft()

    def finish(self, ip):
        with self._cond, query_lock:
            self._queued.remove(ip)
            query_status['done'] += 1
            query_status.update(running=bool(self._queued), retry=0, next_retry=0)


lookup_queue = LookupQueue(LOOKUP_QUEUE_SIZE)
_lookup_started = False
_lookup_lock = threading.Lock()


def _lookup_worker():
    while True:
        ip = lookup_queue.take()
        if ip is None:
            return
        try:
            _lookup_one(ip)
        except Exception as exc:
            print('lookup failed:', type(exc).__name__)
        finally:
            lookup_queue.finish(ip)
        time.sleep(0.02)


def _lookup_one(ip):
    from api import fetch_location_with_source
    if db_get(ip) is not None:
        return
    for attempt in range(MAX_RETRY):
        loc, api = fetch_location_with_source(ip)
        with query_lock:
            query_status.update(api=api or '', retry=attempt, next_retry=0)
        if loc:
            db_set(ip, loc, api)
            return
        if attempt+1 < MAX_RETRY:
            with query_lock:
                query_status['next_retry'] = 2 ** attempt
            time.sleep(2 ** attempt)
    db_fail(ip)


def start_pending(ips):
    """0.4.0：只把调用方给出的 IP（当前页）放入队列；后台线程常驻去重处理。"""
    global _lookup_started
    with _lookup_lock:
        if not _lookup_started:
            _lookup_started = True
            threading.Thread(target=_lookup_worker, daemon=True, name="lookup").start()
    lookup_queue.enqueue(ips)


def snapshot_query_status():
    with query_lock:
        return dict(query_status)
