package main

import (
	"log"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"time"
)

// 环境变量配置：Go 与 Python 实现保持同名、同默认值。
var (
	logDir   = envOr("LOG_DIR", "/var/log/nginx")
	dbPath   = envOr("DB_PATH", "data/data.db")
	port     = envOr("PORT", "60419")
	lookupOn = envOr("LOOKUP", "1") != "0"
	tzHours  = envOr("TZ_OFFSET", "") // 留空则从日志自身的 $time_local 偏移推断

	reportWorkers   = envInt("REPORT_WORKERS", 2, 1, 64)       // 同时进行的重型报表计算
	reportQueueSize = envInt("REPORT_QUEUE_SIZE", 8, 0, 1024)  // 最大排队任务
	queueTimeout    = envDur("QUEUE_TIMEOUT", 3*time.Second)   // 排队超时
	reportTimeout   = envDur("REPORT_TIMEOUT", 15*time.Second) // 单次报表计算超时
	parseTimeout    = envDur("PARSE_TIMEOUT", 120*time.Second) // 共享日志解析超时
	parseWorkers    = envInt("PARSE_WORKERS", 1, 1, 64)
	sortBudget      = int64(envInt("SORT_CACHE_MB", 8, 0, 4096)) << 20
	locationBudget  = int64(envInt("LOCATION_CACHE_MB", 16, 1, 4096)) << 20
	fileCacheBytes  = int64(envInt("FILE_CACHE_MB", 96, 8, 4096)) << 20
	snapshotLimit   = int64(envInt("SNAPSHOT_LIMIT_MB", 192, 8, 8192)) << 20
	reportCacheSize = int64(envInt("REPORT_CACHE_MB", 32, 0, 4096)) << 20
	reportCacheTTL  = envDur("REPORT_CACHE_TTL", 10*time.Second)
	lookupQueueCap  = envInt("LOOKUP_QUEUE_SIZE", 1024, 16, 1<<20)
)

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string, def, lo, hi int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			if n < lo {
				return lo
			}
			if n > hi {
				return hi
			}
			return n
		}
	}
	return def
}

func envDur(k string, def time.Duration) time.Duration {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Second
		}
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return def
}

// applyRuntimeLimits 让部署方可以硬性约束 Go 运行时的内存目标与并发度。
func applyRuntimeLimits() {
	if v := os.Getenv("GOMEMLIMIT"); v != "" {
		if n, err := parseBytes(v); err == nil && n > 16<<20 {
			debug.SetMemoryLimit(n)
		} else {
			log.Printf("GOMEMLIMIT 无效: %q", v)
		}
	}
	if v := os.Getenv("GOMAXPROCS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			runtime.GOMAXPROCS(n)
		}
	}
}

func parseBytes(v string) (int64, error) {
	s := v
	mul := int64(1)
	switch {
	case hasSuffixFold(s, "kib"):
		s, mul = s[:len(s)-3], 1<<10
	case hasSuffixFold(s, "mib"):
		s, mul = s[:len(s)-3], 1<<20
	case hasSuffixFold(s, "gib"):
		s, mul = s[:len(s)-3], 1<<30
	case hasSuffixFold(s, "kb"):
		s, mul = s[:len(s)-2], 1000
	case hasSuffixFold(s, "mb"):
		s, mul = s[:len(s)-2], 1e6
	case hasSuffixFold(s, "gb"):
		s, mul = s[:len(s)-2], 1e9
	}
	n, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, err
	}
	return int64(n * float64(mul)), nil
}

func hasSuffixFold(s, suf string) bool {
	if len(s) < len(suf) {
		return false
	}
	t := s[len(s)-len(suf):]
	for i := 0; i < len(suf); i++ {
		a, b := t[i], suf[i]
		if 'A' <= a && a <= 'Z' {
			a += 'a' - 'A'
		}
		if a != b {
			return false
		}
	}
	return true
}
