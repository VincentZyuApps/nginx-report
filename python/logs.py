"""📂 日志文件发现、增量读取、轮转识别与共享解析（singleflight）。"""

import gzip
import io
import os
import re
import threading
import zlib

from config import FILE_CACHE_MB, PARSE_TIMEOUT
from parser import parse_access_line, _idiv

# 匹配 access.log / mc_resource_access.log / foo.access.log 及其 .N / .N.gz 轮转
ACCESS_FILE_RE = re.compile(r"^(.*)\.(access|main)\.log(\.(\d+))?(\.gz)?$")
BARE_ACCESS_RE = re.compile(r"^access\.log(\.(\d+))?(\.gz)?$")
SKIP_FILE_RE = re.compile(r"(^|[._-])error([._-]|$)")


def discover_log_files(log_dir):
    try:
        with os.scandir(log_dir) as it:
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
        from parser import _atoi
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


# ==================== FileSnap：增量解析快照 ====================

class Chunk:
    """不可变记录块：一次增量读取解析出的记录。"""
    __slots__ = ("recs",)

    def __init__(self, recs):
        self.recs = recs


class FileSnap:
    """一个日志文件的解析快照。发布后只读；追加时派生新快照、复用旧 chunk。"""
    __slots__ = ("path", "size", "mtime_ns", "ino", "read_off", "tail",
                 "chunks", "first", "last", "offset", "off_set", "bad", "load_ms", "mem",
                 "off_sum", "off_cnt")

    def __init__(self, path):
        self.path = path
        self.size = 0
        self.mtime_ns = 0
        self.ino = 0
        self.read_off = 0
        self.tail = b""
        self.chunks = []
        self.first = 0
        self.last = 0
        self.offset = 0
        self.off_set = False
        self.bad = 0
        self.load_ms = 0
        self.mem = 256

    def total(self):
        return sum(len(c.recs) for c in self.chunks)

    def records(self):
        for c in self.chunks:
            yield from c.recs


def _stat_id(st):
    return getattr(st, "st_ino", 0)


# ==================== 加载协调 ====================

class _Flight:
    __slots__ = ("event", "done")

    def __init__(self):
        self.event = threading.Event()
        self.done = False


_file_lock = threading.Lock()
_file_cache = {}  # key -> FileSnap（0.4.0 起带字节预算的简化 LRU：超预算淘汰最旧访问）
_lru_order = []   # key 访问顺序，队首最旧
_file_flight_lock = threading.Lock()
_file_flights = {}  # key -> _Flight


def _cache_get(key):
    with _file_lock:
        snap = _file_cache.get(key)
        if snap is not None:
            try:
                _lru_order.remove(key)
            except ValueError:
                pass
            _lru_order.append(key)
        return snap


def _cache_put(key, snap):
    with _file_lock:
        _file_cache[key] = snap
        if key in _lru_order:
            _lru_order.remove(key)
        _lru_order.append(key)
        total = sum(s.mem for s in _file_cache.values())
        while total > FILE_CACHE_MB << 20 and len(_file_cache) > 1:
            oldest = _lru_order.pop(0)
            old = _file_cache.pop(oldest, None)
            if old is not None:
                total -= old.mem


def load_file(log_dir, lf):
    """返回该文件的解析快照；未变化时复用，追加时增量解析（singleflight 合并）。"""
    path = os.path.join(log_dir, lf["filename"])
    try:
        st = os.stat(path)
    except OSError:
        return None
    ino = _stat_id(st)

    snap = _cache_get(lf["key"])
    if snap is not None and snap.ino == ino and st.st_size == snap.read_off:
        return snap

    # 慢路径：singleflight 合并（增量或全量都只允许一个 owner 执行）。
    with _file_flight_lock:
        fl = _file_flights.get(lf["key"])
        owner = fl is None
        if owner:
            fl = _Flight()
            _file_flights[lf["key"]] = fl
    if not owner:
        fl.event.wait(PARSE_TIMEOUT)
        return _cache_get(lf["key"])

    try:
        # owner：重新检查缓存（可能在排队期间已被更新）。
        snap = _cache_get(lf["key"])
        if snap is not None and snap.ino == ino:
            if st.st_size == snap.read_off:
                return snap
            if st.st_size > snap.read_off and not lf["is_gz"] and st.st_size - snap.read_off < (16 << 20):
                new = _append(snap, st, ino)
                if new is not None:
                    _cache_put(lf["key"], new)
                    return new
        new = _parse_full(lf, path, st, ino)
        if new is not None:
            _cache_put(lf["key"], new)
        return new
    finally:
        with _file_flight_lock:
            _file_flights.pop(lf["key"], None)
        fl.event.set()


