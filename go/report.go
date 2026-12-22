package main

import (
	"strconv"
	"strings"
	"sync"
	"time"
)

// fmtLocal 把 unix 秒格式化为指定时区偏移下的字符串。
func fmtLocal(ts int64, off int, layout string) string {
	return time.Unix(ts, 0).In(time.FixedZone("", off)).Format(layout)
}

// ==================== 报表聚合缓存 ====================

type reportCacheEntry struct {
	agg     *Agg
	files   int64 // 生成时全部文件的 ReadOff 总和（数据版本）
	expires time.Time
}

var (
	reportCacheMu sync.Mutex
	reportCache   = map[string]*reportCacheEntry{}
)

// reportCacheKey 只包含影响聚合口径的参数；页码/主题/字体/排序不参与。
func reportCacheKey(f filters, from, to int64, version int64) string {
	return strings.Join([]string{
		strconv.FormatInt(from, 36), strconv.FormatInt(to, 36),
		f.Range, f.From, f.To, f.Service, f.Region, f.Q,
		strconv.FormatInt(version, 36),
	}, "\x1f")
}

func cachedReport(key string) *Agg {
	reportCacheMu.Lock()
	defer reportCacheMu.Unlock()
	e, ok := reportCache[key]
	if !ok || time.Now().After(e.expires) {
		if ok {
			delete(reportCache, key)
		}
		return nil
	}
	return e.agg
}

func storeReport(key string, agg *Agg, version int64) {
	if reportCacheSize <= 0 || agg == nil {
		return
	}
	reportCacheMu.Lock()
	// 简单按条数控制（每条约几 MB 内），超过预算淘汰最旧条目。
	for len(reportCache) > int(reportCacheSize/(8<<20)) && len(reportCache) > 1 {
		oldestKey := ""
		var oldest time.Time
		for k, v := range reportCache {
			if oldestKey == "" || v.expires.Before(oldest) {
				oldestKey, oldest = k, v.expires
			}
		}
		delete(reportCache, oldestKey)
	}
	reportCache[key] = &reportCacheEntry{agg: agg, files: version, expires: time.Now().Add(reportCacheTTL)}
	reportCacheMu.Unlock()
}

// dataVersion 用全部文件的已读字节数之和作为轻量数据版本。
func dataVersion(files []LogFile) int64 {
	var v int64
	for _, lf := range files {
		fileCacheMu.Lock()
		c, _ := fileCache.get(lf.Key)
		fileCacheMu.Unlock()
		if fa, ok := c.(*FileAgg); ok && fa != nil {
			v += fa.ReadOff
		}
	}
	return v
}

// buildAgg 扫描范围内的记录，一次产出表格、趋势、状态码与服务分布。
// 命中缓存时直接复用；未命中时先加载文件（singleflight + 增量），再聚合。
// ctx 用于请求取消/超时检查；共享缓存写入不受单个请求取消影响。
func buildAgg(files []LogFile, f filters, from, to int64, ctx *workCtx) *Agg {
	version := dataVersion(files)
	key := reportCacheKey(f, from, to, version)
	if agg := cachedReport(key); agg != nil {
		return agg
	}

	a := &Agg{Hourly: map[int64]int{}, HourErr: map[int64]int{}, Services: map[string]int{}}
	t0 := time.Now()
	lq := strings.ToLower(f.Q)

	// 地区/关键词筛选先折成允许的 IP 集合，让卡片、图表、表格口径一致。
	var allowed map[string]bool
	needAllow := (f.Region != "" && f.Region != "all") || lq != ""
	var cache map[string]*DBRow
	if needAllow || f.Region == unknownRegion {
		cache = cacheEntries()
	}
	if needAllow {
		allowed = map[string]bool{}
		for ip, r := range cache {
			if r == nil {
				continue
			}
			if f.Region != "" && f.Region != "all" {
				rk := regionKey(r)
				if f.Region == unknownRegion {
					if rk != "" {
						continue
					}
				} else if rk != f.Region {
					continue
				}
			}
			if lq != "" && !strings.Contains(strings.ToLower(
				r.Location+" "+r.Country+" "+r.Province+" "+r.Isp), lq) {
				continue
			}
			allowed[ip] = true
		}
	}

	byIP := map[string]*Row{}
	rowOrder := make([]*Row, 0, 1024)
	type key3 struct {
		ip  string
		h   int64
		svc string
	}
	hourAgg := make(map[int64][2]int, 256) // hour -> [total, err]
	svcAgg := make(map[string]int, 16)

	for _, lf := range files {
		if err := ctx.check(); err != nil {
			return nil // 请求方取消：不写缓存
		}
		fa := loadFile(lf)
		if fa == nil || fa.Last == 0 {
			continue
		}
		if fa.Last < from || fa.First >= to {
			continue
		}
		a.Files++
		if a.First == 0 || fa.First < a.First {
			a.First = fa.First
		}
		if fa.Last > a.Last {
			a.Last = fa.Last
		}
		a.Bad += fa.Bad
		svcFromFile := lf.Service
		fa.records(func(rec Rec) bool {
			h := rec.TS - rec.TS%3600
			if h < from || h >= to {
				return true
			}
			a.Scanned++
			svc := rec.Host
			if svc == "" {
				svc = svcFromFile
			}
			if svc == "" {
				svc = "未标注"
			}
			if f.Service != "" && f.Service != "all" && f.Service != svc {
				return true
			}
			if needAllow {
				_, inSet := allowed[rec.IP]
				if !inSet && f.Region == unknownRegion && cache[rec.IP] == nil {
					inSet = true // 完全没有缓存行的 IP 也属于"未查询"
				}
				if !inSet && lq != "" && strings.Contains(strings.ToLower(rec.IP), lq) {
					inSet = true
				}
				if !inSet {
					return true
				}
			}
			r, ok := byIP[rec.IP]
			if !ok {
				r = &Row{IP: rec.IP, Services: map[string]int{}}
				byIP[rec.IP] = r
				rowOrder = append(rowOrder, r)
			}
			r.Count++
			r.Services[svc]++
			a.Total++
			b := hourAgg[h]
			b[0]++
			if rec.Cls == 4 || rec.Cls == 5 {
				b[1]++
			}
			hourAgg[h] = b
			svcAgg[svc]++
			return true
		})
	}
	for h, b := range hourAgg {
		a.Hourly[h] = b[0]
		if b[1] > 0 {
			a.HourErr[h] = b[1]
		}
	}
	for s, n := range svcAgg {
		a.Services[s] = n
	}
	a.Rows = rowOrder

	for _, r := range a.Rows {
		if hit, ok := dbGet(r.IP); ok {
			r.APISrc = hit.APISrc
			r.Country = hit.Country
			r.Province = hit.Province
			r.Isp = hit.Isp
			if hit.Failed {
				r.Status = "failed"
				r.Location = "查询失败"
			} else {
				r.Status = "done"
				r.Location = hit.Location
				r.Region = regionKey(hit)
			}
		}
		switch r.Status {
		case "":
			if lookupOn {
				r.Status = "pending"
			} else {
				r.Status = "off"
				r.Location = "未启用查询"
			}
		case "failed":
			r.Location = "查询失败"
		}
		if len(r.Services) == 1 {
			for s := range r.Services {
				r.Service = s
			}
		} else if len(r.Services) > 1 {
			r.Service = "多服务"
		} else {
			r.Service = "未标注"
		}
	}
	top := 0
	for _, r := range a.Rows {
		if r.Count > top {
			top = r.Count
		}
	}
	if top == 0 {
		top = 1
	}
	for _, r := range a.Rows {
		r.BarPct = r.Count * 100 / top
	}

	a.SpendMs = time.Since(t0).Milliseconds()
	// 重建了完整统计（含归属信息），写入缓存供后续请求复用。
	a.cacheKey = key
	storeReport(key, a, version)
	return a
}

