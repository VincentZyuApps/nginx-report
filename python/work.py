"""Bounded admission, cooperative deadlines and per-key work sharing."""
import threading
import time
from concurrent.futures import Future, TimeoutError, CancelledError
from config import REPORT_WORKERS, REPORT_QUEUE_SIZE


class BusyError(Exception):
    pass


class CanceledError(BusyError):
    pass


class TimeoutError_(BusyError):
    pass


class WorkCtx:
    def __init__(self, timeout=0, parent=None):
        self.deadline = time.monotonic() + timeout if timeout else float('inf')
        self.parent = parent
        self.cancelled = threading.Event()

    def cancel(self):
        self.cancelled.set()

    def check(self):
        if self.parent:
            self.parent.check()
        if self.cancelled.is_set():
            raise CanceledError()
        if time.monotonic() >= self.deadline:
            raise TimeoutError_()


class Sem:
    def __init__(self, capacity, queue):
        self.admitted = threading.BoundedSemaphore(capacity + queue)
        self.workers = threading.BoundedSemaphore(capacity)

    def acquire(self, timeout, ctx):
        if not self.admitted.acquire(False):
            raise BusyError()
        wait = WorkCtx(timeout, ctx)
        try:
            while True:
                wait.check()
                if self.workers.acquire(timeout=min(.05, max(0, wait.deadline-time.monotonic()))):
                    return
        except BaseException:
            self.admitted.release()
            raise

    def release(self):
        self.workers.release()
        self.admitted.release()


class FlightGroup:
    def __init__(self):
        self.lock = threading.Lock()
        self.active = {}

    def run(self, key, ctx, fn):
        while True:
            ctx.check()
            with self.lock:
                future = self.active.get(key)
                if future is None:
                    future = self.active[key] = Future()
                    break
            while not future.done():
                ctx.check()
                try:
                    future.result(.05)
                except (TimeoutError, CancelledError):
                    continue
            ctx.check()
            if not future.cancelled():
                return future.result()
        try:
            result = fn()
            future.set_result(result)
            return result
        except BusyError:
            future.cancel()
            raise
        except BaseException as exc:
            future.set_exception(exc)
            raise
        finally:
            with self.lock:
                del self.active[key]


report_sem = Sem(REPORT_WORKERS, REPORT_QUEUE_SIZE)
report_group = FlightGroup()
