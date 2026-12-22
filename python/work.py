"""🧵 并发协调：报表信号量、任务合并、超时与取消（对应 Go 的 work.go）。"""

import threading
import time

from config import REPORT_QUEUE_SIZE, REPORT_WORKERS


class BusyError(Exception):
    """服务器繁忙：等待队列已满。"""


class TimeoutError_(Exception):
    """排队或计算超时。"""


class CanceledError(Exception):
    """请求已取消（客户端断开）。"""


class WorkCtx:
    """携带超时与手动取消的计算上下文（对应 Go 的 workCtx）。"""

    def __init__(self, timeout=0.0):
        self._event = threading.Event()
        self._reason = None
        if timeout and timeout > 0:
            t = threading.Timer(timeout, self._fire, args=("timeout",))
            t.daemon = True
            t.start()

    def _fire(self, reason):
        self._reason = reason
        self._event.set()

    def cancel(self, reason="canceled"):
        self._fire(reason)

    def done(self):
        return self._event

    def check(self):
        """在计算循环中周期调用；已取消时抛出对应异常。"""
        if self._event.is_set():
            if self._reason == "timeout":
                raise TimeoutError_()
            raise CanceledError()


class Sem:
    """带等待上限的信号量：acquire 超过容量立即抛 BusyError。"""

    def __init__(self, capacity, max_queue):
        self._cap = capacity
        self._cur = 0
        self._cond = threading.Condition()
        self._queue = 0
        self._maxq = max_queue
        self._seq = 0  # 唤醒票号

    def acquire(self, timeout, ctx=None):
        deadline = time.monotonic() + timeout if timeout else None
        with self._cond:
            while True:
                if self._cur < self._cap:
                    self._cur += 1
                    return
                if self._queue >= self._maxq:
                    raise BusyError()
                my_ticket = self._seq
                self._queue += 1
                try:
                    while True:
                        remaining = None
                        if deadline is not None:
                            remaining = deadline - time.monotonic()
                            if remaining <= 0:
                                raise TimeoutError_()
                        if ctx is not None and ctx.done().is_set():
                            raise CanceledError()
                        got = self._cond.wait(remaining if remaining else 0.1)
                        if self._seq > my_ticket and self._cur < self._cap:
                            self._cur += 1
                            return
                        _ = got
                finally:
                    self._queue -= 1

    def release(self):
        with self._cond:
            self._cur -= 1
            self._seq += 1
            self._cond.notify_all()


# 全局报表计算信号量（对应 Go 的 reportSem）。
report_sem = Sem(REPORT_WORKERS, REPORT_QUEUE_SIZE)


class FlightGroup:
    """相同 key 的并发任务合并：owner 执行，等待者共享结果（singleflight）。"""

    def __init__(self):
        self._lock = threading.Lock()
        self._entries = {}

    def start(self, key):
        with self._lock:
            ev = self._entries.get(key)
            if ev is not None:
                return ev, True
            ev = threading.Event()
            self._entries[key] = ev
            return ev, False

    def finish(self, key, ev):
        with self._lock:
            if self._entries.get(key) is ev:
                del self._entries[key]
        ev.set()


report_group = FlightGroup()
