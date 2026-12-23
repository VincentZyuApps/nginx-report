from collections import OrderedDict
from threading import Lock
from time import monotonic


class LRU:
    """Weighted cache; the owner of a large value may still serve it uncached."""
    def __init__(self, budget, ttl=0):
        self.items = OrderedDict()
        self.budget = budget
        self.ttl = ttl
        self.used = 0
        self.lock = Lock()

    def get(self, key):
        with self.lock:
            item = self.items.pop(key, None)
            if item:
                if self.ttl and item[2] <= monotonic():
                    self.used -= item[1]
                    return None
                self.items[key] = item
                return item[0]

    def put(self, key, value, cost):
        with self.lock:
            old = self.items.pop(key, None)
            if old:
                self.used -= old[1]
            if cost > self.budget:
                return
            self.items[key] = value, cost, monotonic() + self.ttl
            self.used += cost
            while self.used > self.budget:
                self.used -= self.items.popitem(last=False)[1][1]
