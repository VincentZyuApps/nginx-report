package main

import (
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// pageCacheItem 缓存排序后的行顺序（索引），翻页时复用。
type sortIndexEntry struct {
	rows    []*Row
	expires time.Time
}

var (
	sortIndexMu sync.Mutex
	sortIndex   = map[string]*sortIndexEntry{}
)

func sortIndexKey(aggKey string, f filters) string {
	return aggKey + "\x1f" + f.Sort + "\x1f" + f.Order
}

// sortRows 返回按 f 排序的行切片；命中排序索引时复用，未命中时排序并登记。
// 关键改动：不再原地修改共享 Agg.Rows（0.3.0 会污染其他并发请求）。
func sortedRows(agg *Agg, aggKey string, f filters) []*Row {
	key := sortIndexKey(aggKey, f)
	now := time.Now()
	sortIndexMu.Lock()
	if e, ok := sortIndex[key]; ok && now.Before(e.expires) {
		rows := e.rows
		sortIndexMu.Unlock()
		return rows
	}
	sortIndexMu.Unlock()

	rows := make([]*Row, len(agg.Rows))
	copy(rows, agg.Rows)
	isDesc := f.Order == "desc"
	sort.SliceStable(rows, func(i, j int) bool {
		x, y := rows[i], rows[j]
		switch f.Sort {
		case "ip":
			if x.IP != y.IP {
				return cmpStr(x.IP, y.IP, isDesc)
			}
			return x.Count > y.Count
		case "location":
			if x.Region != y.Region {
				return cmpStr(x.Region, y.Region, isDesc)
			}
		case "service":
			if x.Service != y.Service {
				return cmpStr(x.Service, y.Service, isDesc)
			}
		default:
			if x.Count != y.Count {
				if isDesc {
					return x.Count > y.Count
				}
				return x.Count < y.Count
			}
		}
		return x.IP < y.IP
	})

	sortIndexMu.Lock()
	// 排序索引预算：最多 32 份，超限淘汰最早过期者。
	for len(sortIndex) >= 32 {
		oldest := ""
		var ot time.Time
		for k, v := range sortIndex {
			if oldest == "" || v.expires.Before(ot) {
				oldest, ot = k, v.expires
			}
		}
		delete(sortIndex, oldest)
	}
	sortIndex[key] = &sortIndexEntry{rows: rows, expires: now.Add(reportCacheTTL)}
	sortIndexMu.Unlock()
	return rows
}

func cmpStr(a, b string, desc bool) bool {
	if desc {
		return a > b
	}
	return a < b
}

// tzText 把秒级偏移渲染成 UTC+8 / UTC-3 / UTC+5:30。
func tzText(off int) string {
	if off == 0 {
		return "UTC"
	}
	sign := "+"
	if off < 0 {
		sign = "-"
		off = -off
	}
	h, m := off/3600, (off%3600)/60
	if m == 0 {
		return "UTC" + sign + itoa(h)
	}
	return "UTC" + sign + itoa(h) + ":" + pad2(m)
}

func pad2(n int) string {
	s := itoa(n)
	if len(s) < 2 {
		return "0" + s
	}
	return s
}

// detectOffset 日志时区：优先环境变量，其次日志自身 $time_local 的偏移，最后退回 UTC+8。
func detectOffset(files []LogFile) int {
	if h, err := strconv.Atoi(tzHours); err == nil && h >= -14 && h <= 14 {
		return h * 3600
	}
	for _, lf := range files {
		if fa := loadFile(lf); fa != nil && fa.OffSet && fa.Offset != 0 {
			return fa.Offset
		}
	}
	return 8 * 3600
}

// buckets 跨度 ≤72 小时用小时桶，否则按天聚合。
func (a *Agg) buckets(offset int) []Bucket {
	if a.First == 0 {
		return nil
	}
	hourly := a.Last-a.First <= 72*3600
	sums := map[int64]int{}
	errs := map[int64]int{}
	for k, v := range a.Hourly {
		key := k
		if !hourly {
			key = dayStart(k, offset) + int64(offset)
		}
		sums[key] += v
		errs[key] += a.HourErr[k]
	}
	order := make([]int64, 0, len(sums))
	for k := range sums {
		order = append(order, k)
	}
	sort.Slice(order, func(i, j int) bool { return order[i] < order[j] })
	if len(order) > 240 {
		order = order[len(order)-240:]
	}
	max := 1
	for _, k := range order {
		if sums[k] > max {
			max = sums[k]
		}
	}
	out := make([]Bucket, 0, len(order))
	for _, k := range order {
		b := Bucket{Key: k, Total: sums[k], Err: errs[k]}
		if hourly {
			b.Label = fmtLocal(k, offset, "15")
			b.Sub = fmtLocal(k, offset, "01-02 15时")
		} else {
			b.Label = fmtLocal(k-int64(offset), offset, "01-02")
			b.Sub = fmtLocal(k-int64(offset), offset, "2006-01-02")
		}
		b.H = b.Total * 100 / max
		if b.H < 1 && b.Total > 0 {
			b.H = 1
		}
		if b.Total > 0 {
			b.EH = b.Err * 100 / b.Total // 错误段占自身柱高，而非按最大值归一
		}
		out = append(out, b)
	}
	return out
}

func (a *Agg) regionTop(limit int) []NameCount {
	m := map[string]int{}
	for _, r := range a.Rows {
		k := r.Region
		if k == "" {
			if r.Status == "pending" {
				continue
			}
			k = unknownRegion
		}
		m[k] += r.Count
	}
	list := make([]NameCount, 0, len(m))
	for k, v := range m {
		list = append(list, NameCount{Name: k, Count: v})
	}
	sortNameCount(list)
	if len(list) > limit {
		list = list[:limit]
	}
	top := 1
	for _, x := range list {
		if x.Count > top {
			top = x.Count
		}
	}
	for i := range list {
		list[i].Pct = list[i].Count * 100 / top
		list[i].Href = "/?" + a.qWith("region", list[i].Name, "page", "1").Encode()
	}
	return list
}

func (a *Agg) regionOptions() []NameCount {
	m := map[string]int{}
	for _, r := range a.Rows {
		if r.Region != "" {
			m[r.Region] += r.Count
		} else if r.Status != "pending" {
			m[unknownRegion] += r.Count
		}
	}
	list := make([]NameCount, 0, len(m))
	for k, v := range m {
		list = append(list, NameCount{Name: k, Count: v})
	}
	sortNameCount(list)
	if len(list) > 60 {
		list = list[:60]
	}
	return list
}

func (a *Agg) serviceOptions() []NameCount {
	list := make([]NameCount, 0, len(a.Services))
	for k, v := range a.Services {
		list = append(list, NameCount{Name: k, Count: v})
	}
	sortNameCount(list)
	if len(list) > 60 {
		list = list[:60]
	}
	top := 1
	for _, x := range list {
		if x.Count > top {
			top = x.Count
		}
	}
	for i := range list {
		list[i].Pct = list[i].Count * 100 / top
		list[i].Href = "/?" + a.qWith("service", list[i].Name, "page", "1").Encode()
	}
	return list
}

func sortNameCount(list []NameCount) {
	sort.Slice(list, func(i, j int) bool {
		if list[i].Count != list[j].Count {
			return list[i].Count > list[j].Count
		}
		return list[i].Name < list[j].Name
	})
}

func (a *Agg) qWith(kv ...string) url.Values {
	v := url.Values{}
	for k, arr := range a.curQ() {
		if len(arr) > 0 {
			v.Set(k, arr[0])
		}
	}
	for i := 0; i+1 < len(kv); i += 2 {
		v.Set(kv[i], kv[i+1])
	}
	return v
}

// curQ 返回渲染时注入的查询参数；聚合层为 nil 时返回空集合。
func (a *Agg) curQ() url.Values {
	if a.qRef != nil {
		return a.qRef()
	}
	return url.Values{}
}

// bucketHref 点击趋势柱：小时桶落到该小时，天桶落到该天。
func bucketHref(f filters, b Bucket, off int) string {
	v := url.Values{}
	v.Set("range", "custom")
	v.Set("sort", f.Sort)
	v.Set("order", f.Order)
	v.Set("font", f.Font)
	v.Set("theme", f.Theme)
	v.Set("page", "1")
	v.Set("page_size", strconv.Itoa(f.Size))
	if f.Service != "" && f.Service != "all" {
		v.Set("service", f.Service)
	}
	if f.Region != "" && f.Region != "all" {
		v.Set("region", f.Region)
	}
	if f.Q != "" {
		v.Set("q", f.Q)
	}
	hourly := strings.Contains(b.Sub, "时")
	if hourly {
		v.Set("from", fmtLocal(b.Key, off, "2006-01-02T15"))
		v.Set("to", fmtLocal(b.Key, off, "2006-01-02T15"))
	} else {
		v.Set("from", fmtLocal(b.Key-int64(off), off, "2006-01-02"))
		v.Set("to", fmtLocal(b.Key-int64(off), off, "2006-01-02"))
	}
	return "/?" + v.Encode()
}
