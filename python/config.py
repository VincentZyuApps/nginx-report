"""⚙️ 配置与环境变量：Go 与 Python 实现保持同名、同默认值。"""

import os


def env_or(k, def_):
    v = os.environ.get(k)
    return v if v else def_


def env_int(k, def_, lo, hi):
    v = os.environ.get(k)
    if v:
        try:
            n = int(v)
            return max(lo, min(hi, n))
        except ValueError:
            pass
    return def_


LOG_DIR = env_or("LOG_DIR", "/var/log/nginx")
DB_PATH = env_or("DB_PATH", "data/data.db")
PORT = int(env_or("PORT", "60418"))
LOOKUP = env_or("LOOKUP", "1") != "0"
TZ_HOURS = env_or("TZ_OFFSET", "")  # 留空则从日志自身的 $time_local 偏移推断

REPORT_WORKERS = env_int("REPORT_WORKERS", 2, 1, 64)        # 同时进行的重型报表计算
REPORT_QUEUE_SIZE = env_int("REPORT_QUEUE_SIZE", 8, 0, 1024)  # 最大排队任务


def duration(key, default):
    raw = env_or(key, '')
    for suffix, factor in [('ms', .001), ('s', 1), ('m', 60), ('h', 3600), ('', 1)]:
        if raw.endswith(suffix):
            try:
                value = float(raw.removesuffix(suffix)) * factor
                if 0 < value < float('inf'):
                    return value
            except ValueError:
                pass
            return default


QUEUE_TIMEOUT = duration('QUEUE_TIMEOUT', 3)
REPORT_TIMEOUT = duration('REPORT_TIMEOUT', 15)
PARSE_TIMEOUT = duration('PARSE_TIMEOUT', 120)
PARSE_WORKERS = env_int('PARSE_WORKERS', 1, 1, 64)
SNAPSHOT_LIMIT = env_int('SNAPSHOT_LIMIT_MB', 192, 8, 8192) << 20
SORT_CACHE_MB = env_int('SORT_CACHE_MB', 8, 0, 4096)
LOCATION_CACHE_MB = env_int('LOCATION_CACHE_MB', 16, 1, 4096)
FILE_CACHE_MB = env_int("FILE_CACHE_MB", 96, 8, 4096)       # 文件缓存预算
REPORT_CACHE_MB = env_int("REPORT_CACHE_MB", 32, 0, 4096)   # 聚合缓存预算
REPORT_CACHE_TTL = duration('REPORT_CACHE_TTL', 10)
LOOKUP_QUEUE_SIZE = env_int("LOOKUP_QUEUE_SIZE", 1024, 16, 1 << 20)
