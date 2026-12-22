package main

import (
	"html/template"
	"net/url"
	"strings"
	"time"
)

// LogFile 是 discoverLogFiles 产出的一个日志文件描述。
type LogFile struct {
	Key      string // 文件名，作为稳定标识
	Label    string
	Filename string
	Service  string // 独立访问日志的来源标注；主日志留空（靠行内 host）
	Offset   int    // 轮转序号，0=当前
	IsGz     bool
}

// Rec 是一条解析成功的访问日志。保留完整秒级时间戳与完整状态码，
// 为后续更细粒度统计做准备；IP/Host 经字典去重，避免引用整行日志。
type Rec struct {
	TS     int64  // 该行 $time_local 的 unix 秒
	IP     string // 去重后的字符串
	Cls    byte   // 状态码首位 2/3/4/5，0=未知
	Host   string // 去重后的字符串
	Off    int    // 该行记录的时区偏移
}

// chunk 是一次增量读取解析出的不可变记录块。
type chunk struct {
	start, end int64
	recs       []Rec
}

// FileAgg 是一个日志文件的解析快照。发布后内容只读，
// 追加时通过新增 chunk 生成新快照，正在使用旧快照的请求不受影响。
type FileAgg struct {
	Path    string
	Size    int64
	MTime   time.Time
	Ino     uint64
	Chunks  []*chunk
	First   int64
	Last    int64
	Offset  int
	OffSet  bool // Offset 是否来自真实日志行（区分 UTC 与未检测）
	Bad     int64
	LoadMs  int64
	ReadOff int64 // 已解析到的字节偏移（含 tail 之前的完整行）
	tail    []byte
	offSum  int64
	offCnt  int64
	Mem     int64 // 估算内存占用，供 LRU 预算
}

// Row 是聚合后按 IP 展示的一行。
type Row struct {
	IP       string
	Count    int
	Status   string // done | failed | pending | off
	Location string
	APISrc   string
	Region   string
	Country  string
	Province string
	Isp      string
	Service  string
	Services map[string]int
	BarPct   int
}

// Bucket 是趋势图的一个时间柱。
type Bucket struct {
	Key   int64
	Label string
	Sub   string
	Total int
	Err   int
	H     int
	EH    int
	Href  string
}

type NameCount struct {
	Name  string
	Count int
	Pct   int
	Href  string
}

// Agg 是一次报表聚合的完整快照，可被多请求共享（只读）。
type Agg struct {
	Rows    []*Row
	Hourly  map[int64]int
	HourErr map[int64]int
	Status  [6]int
	Services map[string]int
	Total   int
	Bad     int64
	Files   int
	First   int64
	Last    int64
	Offset  int
	SpendMs int64
	Scanned int

	// cacheKey 是本快照在报表缓存中的键，排序索引用它拼接自己的键。
	cacheKey string
	// qRef 返回渲染时注入的当前查询参数（仅 renderIndex 使用，聚合层为 nil）。
	qRef func() url.Values
}

type filters struct {
	Range   string
	From    string
	To      string
	Service string
	Region  string
	Q       string
	Sort    string
	Order   string
	Page    int
	Size    int
	Font    string
	Theme   string
}

// PageData 是模板渲染所需的全部数据，每请求一份。
type PageData struct {
	Agg        *Agg
	Rows       []*Row
	TotalRows  int
	Pages      int
	F          filters
	Q          url.Values
	Files      []LogFile
	TzOff      int
	TzLabel    string
	RangeLabel string
	Coverage   string
	Buckets    []Bucket
	RegionTop  []NameCount
	RegionOps  []NameCount
	ServiceOps []NameCount
	Running    bool
	QS         QueryStatus
	Version    string
	Pending    int
	MaxBucket  int
	HasPrev    bool
	HasNext    bool
	PrevPage   int
	NextPage   int
	PageWindow []int
	ShowJump   bool
}

// URL 基于当前查询参数覆盖指定键，空值表示删除该键。
func (p *PageData) URL(pairs ...string) string {
	v := url.Values{}
	for k, arr := range p.Q {
		if len(arr) > 0 {
			v.Set(k, arr[0])
		}
	}
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] == "" {
			v.Del(pairs[i])
		} else {
			v.Set(pairs[i], pairs[i+1])
		}
	}
	return "/?" + v.Encode()
}

func (p *PageData) SortURL(col string) string {
	order := "asc"
	if p.F.Sort == col && p.F.Order == "asc" {
		order = "desc"
	}
	return p.URL("sort", col, "order", order, "page", "1")
}

func (p *PageData) Arrow(col string) string {
	if p.F.Sort != col {
		return "↕"
	}
	if p.F.Order == "desc" {
		return "↓"
	}
	return "↑"
}

func (p *PageData) Nfmt(n int) template.HTML { return template.HTML(groupNum(n)) }

func groupNum(n int) string {
	neg := n < 0
	if neg {
		n = -n
	}
	s := itoa(n)
	var parts []string
	for len(s) > 3 {
		parts = append([]string{s[len(s)-3:]}, parts...)
		s = s[:len(s)-3]
	}
	parts = append([]string{s}, parts...)
	out := strings.Join(parts, ",")
	if neg {
		return "-" + out
	}
	return out
}