def _append(snap, st, ino):
    """只读取 read_off 之后的新增字节，产出新快照（旧 chunk 原样复用）。"""
    try:
        with open(snap.path, "rb") as f:
            f.seek(snap.read_off)
            data = f.read(st.st_size - snap.read_off)
    except OSError:
        return None

    new = FileSnap(snap.path)
    new.size, new.mtime_ns, new.ino = st.st_size, st.st_mtime_ns, ino
    buf = snap.tail + data
    recs = []
    first = last = 0
    bad = 0
    off_sum = off_cnt = 0
    consumed = 0
    while buf:
        nl = buf.find(b"\n")
        if nl < 0:
            break
        line, buf = buf[:nl], buf[nl + 1:]
        consumed += nl + 1
        s = line.decode("utf-8", "ignore").rstrip("\r")
        if not s:
            continue
        parsed = parse_access_line(s)
        if not parsed:
            bad += 1
            continue
        ip, ts, cls, host, off = parsed
        recs.append((ip, _idiv(ts, 3600) * 3600, cls, host, off))
        if not first or ts < first:
            first = ts
        if ts > last:
            last = ts
        off_sum += off
        off_cnt += 1

    if consumed == 0:
        return snap  # 没有完整新行
    new.read_off = snap.read_off + consumed
    new.tail = buf
    if first and (not snap.first or first < snap.first):
        new.first = first
    else:
        new.first = snap.first
    new.last = last if last > snap.last else snap.last
    new.bad = snap.bad + bad
    if off_cnt:
        new.off_sum = snap_off_sum(snap) + off_sum
        new.off_cnt = snap_off_cnt(snap) + off_cnt
        new.offset = _idiv(new.off_sum, new.off_cnt)
        new.off_set = True
    else:
        new.offset, new.off_set = snap.offset, snap.off_set
    new.chunks = snap.chunks + [Chunk(recs)]
    new.load_ms = snap.load_ms
    new.mem = snap.mem + (len(recs) * 120 + 256)
    return new


def snap_off_sum(snap):
    return getattr(snap, "off_sum", 0)


def snap_off_cnt(snap):
    return getattr(snap, "off_cnt", 0)


def _parse_full(lf, path, st, ino):
    """全量解析（首次加载、轮转、截断、gz），按 chunk 分段存储。"""
    import time as _time
    t0 = _time.monotonic()
    snap = FileSnap(path)
    recs = []
    off_sum = off_cnt = 0

    def flush():
        if recs:
            snap.chunks.append(Chunk(recs.copy()))
            recs.clear()

    try:
        opener = (gzip.open(path, "rb") if lf["is_gz"] else open(path, "rb"))
        with opener as fh:
            tail = b""
            while True:
                data = fh.read(1 << 20)
                if not data:
                    break
                buf = tail + data
                *lines, tail = buf.split(b"\n")
                for line in lines:
                    s = line.decode("utf-8", "ignore").rstrip("\r")
                    if not s:
                        continue
                    parsed = parse_access_line(s)
                    if not parsed:
                        snap.bad += 1
                        continue
                    ip, ts, cls, host, off = parsed
                    recs.append((ip, _idiv(ts, 3600) * 3600, cls, host, off))
                    if not snap.first or ts < snap.first:
                        snap.first = ts
                    if ts > snap.last:
                        snap.last = ts
                    off_sum += off
                    off_cnt += 1
                    if len(recs) >= 8192:
                        flush()
    except (OSError, EOFError, zlib.error, ValueError) as e:
        print(f"[log] {path}: {e}")
        flush()
    flush()
    if off_cnt:
        snap.offset = _idiv(off_sum, off_cnt)
        snap.off_set = True
    snap.size, snap.mtime_ns, snap.ino = st.st_size, st.st_mtime_ns, ino
    snap.read_off = st.st_size
    snap.tail = tail
    snap.load_ms = int((_time.monotonic() - t0) * 1000)
    snap.mem = snap.total() * 120 + len(snap.tail) + 256
    # 供 _append 累计偏移
    snap.off_sum = off_sum
    snap.off_cnt = off_cnt
    return snap


def data_version(files, log_dir):
    """全部文件已读字节之和，作为轻量数据版本号。"""
    v = 0
    for lf in files:
        s = _cache_get(lf["key"])
        if s is not None:
            v += s.read_off
    return v
