"""Run from the repo root: python scripts/http_check.py /path/to/go-binary"""
import gzip
import os
import socket
import sqlite3
import subprocess
import sys
import tempfile
import time
from contextlib import ExitStack
from difflib import unified_diff
from itertools import islice
from pathlib import Path
from urllib.error import HTTPError, URLError
from urllib.request import ProxyHandler, build_opener

from parity_check import normalize

http = build_opener(ProxyHandler({}))


def start(stack, folder, command, logs):
    with socket.socket() as sock:
        sock.bind(('127.0.0.1', 0))
        port = str(sock.getsockname()[1])
    db = logs / (folder + '.db')
    with sqlite3.connect(db) as conn:
        conn.execute('CREATE TABLE ip_cache(ip TEXT PRIMARY KEY,location TEXT,api_source TEXT,timestamp INTEGER)')
        conn.execute('INSERT INTO ip_cache VALUES (?,?,?,?)', ('192.0.2.1', '中国 浙江', 'test', int(time.time())))
    conn.close()
    env = dict(os.environ, PORT=port, LOG_DIR=str(logs), DB_PATH=str(db), LOOKUP='0', TZ_OFFSET='')
    proc = stack.enter_context(subprocess.Popen(command, cwd=folder, env=env, stdout=subprocess.DEVNULL))
    stack.callback(proc.terminate)
    base = 'http://127.0.0.1:' + port
    for _ in range(150):
        if proc.poll() is not None:
            raise RuntimeError(folder + ' exited')
        try:
            with http.open(base + '/status', timeout=2) as r:
                assert r.status == 200
            return base
        except URLError:
            time.sleep(.1)
    raise RuntimeError(folder + ' startup timeout')


def line(code, ip='192.0.2.1'):
    return f'{ip} - - [22/Dec/2026:13:45:56 +0000] "GET / HTTP/1.1" {code} 500\r\n'.encode()


def check():
    with tempfile.TemporaryDirectory() as temp, ExitStack() as stack:
        root = Path(temp)
        go = start(stack, 'go', [str(Path(sys.argv[1]).resolve())], root)
        py = start(stack, 'python', [sys.executable, '-B', 'main.py'], root)

        def compare(total, query='', path='/partial'):
            pages = []
            for base in (go, py):
                with http.open(base+path+'?range=all'+query, timeout=10) as response:
                    body = response.read().decode().replace('\r\n', '\n')
                    if path == '/':
                        assert '</html>' in body and 'Edition 0.4.1' in body
                    if total:
                        assert f'<b>{total}</b><span>请求总数' in body, (base, query, total)
                    else:
                        assert '<span>请求总数' not in body
                    pages.append(normalize(body))
            if pages[0] != pages[1]:
                raise AssertionError('\n'.join(islice(unified_diff(*(s.splitlines() for s in pages)), 30)))
            return pages[0]

        p = root / 'access.log'
        p.write_bytes(b''.join(map(line, (200, 301, 404, 499, 502))) + b'bad\n')
        body = compare(5, path='/')
        assert '1<i>/1</i>' in body and '2<i>/1</i>' in body and '忽略 1 行' in body
        assert '浙江' in body and 'UTC&#43;8' not in body and 'font%3d' not in body
        compare(0, '&region=unmatched&q=192.0.2.1')
        second = root / 'mc_resource_access.log'
        s = line(200, '192.0.2.2')
        second.write_bytes(s + s[:8])
        compare(6)
        with second.open('ab') as f:
            f.write(s[8:])
        compare(7)
        compare(2, '&service=mc_resource')
        second.write_bytes(s.replace(b'.2.2 ', b'.2.3 ')*2)
        compare(2, '&q=192.0.2.3')
        second.rename(root / 'mc_resource_access.log.1')
        second.write_bytes(b''.join(line(200, f'198.51.100.{i}') for i in range(1, 251)))
        compare(257, '&page_size=25')
        compare(257, '&page_size=25&page=2&order=asc&sort=ip')
        second.write_bytes(s)
        compare(8)
        zipped = root / 'access.log.2.gz'
        zipped.write_bytes(gzip.compress(s))
        compare(9)
        zipped.write_bytes(gzip.compress(s)[:-5])
        for base in (go, py):
            try:
                http.open(base+'/?range=all', timeout=5)
            except HTTPError as e:
                assert e.code == 503 and e.headers['Retry-After']
            else:
                raise AssertionError('accepted partial gzip')
        zipped.write_bytes(gzip.compress(s))
        compare(9)
        print('HTTP parity + independent stats, SQLite migration, rotation and recovery OK')


if __name__ == '__main__':
    check()