// ==================== 时间区间 ====================

func dayStart(ts int64, off int) int64 {
	return floorDiv(ts+int64(off), 86400) * 86400 - int64(off)
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

// parseYMD 解析 yyyy-mm-dd，返回自纪元天数（仅内部辅助）。
func parseYMD(s string) int64 {
	if len(s) != 10 || s[4] != '-' || s[7] != '-' {
		return -1
	}
	y, ok1 := atoiFast(s[0:4])
	m, ok2 := atoiFast(s[5:7])
	d, ok3 := atoiFast(s[8:10])
	if !ok1 || !ok2 || !ok3 || m < 1 || m > 12 || d < 1 || d > 31 {
		return -1
	}
	return daysFromCivil(y, int(m), int(d))
}

// resolveRange 统一成半开区间 [from, to)，边界按日志时区计算。
func (f filters) resolveRange(off int) (int64, int64, string) {
	day := func(n int) int64 { return dayStart(time.Now().Unix(), off) + int64(n)*86400 }
	switch f.Range {
	case "today":
		return day(0), day(1), "今天"
	case "yesterday":
		return day(-1), day(0), "昨天"
	case "3d":
		return day(-2), day(1), "近 3 天"
	case "7d":
		return day(-6), day(1), "近 7 天"
	case "14d":
		return day(-13), day(1), "近 14 天"
	case "30d":
		return day(-29), day(1), "近 30 天"
	case "all":
		return 0, 1 << 61, "全部日志"
	case "custom":
		from, _, ok1 := parseCustomDate(f.From, off)
		_, to, ok2 := parseCustomDate(f.To, off)
		if !ok1 && !ok2 {
			return day(-6), day(1), "近 7 天"
		}
		if !ok1 {
			from = 0
		}
		if !ok2 {
			to = day(1)
		}
		if to <= from {
			from, to = to, from
		}
		if to <= from {
			to = from + 1
		}
		return from, to, rangeText(from, to, off, f)
	default:
		return day(-6), day(1), "近 7 天"
	}
}

// parseCustomDate 解析 "2006-01-02" 或 "2006-01-02T15"，返回 (起点, 起点+span, ok)。
func parseCustomDate(s string, off int) (int64, int64, bool) {
	if len(s) == 13 && s[10] == 'T' {
		d := parseYMD(s[:10])
		h, ok := atoiFast(s[11:13])
		if d < 0 || !ok || h > 23 {
			return 0, 0, false
		}
		st := d*86400 + int64(h)*3600 - int64(off)
		return st, st + 3600, true
	}
	d := parseYMD(s)
	if d < 0 {
		return 0, 0, false
	}
	st := d*86400 - int64(off)
	return st, st + 86400, true
}

// rangeText 把自定义区间渲染成可读标签，小时精度和整天精度分开处理。
func rangeText(from, to int64, off int, f filters) string {
	hourly := strings.Contains(f.From, "T") || strings.Contains(f.To, "T")
	layout, short := "2006-01-02", "01-02"
	if hourly {
		layout, short = "2006-01-02 15时", "01-02 15时"
	}
	a := fmtLocal(from, off, layout)
	b := fmtLocal(to-1, off, layout)
	as := fmtLocal(from, off, short)
	bs := fmtLocal(to-1, off, short)
	switch {
	case f.From == "" && f.To != "":
		return "最早 → " + b
	case f.To == "" && f.From != "":
		return a + " → 最新"
	case a == b:
		return bs
	default:
		return as + " → " + bs
	}
}
