"""0.4.0 冒烟测试：与 Go smoke_test.go 相同场景的 Python 对等验证。"""

import os
import sys
import threading
import time

import main as m
import config
import report
import logs
from parser import parse_access_line, parse_time_local
from work import WorkCtx

TMP = None


def write_logs(d):
    services = {
        "access.log": "",
        "app.access.log": "app.example.com",
        "api.access.log.1": "api.example.com",
    }
    for name, host in services.items():
        with open(os.path.join(d, name), "w", encoding="utf-8") as f:
            for i in range(5000):
                ip = f"10.10.{(i % 300) // 256}.{i % 256}"
                line = (f'{ip} - - [22/Dec/2026:{i % 24:02d}:00:00 +0800] '
                        f'"GET / HTTP/1.1" {200 + i % 3} 500 "-" "test"')
                if host:
                    line += f" host={host}"
                f.write(line + "\n")


def main_test():
    d = tempfile_dir()
    config.LOG_DIR = m.LOG_DIR = d
    config.DB_PATH = os.path.join(d, "data.db")
    config.LOOKUP = False
    m.LOOKUP = report.LOOKUP = False
    write_logs(d)

    files = logs.discover_log_files(d)
    assert len(files) == 3, f"files={len(files)}"

    # 1) 首次解析：3 文件，记录数 15000
    agg = m.build_agg(d, files, {"range": "all", "from": "", "to": "", "service": "",
                                 "region": "", "q": ""}, WorkCtx(5))
    assert agg is not None
    assert agg["total"] == 15000, f"total={agg['total']}"

    # 2) 并发 16 请求同一失效文件：singleflight 必须只产生一个新快照
    with open(os.path.join(d, "access.log"), "a", encoding="utf-8") as f:
        f.write('10.10.0.1 - - [22/Dec/2026:23:59:00 +0800] "GET /x HTTP/1.1" 404 10\n')
    barrier = threading.Barrier(16)
    results = []

    def worker():
        barrier.wait(5)
        results.append(logs.load_file(d, files[0]))

    threads = [threading.Thread(target=worker) for _ in range(16)]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    distinct = {id(r) for r in results if r is not None}
    assert len(distinct) == 1, f"singleflight failed: {len(distinct)} distinct"

    # 3) 增量读取：追加一行后 read_off 前进约一行长度
    snap = results[0]
    off_before = snap.read_off
    with open(os.path.join(d, "access.log"), "a", encoding="utf-8") as f:
        f.write('10.10.0.2 - - [22/Dec/2026:23:59:01 +0800] "GET /y HTTP/1.1" 200 10\n')
    snap2 = logs.load_file(d, files[0])
    assert snap2 is not snap, "expected new snapshot after append"
    grew = snap2.read_off - off_before
    assert 0 < grew <= 200, f"incremental read wrong: grew={grew}"
    assert snap2.total() == snap.total() + 1

    # 4) 报表缓存：同条件第二次聚合直接命中（对象相同）
    f0 = {"range": "all", "from": "", "to": "", "service": "", "region": "", "q": ""}
    agg_a = m.build_agg(d, files, f0, WorkCtx(5))
    agg_b = m.build_agg(d, files, f0, WorkCtx(5))
    assert agg_a['status'][2:5] == [15001, 0, 1]
    assert agg_a is agg_b, "report cache miss"

    # 5) 排序不污染共享快照
    p1 = m.render_index(fake_request("/?range=all&sort=count&order=desc"))
    p2 = m.render_index(fake_request("/?range=all&sort=ip&order=asc"))
    assert len(p1["rows"]) > 0 and len(p2["rows"]) > 0

    # 6) 页面渲染
    p3 = m.render_index(fake_request("/?range=all"))
    assert p3["total_rows"] > 0

    print("SMOKE OK: total=%d snap_total=%d grew=%d pages_ok" % (agg["total"], snap2.total(), grew))


def tempfile_dir():
    import tempfile
    return tempfile.mkdtemp(prefix="ngx-report-test-")


class FakeParams(dict):
    def __init__(self, qs):
        super().__init__(qs)
        self.qs = qs

    def __iter__(self):
        return iter(self.keys())

    def getlist(self, key):
        v = self.get(key)
        return [v] if v is not None else []


class FakeRequest:
    def __init__(self, path_qs):
        from urllib.parse import parse_qsl, urlsplit
        parts = urlsplit(path_qs)
        self.query_params = FakeParams({k: v for k, v in parse_qsl(parts.query)})
        self.url = type("U", (), {"path": parts.path or "/"})()


def fake_request(qs):
    return FakeRequest(qs)


if __name__ == "__main__":
    main_test()
