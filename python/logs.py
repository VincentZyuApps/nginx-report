"""Immutable file snapshots. Re-read the incomplete suffix on the next append."""
import gzip
import itertools
import os
import re
import zlib
from dataclasses import dataclass, replace
from cache import LRU
from config import FILE_CACHE_MB, PARSE_TIMEOUT, PARSE_WORKERS, REPORT_WORKERS, SNAPSHOT_LIMIT
from parser import parse_access_line
from work import FlightGroup, Sem, WorkCtx, BusyError

NAME = re.compile(r'(?:(.+)[._-](?:access|main)|access)\.log(?:\.(\d+))?(\.gz)?')
SKIP = re.compile(r'(^|[._-])error([._-]|$)')
_files = LRU(FILE_CACHE_MB << 20)
_group = FlightGroup()
_slots = Sem(PARSE_WORKERS, REPORT_WORKERS)
_versions = itertools.count(1)


def discover_log_files(log_dir):
    try:
        with os.scandir(log_dir) as entries:
            names = sorted(e.name for e in entries if e.is_file())
    except OSError:
        return []
    files = []
    for name in names:
        m = NAME.fullmatch(name)
        if m and not SKIP.search(name):
            service, number, gz = m.groups()
            files.append(dict(key=os.path.abspath(os.path.join(log_dir, name)), filename=name,
                              label=name.removesuffix('.gz').removesuffix('.'+(number or '')),
                              service=service or '', offset=int(number or 0), is_gz=bool(gz)))
    return sorted(files, key=lambda f: (f['service'], f['offset']))


@dataclass(slots=True)
class FileSnap:
    info: os.stat_result
    generation: int = 0
    chunks: tuple = ()
    boundary: bytes = b''
    read_off: int = 0
    first: int = 0
    last: int = 0
    off_set: bool = False
    offset: int = 0
    bad: int = 0
    mem: int = 768

    def records(self):
        return itertools.chain.from_iterable(self.chunks)

    def total(self):
        return sum(map(len, self.chunks))


def _boundary(f, pos):
    f.seek(0)
    head = f.read(min(pos, 128))
    f.seek(max(0, pos-128))
    return head + f.read(min(pos, 128))


def _scan(f, snap, compressed, ctx):
    pool = {}
    chunks = list(snap.chunks)
    batch = []

    def intern(s):
        if not s:
            return s
        if s in pool:
            return pool[s]
        if len(pool) < 65536:
            pool[s] = s
        snap.mem += 80 + 4*len(s)
        return s

    def flush():
        if not batch:
            return
        prefix = chunks.pop() if chunks and len(chunks[-1]) < 256 else ()
        chunks.append(prefix + tuple(batch))
        snap.mem += 192*len(batch) + (0 if prefix else 80)
        if snap.mem > SNAPSHOT_LIMIT:
            raise BusyError('file exceeds snapshot budget')
        batch.clear()

    while compressed or snap.read_off < snap.info.st_size:
        ctx.check()
        limit = (1 << 20) + 1
        raw = f.readline(limit if compressed else min(limit, snap.info.st_size-snap.read_off))
        if len(raw) == limit:
            raise BusyError('oversize log line')
        if not raw:
            if not compressed:
                raise EOFError()
            break
        if not compressed and not raw.endswith(b'\n'):
            break
        snap.read_off += len(raw)
        line = raw.rstrip(b'\r\n').decode('utf-8', 'replace')
        if not line:
            continue
        parsed = parse_access_line(line)
        if not parsed:
            snap.bad += 1
            continue
        ip, ts, status, host, off = parsed
        if not snap.off_set or ts < snap.first:
            snap.first = ts
        if not snap.off_set or ts >= snap.last:
            snap.last, snap.offset = ts, off
        snap.off_set = True
        batch.append((intern(ip), ts, status, intern(host)))
        if len(batch) == 4096:
            flush()
    flush()
    snap.chunks = tuple(chunks)


def load_file(log_dir, lf, parent=None):
    path = os.path.abspath(os.path.join(log_dir, lf['filename']))
    ctx = WorkCtx(PARSE_TIMEOUT, parent)

    def read():
        with open(path, 'rb') as f:
            st = os.fstat(f.fileno())
            old = _files.get(path)
            snap = FileSnap(st)
            if old and os.path.samestat(old.info, st) and old.boundary == _boundary(f, old.read_off):
                if old.info.st_size == st.st_size and old.info.st_mtime_ns == st.st_mtime_ns:
                    return old
                if not lf['is_gz'] and old.info.st_size < st.st_size:
                    snap = replace(old, info=st)
            _slots.acquire(PARSE_TIMEOUT, ctx)
            try:
                f.seek(snap.read_off)
                if lf['is_gz']:
                    with gzip.GzipFile(fileobj=f) as z:
                        _scan(z, snap, True, ctx)
                    snap.read_off = st.st_size
                else:
                    _scan(f, snap, False, ctx)
            finally:
                _slots.release()
            end = os.fstat(f.fileno())
            if end.st_size < st.st_size or (end.st_size == st.st_size and end.st_mtime_ns != st.st_mtime_ns):
                raise BusyError('log changed during scan')
            ctx.check()
            snap.boundary = _boundary(f, snap.read_off)
            snap.generation = next(_versions)
            _files.put(path, snap, snap.mem)
            return snap

    try:
        return _group.run(path, ctx, read)
    except (OSError, EOFError, zlib.error) as exc:
        raise BusyError('failed to read log') from exc
