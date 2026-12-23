package main

import (
	"container/heap"
	"context"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

var sortIndex = newLRU(sortBudget)

type rankHeap struct {
	ids    []int
	before func(int, int) bool
}

func (h rankHeap) Len() int           { return len(h.ids) }
func (h rankHeap) Less(i, j int) bool { return h.before(h.ids[j], h.ids[i]) }
func (h rankHeap) Swap(i, j int)      { h.ids[i], h.ids[j] = h.ids[j], h.ids[i] }
func (h *rankHeap) Push(x any)        { h.ids = append(h.ids, x.(int)) }
func (h *rankHeap) Pop() any          { n := len(h.ids) - 1; x := h.ids[n]; h.ids = h.ids[:n]; return x }

// Cache integers only: eviction of an aggregate releases all its rows.
func sortedRows(ctx context.Context, agg *Agg, f filters, start, end int) []*Row {
	if end == 0 {
		return nil
	}
	key := agg.cacheKey + ":" + strconv.Quote(f.Sort) + ":" + strconv.Quote(f.Order)
	view := func(ids []int) []*Row {
		rows := make([]*Row, end-start)
		for i, id := range ids[start:end] {
			rows[i] = agg.Rows[id]
		}
		return rows
	}
	if v, ok := sortIndex.get(key); ok && len(v.([]int)) >= end {
		return view(v.([]int))
	}
	isDesc := f.Order == "desc"
	before := func(i, j int) bool {
		x, y := agg.Rows[i], agg.Rows[j]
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
	}
	n := len(agg.Rows)
	k := n
	if start == 0 && end*8 < n {
		k = end * 2
	}
	ids := make([]int, k)
	for i := range ids {
		ids[i] = i
	}
	if k < n {
		h := &rankHeap{ids, before}
		heap.Init(h)
		for i := k; i < n; i++ {
			if i%1024 == 0 && ctx.Err() != nil {
				return nil
			}
			if before(i, ids[0]) {
				ids[0] = i
				heap.Fix(h, 0)
			}
		}
	}
	sort.Slice(ids, func(i, j int) bool { return before(ids[i], ids[j]) })
	if ctx.Err() != nil {
		return nil
	}
	sortIndex.put(key, ids, int64(len(key)+128+8*k))
	return view(ids)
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
func detectOffset(files []*FileAgg) int {
	if h, err := strconv.Atoi(tzHours); err == nil && h >= -14 && h <= 14 {
		return h * 3600
	}
	for _, fa := range files {
		if fa.OffSet {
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

func (a *Agg) regionTop(limit int, q url.Values) []NameCount {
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
		list[i].Href = "/?" + qWith(q, "region", list[i].Name, "page", "1").Encode()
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

func (a *Agg) serviceOptions(q url.Values) []NameCount {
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
		list[i].Href = "/?" + qWith(q, "service", list[i].Name, "page", "1").Encode()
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

func qWith(q url.Values, kv ...string) url.Values {
	v := url.Values{}
	for k, arr := range q {
		if len(arr) > 0 {
			v.Set(k, arr[0])
		}
	}
	for i := 0; i+1 < len(kv); i += 2 {
		v.Set(kv[i], kv[i+1])
	}
	return v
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
