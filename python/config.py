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
QUEUE_TIMEOUT = env_int("QUEUE_TIMEOUT", 3, 1, 600)         # 排队超时（秒）
REPORT_TIMEOUT = env_int("REPORT_TIMEOUT", 15, 1, 600)      # 报表计算超时（秒）
PARSE_TIMEOUT = env_int("PARSE_TIMEOUT", 120, 1, 3600)      # 共享日志解析超时（秒）
FILE_CACHE_MB = env_int("FILE_CACHE_MB", 96, 8, 4096)       # 文件缓存预算
REPORT_CACHE_MB = env_int("REPORT_CACHE_MB", 32, 0, 4096)   # 聚合缓存预算
REPORT_CACHE_TTL = env_int("REPORT_CACHE_TTL", 10, 1, 600)  # 报表缓存有效期（秒）
LOOKUP_QUEUE_SIZE = env_int("LOOKUP_QUEUE_SIZE", 1024, 16, 1 << 20)
