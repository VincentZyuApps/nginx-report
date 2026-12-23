import tempfile
import threading
import unittest
from pathlib import Path
from unittest.mock import patch

import locations
import logs
import main
from cache import LRU
from parser import parse_time_local
from smoke_test import fake_request
from work import WorkCtx, Sem, TimeoutError_, CanceledError


class Regression(unittest.TestCase):
    def test_incremental(self):
        s = b'192.0.2.1 - - [22/Dec/2026:13:45:56 +0000] "GET / HTTP/1.1" 499 50\r\n'
        with tempfile.TemporaryDirectory() as d:
            p = Path(d, 'access.log')
            p.write_bytes(s[:8])
            lf, = logs.discover_log_files(d)
            self.assertEqual(logs.load_file(d, lf).total(), 0)
            with p.open('ab', buffering=0) as f:
                f.write(s[8:]+s[:8])
                old = logs.load_file(d, lf)
                f.write(s[8:])
                for _ in range(1000):
                    f.write(s)
                    snap = logs.load_file(d, lf)
            self.assertEqual(old.total(), 1)
            self.assertEqual((snap.total(), snap.bad, snap.read_off), (1002, 0, p.stat().st_size))
            self.assertLessEqual(len(snap.chunks), 5)
            self.assertEqual(next(snap.records())[2], 499)
            self.assertEqual(snap.first % 60, 56)
            self.assertIsNone(parse_time_local('29/Feb/2026:00:00:00 +0000'))

    def test_deadline_and_admission(self):
        with tempfile.TemporaryDirectory() as d, patch.object(main, 'LOG_DIR', d):
            before = threading.active_count()
            for _ in range(25):
                main.render_index(fake_request('/?range=all'))
            self.assertEqual(threading.active_count(), before)
        sem = Sem(1, 1)
        ctx = WorkCtx()
        sem.acquire(1, ctx)
        with self.assertRaises(TimeoutError_):
            sem.acquire(.01, ctx)
        ctx.cancel()
        with self.assertRaises(CanceledError):
            sem.acquire(1, ctx)
        sem.release()
        sem.acquire(1, WorkCtx())
        sem.release()

    def test_lookup_and_eviction(self):
        q = locations.LookupQueue(1)
        self.assertEqual(q.enqueue(['ip']), 0)
        ip = q.take()
        self.assertEqual(q.enqueue([ip]), 1)
        self.assertTrue(locations.snapshot_query_status()['running'])
        q.finish(ip)
        self.assertFalse(locations.snapshot_query_status()['running'])
        lru = LRU(10)
        lru.put('ip', 1, 6)
        lru.put('ip2', 2, 11)
        self.assertIsNone(lru.get('ip2'))
        self.assertEqual(lru.get('ip'), 1)
