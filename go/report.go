package main

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// fmtLocal 把 unix 秒格式化为指定时区偏移下的字符串。
func fmtLocal(ts int64, off int, layout string) string {
	return time.Unix(ts, 0).In(time.FixedZone("", off)).Format(layout)
}

// ==================== 报表聚合缓存 ====================

type reportCacheEntry struct {
	agg     *Agg
	expires time.Time
}

var reportCache = newLRU(reportCacheSize)
var reportGroup flights[Agg]

func buildAgg(files []LogFile, f filters, from, to int64, ctx context.Context) *Agg {
	snaps := make([]*FileAgg, len(files))
	var version strings.Builder
	var loaded int64
	for i, lf := range files {
		snap := loadContext(ctx, lf)
		if snap == nil {
			return nil
		}
		snaps[i] = snap
		loaded += snap.Mem
		if loaded > snapshotLimit {
			return nil
		}
		fmt.Fprintf(&version, "/%d", snap.Generation)
	}
	off := detectOffset(snaps)
	if f.Range != "" {
		from, to, _ = f.resolveRange(off)
	}
	key := fmt.Sprintf("%d:%d:%d:%d:%q:%q:%q%s", from, to, off, locationVersion.Load(), f.Service, f.Region, f.Q, version.String())
	return reportGroup.do(ctx, key, func() *Agg {
		if v, ok := reportCache.get(key); ok {
			e := v.(*reportCacheEntry)
			if time.Now().Before(e.expires) {
				return e.agg
			}
		}
		a := aggregate(files, snaps, f, from, to, off, ctx)
		if a == nil || ctx.Err() != nil {
			return nil
		}
		a.cacheKey = fmt.Sprint(generations.Add(1))
		cost := int64(1024 + len(key) + len(a.Hourly)*128 + len(a.Services)*320)
		for _, r := range a.Rows {
			cost += int64(512 + len(r.IP) + len(r.Location) + len(r.Services)*320)
		}
		reportCache.put(key, &reportCacheEntry{a, time.Now().Add(reportCacheTTL)}, cost)
		return a
	})
}

func aggregate(files []LogFile, snaps []*FileAgg, f filters, from, to int64, off int, ctx context.Context) *Agg {

	a := &Agg{Hourly: map[int64]int{}, HourErr: map[int64]int{}, Services: map[string]int{}}
	t0 := time.Now()
	lq := strings.ToLower(f.Q)

	a.Offset = off
	locations := map[string]*DBRow{}

	byIP := map[string]*Row{}
	rowOrder := make([]*Row, 0, 1024)
	hourAgg := make(map[int64][2]int, 256) // hour -> [total, err]
	svcAgg := make(map[string]int, 16)

	for i, lf := range files {
		if err := ctx.Err(); err != nil {
			return nil // 请求方取消：不写缓存
		}
		fa := snaps[i]
		a.Bad += fa.Bad
		if !fa.OffSet {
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
		svcFromFile := lf.Service
		visited := 0
		fa.records(func(rec Rec) bool {
			visited++
			if visited%1024 == 0 && ctx.Err() != nil {
				return false
			}
			h := floorDiv(rec.TS+int64(off), 3600)*3600 - int64(off)
			if rec.TS < from || rec.TS >= to {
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
			r, ok := byIP[rec.IP]
			if ok && r == nil {
				return true
			}
			if !ok {
				hit, found := dbGet(rec.IP)
				if !found {
					hit = nil
				}
				region := unknownRegion
				text := rec.IP
				if hit != nil && !hit.Failed {
					region = regionKey(hit)
					if lq != "" {
						text += " " + hit.Location + " " + hit.Country + " " + hit.Province + " " + hit.Isp
					}
				}
				if (f.Region != "" && f.Region != "all" && f.Region != region) || (lq != "" && !strings.Contains(strings.ToLower(text), lq)) {
					byIP[rec.IP] = nil
					return true
				}
				if hit != nil {
					locations[rec.IP] = hit
				}
				r = &Row{IP: rec.IP, Services: map[string]int{}}
				byIP[rec.IP] = r
				rowOrder = append(rowOrder, r)
			}
			r.Count++
			r.Services[svc]++
			a.Total++
			b := hourAgg[h]
			b[0]++
			a.Status[rec.Status/100]++
			if rec.Status >= 400 {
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

	for i, r := range a.Rows {
		if i%256 == 0 && ctx.Err() != nil {
			return nil
		}
		if hit, ok := locations[r.IP]; ok {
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
	return a
}

// ==================== 时间区间 ====================

func dayStart(ts int64, off int) int64 {
	return floorDiv(ts+int64(off), 86400)*86400 - int64(off)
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
	if !ok1 || !ok2 || !ok3 || !validDate(y, m, d) {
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
		from, fromEnd, ok1 := parseCustomDate(f.From, off)
		toStart, to, ok2 := parseCustomDate(f.To, off)
		if ok1 && ok2 && to <= from {
			from, to = toStart, fromEnd
		}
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
