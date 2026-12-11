package main

import (
	"bufio"
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"

	"github.com/gin-gonic/gin"
	_ "github.com/mattn/go-sqlite3"
)

// ==================== 配置 ====================

const (
	cacheTTL = 30 * 24 * 3600 // IP→属地 缓存有效期
	failTTL  = 6 * 3600       // 查询失败冷却
	maxRetry = 3              // 单个 IP 最多重试轮数（每轮并发查全部来源）

	unknownRegion = "未查询" // 属地分布里没有缓存结果的分组名
)

var (
	logDir   = envOr("LOG_DIR", "/var/log/nginx")
	dbPath   = envOr("DB_PATH", "data/data.db")
	port     = envOr("PORT", "60419")
	lookupOn = envOr("LOOKUP", "1") != "0"
	tzHours  = envOr("TZ_OFFSET", "") // 留空则从日志自身的 $time_local 偏移推断
)

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// ==================== 全局状态 ====================

var db *sql.DB

type QueryStatus struct {
	Total     int     `json:"total"`
	Done      int     `json:"done"`
	Running   bool    `json:"running"`
	API       string  `json:"api"`
	Retry     int     `json:"retry"`
	NextRetry float64 `json:"next_retry"`
}

var (
	qStatus QueryStatus
	qMu     sync.Mutex
)

// ==================== 属地缓存 ====================

type DBRow struct {
	Location string
	APISrc   string
	Failed   bool
	Country  string
	Province string
	Isp      string
}

var ipCache = map[string]*DBRow{}

// 后台查询协程写、请求处理读，没有锁的话 Go 会直接 fatal "concurrent map writes"。
var cacheMu sync.RWMutex

func initDB() {
	os.MkdirAll(filepath.Dir(dbPath), 0755)
	var err error
	db, err = sql.Open("sqlite3", dbPath)
	if err != nil {
		log.Fatal(err)
	}
	db.Exec(`CREATE TABLE IF NOT EXISTS ip_cache (
		ip TEXT PRIMARY KEY, location TEXT, api_source TEXT, timestamp INTEGER,
		country TEXT, province TEXT, isp TEXT, failed INTEGER DEFAULT 0)`)

	// 旧库缺列时补齐，与 Python 实现保持一致的迁移语义。
	have := map[string]bool{}
	if rows, err := db.Query("PRAGMA table_info(ip_cache)"); err == nil {
		for rows.Next() {
			var cid int
			var name, typ string
			var notnull, pk int
			var dflt interface{}
			if rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk) == nil {
				have[name] = true
			}
		}
		rows.Close()
	}
	for _, col := range []string{"country TEXT", "province TEXT", "isp TEXT", "failed INTEGER DEFAULT 0"} {
		if !have[strings.Fields(col)[0]] {
			db.Exec("ALTER TABLE ip_cache ADD COLUMN " + col)
		}
	}

	backfillRegions()
	loadIPCache()
}

func loadIPCache() {
	rows, err := db.Query("SELECT ip, location, api_source, timestamp, IFNULL(country,''), " +
		"IFNULL(province,''), IFNULL(isp,''), IFNULL(failed,0) FROM ip_cache")
	if err != nil {
		return
	}
	defer rows.Close()
	cache := map[string]*DBRow{}
	now := time.Now().Unix()
	for rows.Next() {
		var ip, loc, api, c, p, isp string
		var ts, failed int64
		if rows.Scan(&ip, &loc, &api, &ts, &c, &p, &isp, &failed) != nil {
			continue
		}
		if now-ts > int64(cacheTTL) {
			continue
		}
		if failed == 1 && now-ts > int64(failTTL) {
			continue // 失败记录过期后重新排队
		}
		cache[ip] = &DBRow{Location: loc, APISrc: api, Failed: failed == 1, Country: c, Province: p, Isp: isp}
	}
	cacheMu.Lock()
	ipCache = cache
	cacheMu.Unlock()
}

func dbGet(ip string) (*DBRow, bool) {
	cacheMu.RLock()
	defer cacheMu.RUnlock()
	r, ok := ipCache[ip]
	return r, ok
}

// cacheEntries 取一份指针快照，让一次请求内的迭代视图保持一致。
func cacheEntries() map[string]*DBRow {
	cacheMu.RLock()
	defer cacheMu.RUnlock()
	out := make(map[string]*DBRow, len(ipCache))
	for k, v := range ipCache {
		out[k] = v
	}
	return out
}

func dbSet(ip, location, apiSource string) {
	c, p, isp := normalizeLocation(location)
	db.Exec("INSERT OR REPLACE INTO ip_cache VALUES (?,?,?,?,?,?,?,0)",
		ip, location, apiSource, time.Now().Unix(), c, p, isp)
	cacheMu.Lock()
	ipCache[ip] = &DBRow{Location: location, APISrc: apiSource, Country: c, Province: p, Isp: isp}
	cacheMu.Unlock()
}

func dbFail(ip string) {
	db.Exec("INSERT OR REPLACE INTO ip_cache VALUES (?,?,?,?,?,?,?,1)",
		ip, "", "", time.Now().Unix(), "", "", "")
	cacheMu.Lock()
	ipCache[ip] = &DBRow{Failed: true}
	cacheMu.Unlock()
}

// backfillRegions 复用已缓存的文本属地补齐结构化列，纯字符串处理、不产生网络请求。
func backfillRegions() {
	rows, err := db.Query("SELECT ip, location FROM ip_cache " +
		"WHERE (country IS NULL OR country='') AND location <> ''")
	if err != nil {
		return
	}
	type item struct{ ip, loc string }
	var todo []item
	for rows.Next() {
		var ip, loc string
		if rows.Scan(&ip, &loc) == nil {
			todo = append(todo, item{ip, loc})
		}
	}
	rows.Close()
	if len(todo) == 0 {
		return
	}
	tx, err := db.Begin()
	if err != nil {
		return
	}
	st, err := tx.Prepare("UPDATE ip_cache SET country=?, province=?, isp=? WHERE ip=?")
	if err != nil {
		tx.Rollback()
		return
	}
	n := 0
	for _, it := range todo {
		c, p, isp := normalizeLocation(it.loc)
		if _, err := st.Exec(c, p, isp, it.ip); err == nil {
			n++
		}
	}
	st.Close()
	tx.Commit()
	if n > 0 {
		log.Printf("已为 %d 条历史属地补齐结构化字段", n)
	}
}

// ==================== 地区归一化 ====================

var countryList = []string{
	"中国", "美国", "英国", "俄罗斯", "德国", "日本", "韩国", "新加坡", "香港", "澳门", "台湾",
	"法国", "印度", "加拿大", "澳大利亚", "巴西", "荷兰", "爱尔兰", "瑞士", "南非",
	"意大利", "西班牙", "葡萄牙", "奥地利", "比利时", "瑞典", "挪威", "丹麦", "芬兰", "波兰",
	"捷克", "希腊", "土耳其", "泰国", "越南", "马来西亚", "印度尼西亚", "菲律宾", "新西兰",
	"乌克兰", "匈牙利", "罗马尼亚", "保加利亚", "克罗地亚", "塞尔维亚", "爱沙尼亚", "拉脱维亚", "立陶宛",
	"白俄罗斯", "阿塞拜疆", "哈萨克斯坦", "乌兹别克斯坦", "阿联酋", "沙特阿拉伯", "以色列", "伊朗", "伊拉克",
	"卡塔尔", "科威特", "埃及", "尼日利亚", "肯尼亚", "摩洛哥", "墨西哥", "阿根廷", "智利", "哥伦比亚",
	"秘鲁", "委内瑞拉", "巴基斯坦", "孟加拉国", "斯里兰卡", "尼泊尔", "柬埔寨", "缅甸", "老挝", "蒙古",
}

var provinceList = []string{
	"北京", "上海", "天津", "重庆", "广东", "浙江", "江苏", "山东", "河南", "河北",
	"四川", "湖北", "湖南", "福建", "安徽", "辽宁", "吉林", "黑龙江", "山西", "陕西",
	"甘肃", "青海", "台湾", "内蒙古", "广西", "西藏", "宁夏", "新疆", "香港", "澳门",
	"海南", "江西", "贵州", "云南",
}

var ispKeywords = []string{
	"电信", "联通", "移动", "铁通", "教育网", "科技网", "广电", "鹏博士", "长城宽带",
	"阿里", "腾讯", "华为", "亚马逊", "谷歌", "微软", "Cloudflare", "Akamai",
}

// normalizeLocation 兼容各来源不一致的文本格式：
// "中国 福建 厦门 [移动]"、"美国弗吉尼亚圣何塞"、"浙江省杭州市"、"北京市北京市 [BGP多线]"。
func normalizeLocation(text string) (country, province, isp string) {
	s := strings.TrimSpace(text)
	if s == "" {
		return "", "", ""
	}
	if i := strings.Index(s, "["); i >= 0 {
		isp = strings.TrimSuffix(strings.TrimSpace(s[i+1:]), "]")
		s = strings.TrimSpace(s[:i])
	}
	rest := s
	for _, c := range countryList {
		if strings.HasPrefix(rest, c) {
			country = c
			rest = strings.TrimSpace(rest[len(c):])
			break
		}
	}
	if country == "" || country == "中国" {
		for _, p := range provinceList {
			if strings.HasPrefix(rest, p) {
				province = p
				if country == "" {
					country = "中国"
				}
				break
			}
		}
	}
	if country == "" && rest != "" {
		// 未命中已知国家：取首个可读片段作为地区键，避免全部堆进"未知"。
		country = strings.Fields(rest)[0]
	}
	if isp != "" {
		isp = simplifyISP(isp)
	}
	return country, province, isp
}

// regionKey 是下拉框与地区分布使用的分组键：中国按省，其余按国家。
func regionKey(r *DBRow) string {
	if r == nil {
		return "未知地区"
	}
	if r.Country == "中国" && r.Province != "" {
		return r.Province
	}
	if r.Country != "" {
		return r.Country
	}
	if r.Province != "" {
		return r.Province
	}
	return "未知地区"
}

func simplifyISP(s string) string {
	for _, k := range ispKeywords {
		if strings.Contains(s, k) {
			return k
		}
	}
	if len([]rune(s)) > 15 {
		return string([]rune(s)[:15])
	}
	return s
}

// ==================== 日志文件发现 ====================

type LogFile struct {
	Key      string // 文件名，作为稳定标识
	Label    string
	Filename string
	Service  string // 独立访问日志的来源标注；主日志留空（靠行内 host）
	Offset   int    // 轮转序号，0=当前
	IsGz     bool
}

// 匹配 access.log / mc_resource_access.log / foo.access.log 及其 .N / .N.gz 轮转
var accessFileRe = regexp.MustCompile(`^(.*)\.(access|main)\.log(\.(\d+))?(\.gz)?$`)
var bareAccessRe = regexp.MustCompile(`^access\.log(\.(\d+))?(\.gz)?$`)
var skipFileRe = regexp.MustCompile(`(^|[._-])error([._-]|$)`)

func discoverLogFiles() []LogFile {
	ents, err := os.ReadDir(logDir)
	if err != nil {
		return nil
	}
	var out []LogFile
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if skipFileRe.MatchString(name) {
			continue
		}
		var stem string
		var off int
		var isGz bool
		if m := bareAccessRe.FindStringSubmatch(name); m != nil {
			off, _ = strconv.Atoi(m[2])
			isGz = m[3] == ".gz"
		} else if m := accessFileRe.FindStringSubmatch(name); m != nil {
			stem = m[1]
			off, _ = strconv.Atoi(m[4])
			isGz = m[5] == ".gz"
		} else {
			continue
		}
		svc := ""
		if stem != "" {
			svc = strings.TrimSuffix(strings.TrimSuffix(stem, "_"), "-")
		}
		out = append(out, LogFile{
			Key:      name,
			Label:    strings.TrimSuffix(strings.TrimSuffix(name, ".gz"), fmt.Sprintf(".%d", off)),
			Filename: name,
			Service:  svc,
			Offset:   off,
			IsGz:     isGz,
		})
	}
	// 主日志在前，随后各服务按名字与轮转序号排序。
	sort.Slice(out, func(i, j int) bool {
		if out[i].Service != out[j].Service {
			if out[i].Service == "" {
				return true
			}
			if out[j].Service == "" {
				return false
			}
			return out[i].Service < out[j].Service
		}
		return out[i].Offset < out[j].Offset
	})
	return out
}

// ==================== 日志解析 ====================

type Rec struct {
	IP   string
	Hour int64 // 对齐到整小时的 unix 秒
	Cls  byte  // 状态码首位 2/3/4/5，0=未知
	Host string
	Off  int // 该行记录的时区偏移
}

type FileAgg struct {
	Path   string
	Size   int64
	MTime  time.Time
	Recs   []Rec
	First  int64
	Last   int64
	Offset int
	Bad    int
	LoadMs int64
}

var (
	fileMu    sync.Mutex
	fileCache = map[string]*FileAgg{}
)

var monthNum = map[string]int{
	"Jan": 1, "Feb": 2, "Mar": 3, "Apr": 4, "May": 5, "Jun": 6,
	"Jul": 7, "Aug": 8, "Sep": 9, "Oct": 10, "Nov": 11, "Dec": 12,
}

// parseTimeLocal 解析 nginx $time_local："11/Dec/2026:00:01:02 +0800"
func parseTimeLocal(s string) (int64, int, bool) {
	if len(s) < 20 {
		return 0, 0, false
	}
	dd, e1 := strconv.Atoi(s[0:2])
	mo, ok := monthNum[s[3:6]]
	yyyy, e2 := strconv.Atoi(s[7:11])
	hh, e3 := strconv.Atoi(s[12:14])
	mm, e4 := strconv.Atoi(s[15:17])
	ss, e5 := strconv.Atoi(s[18:20])
	if e1 != nil || !ok || e2 != nil || e3 != nil || e4 != nil || e5 != nil {
		return 0, 0, false
	}
	off := 0
	if len(s) >= 25 && s[20] == ' ' && (s[21] == '+' || s[21] == '-') {
		sh, h1 := strconv.Atoi(s[22:24])
		sm, h2 := strconv.Atoi(s[24:26])
		if h1 == nil && h2 == nil {
			off = sh*3600 + sm*60
			if s[21] == '-' {
				off = -off
			}
		}
	}
	if hh > 23 || mm > 59 || ss > 59 || dd > 31 {
		return 0, 0, false
	}
	t := time.Date(yyyy, time.Month(mo), dd, hh, mm, ss, 0, time.FixedZone("", off))
	return t.Unix(), off, true
}

var ipv4Re = regexp.MustCompile(`^\d{1,3}(\.\d{1,3}){3}$`)

func validIP(s string) bool {
	if ipv4Re.MatchString(s) {
		for _, p := range strings.Split(s, ".") {
			if len(p) > 1 && p[0] == '0' {
				return false
			}
			if n, _ := strconv.Atoi(p); n > 255 {
				return false
			}
		}
		return true
	}
	if strings.Contains(s, ":") && len(s) <= 45 && !strings.ContainsAny(s, " \t\"[]%") {
		for _, r := range s {
			if !(r == ':' || r == '.' || (r >= '0' && r <= '9') ||
				(r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
				return false
			}
		}
		return true
	}
	return false
}

// parseAccessLine 提取 IP / 时间 / 状态码类别；若行尾带扩展字段 host=xxx 一并取出。
func parseAccessLine(line string) (ip string, ts int64, cls byte, host string, off int, ok bool) {
	sp := strings.IndexByte(line, ' ')
	if sp <= 0 {
		return
	}
	cand := line[:sp]
	if !validIP(cand) {
		return
	}
	lb := strings.IndexByte(line, '[')
	if lb < 0 || len(line) < lb+21 {
		return
	}
	t, o, pOk := parseTimeLocal(line[lb+1 : min(len(line), lb+27)])
	if !pOk {
		return
	}
	ip, ts, off = cand, t, o
	if q1 := strings.IndexByte(line, '"'); q1 > 0 {
		if rel := strings.IndexByte(line[q1+1:], '"'); rel > 0 {
			f := strings.Fields(line[q1+1+rel+1:])
			if len(f) > 0 {
				if n, err := strconv.Atoi(f[0]); err == nil && n > 99 && n < 600 {
					cls = byte(n / 100)
				}
			}
		}
	}
	if i := strings.LastIndex(line, " host="); i >= 0 {
		h := strings.TrimSpace(line[i+6:])
		if j := strings.IndexByte(h, ' '); j > 0 {
			h = h[:j]
		}
		if len(h) <= 253 && !strings.ContainsAny(h, "\"[ ]") {
			host = h
		}
	}
	ok = true
	return
}

// loadFile 解析单个日志文件，按 size+mtime 复用缓存。
func loadFile(lf LogFile) *FileAgg {
	path := filepath.Join(logDir, lf.Filename)
	fi, err := os.Stat(path)
	if err != nil {
		return nil
	}
	fileMu.Lock()
	if c, hit := fileCache[path]; hit && c.Size == fi.Size() && c.MTime.Equal(fi.ModTime()) {
		fileMu.Unlock()
		return c
	}
	fileMu.Unlock()

	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var r io.Reader = f
	if lf.IsGz {
		gr, err := gzip.NewReader(f)
		if err != nil {
			return nil
		}
		defer gr.Close()
		r = gr
	}

	t0 := time.Now()
	agg := &FileAgg{Path: path, Size: fi.Size(), MTime: fi.ModTime()}
	agg.Recs = make([]Rec, 0, 4096)
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	offSum, offCnt := 0, 0
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		ip, ts, cls, host, off, ok := parseAccessLine(line)
		if !ok {
			agg.Bad++
			continue
		}
		h := ts - ts%3600
		agg.Recs = append(agg.Recs, Rec{IP: ip, Hour: h, Cls: cls, Host: host, Off: off})
		if agg.First == 0 || ts < agg.First {
			agg.First = ts
		}
		if ts > agg.Last {
			agg.Last = ts
		}
		offSum += off
		offCnt++
	}
	if offCnt > 0 {
		agg.Offset = offSum / offCnt
	}
	agg.LoadMs = time.Since(t0).Milliseconds()

	fileMu.Lock()
	if len(fileCache) > 96 {
		fileCache = map[string]*FileAgg{}
	}
	fileCache[path] = agg
	fileMu.Unlock()
	return agg
}

// 日志时区：优先环境变量，其次日志自身 $time_local 的多数偏移，最后退回 UTC+8。
func detectOffset(files []LogFile) int {
	if h, err := strconv.Atoi(tzHours); err == nil && h >= -14 && h <= 14 {
		return h * 3600
	}
	for _, lf := range files {
		if fa := loadFile(lf); fa != nil && fa.Offset != 0 {
			return fa.Offset
		}
	}
	return 8 * 3600
}

// ==================== 聚合 ====================

type Row struct {
	IP       string
	Count    int
	Status   string // done | failed | pending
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

type Agg struct {
	Rows     []*Row
	Hourly   map[int64]int
	HourErr  map[int64]int
	Status   [6]int
	Services map[string]int
	Total    int
	Bad      int
	Files    int
	First    int64
	Last     int64
	Offset   int
	SpendMs  int64
	Scanned  int
	curQ     url.Values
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

func dayStart(ts int64, off int) int64 { return (ts + int64(off)) / 86400 * 86400 }

// parseDate 接受 "2026-12-11"（整天）与 "2026-12-11T14"（整小时），返回区间起点。
func parseDate(s string, off int) (int64, int64, bool) {
	if s == "" {
		return 0, 0, false
	}
	if t, err := time.Parse("2006-01-02T15", s); err == nil {
		st := t.Unix() - int64(off)
		return st, st + 3600, true
	}
	if t, err := time.Parse("2006-01-02", s); err == nil {
		st := t.Unix() - int64(off)
		return st, st + 86400, true
	}
	return 0, 0, false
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
		from, _, ok1 := parseDate(f.From, off)
		_, to, ok2 := parseDate(f.To, off)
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

// rangeText 把自定义区间渲染成可读标签，小时精度和整天精度分开处理。
func rangeText(from, to int64, off int, f filters) string {
	zone := time.FixedZone("", off)
	hourly := strings.Contains(f.From, "T") || strings.Contains(f.To, "T")
	layout := "2006-01-02"
	short := "01-02"
	if hourly {
		layout = "2006-01-02 15时"
		short = "01-02 15时"
	}
	a := time.Unix(from, 0).In(zone)
	b := time.Unix(to-1, 0).In(zone) // 闭区间末点，便于判断是否同一天/同一小时
	switch {
	case f.From == "" && f.To != "":
		return "最早 → " + b.Format(layout)
	case f.To == "" && f.From != "":
		return a.Format(layout) + " → 最新"
	case a.Format(layout) == b.Format(layout):
		return b.Format(short)
	default:
		return a.Format(short) + " → " + b.Format(short)
	}
}

func nz(s, alt string) string {
	if s == "" {
		return alt
	}
	return s
}

// buildAgg 扫描范围内的记录，一次产出表格、趋势、状态码与服务分布。
func buildAgg(files []LogFile, f filters, from, to int64) *Agg {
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

	maxPerIP := map[string]int{}
	byIP := map[string]*Row{}

	for _, lf := range files {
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
		for _, rec := range fa.Recs {
			if rec.Hour < from || rec.Hour >= to {
				continue
			}
			a.Scanned++
			svc := rec.Host
			if svc == "" {
				svc = lf.Service
			}
			if svc == "" {
				svc = "未标注"
			}
			if f.Service != "" && f.Service != "all" && f.Service != svc {
				continue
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
					continue
				}
			}
			r, ok := byIP[rec.IP]
			if !ok {
				r = &Row{IP: rec.IP, Services: map[string]int{}}
				byIP[rec.IP] = r
				a.Rows = append(a.Rows, r)
			}
			r.Count++
			r.Services[svc]++
			a.Total++
			a.Hourly[rec.Hour]++
			if rec.Cls == 4 || rec.Cls == 5 {
				a.HourErr[rec.Hour]++
			}
			a.Status[rec.Cls]++
			a.Services[svc]++
		}
	}

	for _, r := range byIP {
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
		if maxPerIP[r.Service] < r.Count {
			maxPerIP[r.Service] = r.Count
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
			key = dayStart(k, offset)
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
	zone := time.FixedZone("", offset)
	out := make([]Bucket, 0, len(order))
	for _, k := range order {
		t := time.Unix(k, 0).In(zone)
		b := Bucket{Key: k, Total: sums[k], Err: errs[k]}
		if hourly {
			b.Label = t.Format("15")
			b.Sub = t.Format("01-02 15时")
		} else {
			b.Label = t.Format("01-02")
			b.Sub = t.Format("2006-01-02")
		}
		b.H = b.Total * 100 / max
		if b.H < 1 && b.Total > 0 {
			b.H = 1
		}
		b.EH = 0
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
	sort.Slice(list, func(i, j int) bool {
		if list[i].Count != list[j].Count {
			return list[i].Count > list[j].Count
		}
		return list[i].Name < list[j].Name
	})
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
	sort.Slice(list, func(i, j int) bool {
		if list[i].Count != list[j].Count {
			return list[i].Count > list[j].Count
		}
		return list[i].Name < list[j].Name
	})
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
	sort.Slice(list, func(i, j int) bool {
		if list[i].Count != list[j].Count {
			return list[i].Count > list[j].Count
		}
		return list[i].Name < list[j].Name
	})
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

func (a *Agg) qWith(kv ...string) url.Values {
	v := url.Values{}
	for k, arr := range a.curQ {
		if len(arr) > 0 {
			v.Set(k, arr[0])
		}
	}
	for i := 0; i+1 < len(kv); i += 2 {
		v.Set(kv[i], kv[i+1])
	}
	return v
}

// ==================== 页面 ====================

var tmpl *template.Template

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
	s := strconv.Itoa(n)
	if n < 0 {
		s = strconv.Itoa(-n)
	}
	var parts []string
	for len(s) > 3 {
		parts = append([]string{s[len(s)-3:]}, parts...)
		s = s[:len(s)-3]
	}
	return strings.Join(append([]string{s}, parts...), ",")
}

func renderIndex(c *gin.Context) *PageData {
	f := filters{
		Range:   c.DefaultQuery("range", "7d"),
		From:    c.Query("from"),
		To:      c.Query("to"),
		Service: c.Query("service"),
		Region:  c.Query("region"),
		Q:       strings.TrimSpace(c.Query("q")),
		Sort:    c.DefaultQuery("sort", "count"),
		Order:   c.DefaultQuery("order", "desc"),
		Font:    c.DefaultQuery("font", "enabled"),
		Theme:   c.DefaultQuery("theme", "system"),
	}
	f.Page, _ = strconv.Atoi(c.DefaultQuery("page", "1"))
	if f.Page < 1 {
		f.Page = 1
	}
	f.Size, _ = strconv.Atoi(c.DefaultQuery("page_size", "100"))
	switch f.Size {
	case 25, 50, 200, 500, 1000:
	default:
		f.Size = 100
	}
	switch f.Range {
	case "today", "yesterday", "3d", "7d", "14d", "30d", "all", "custom":
	default:
		f.Range = "7d"
	}
	if f.Range == "custom" && (f.From == "" && f.To == "") {
		f.Range = "7d"
	}

	files := discoverLogFiles()
	off := detectOffset(files)
	from, to, rangeLabel := f.resolveRange(off)
	agg := buildAgg(files, f, from, to)

	tzLabel := tzText(off)

	isDesc := f.Order == "desc"
	sort.SliceStable(agg.Rows, func(i, j int) bool {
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
	})

	total := len(agg.Rows)
	pages := (total + f.Size - 1) / f.Size
	if pages < 1 {
		pages = 1
	}
	if f.Page > pages {
		f.Page = pages
	}
	start := (f.Page - 1) * f.Size
	if start > total {
		start = total
	}
	end := start + f.Size
	if end > total {
		end = total
	}
	view := agg.Rows[start:end]

	pending := 0
	for _, r := range view {
		if r.Status == "pending" {
			pending++
		}
	}
	if pending > 0 && lookupOn {
		startPending(agg.Rows)
	}

	cover := "无可用日志"
	if agg.First != 0 {
		zone := time.FixedZone("", off)
		cover = time.Unix(agg.First, 0).In(zone).Format("2006-01-02 15:04") + " ~ " +
			time.Unix(agg.Last, 0).In(zone).Format("2006-01-02 15:04")
	}

	q := url.Values{}
	for k, arr := range c.Request.URL.Query() {
		if len(arr) > 0 {
			q.Set(k, arr[0])
		}
	}
	q.Set("range", f.Range)
	q.Set("sort", f.Sort)
	q.Set("order", f.Order)
	q.Set("page", strconv.Itoa(f.Page))
	q.Set("page_size", strconv.Itoa(f.Size))
	q.Set("font", f.Font)
	q.Set("theme", f.Theme)
	for _, kv := range [][2]string{
		{"service", f.Service}, {"region", f.Region}, {"q", f.Q},
		{"from", f.From}, {"to", f.To},
	} {
		if kv[1] != "" {
			q.Set(kv[0], kv[1])
		} else {
			q.Del(kv[0])
		}
	}
	agg.curQ = q

	buckets := agg.buckets(off)
	maxBucket := 1
	for _, b := range buckets {
		if b.Total > maxBucket {
			maxBucket = b.Total
		}
	}
	for i := range buckets {
		buckets[i].Href = bucketHref(f, buckets[i], off)
	}

	regionTop := agg.regionTop(8)

	win := []int{}
	lo, hi := f.Page-2, f.Page+2
	if hi-lo < 4 {
		hi = lo + 4
	}
	if lo < 1 {
		hi += 1 - lo
		lo = 1
	}
	if hi > pages {
		lo -= hi - pages
		hi = pages
	}
	if lo < 1 {
		lo = 1
	}
	for i := lo; i <= hi; i++ {
		win = append(win, i)
	}

	qMu.Lock()
	qs := qStatus
	qMu.Unlock()

	return &PageData{
		Agg:        agg,
		Rows:       view,
		TotalRows:  total,
		Pages:      pages,
		F:          f,
		Q:          q,
		Files:      files,
		TzOff:      off,
		TzLabel:    tzLabel,
		RangeLabel: rangeLabel,
		Coverage:   cover,
		Buckets:    buckets,
		RegionTop:  regionTop,
		RegionOps:  agg.regionOptions(),
		ServiceOps: agg.serviceOptions(),
		Running:    qs.Running,
		QS:         qs,
		Version:    Version,
		Pending:    pending,
		MaxBucket:  maxBucket,
		HasPrev:    f.Page > 1,
		HasNext:    f.Page < pages,
		PrevPage:   f.Page - 1,
		NextPage:   f.Page + 1,
		PageWindow: win,
		ShowJump:   pages > 8,
	}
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
		return fmt.Sprintf("UTC%s%d", sign, h)
	}
	return fmt.Sprintf("UTC%s%d:%02d", sign, h, m)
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
	t := time.Unix(b.Key, 0).In(time.FixedZone("", off))
	hourly := strings.Contains(b.Sub, "时")
	if hourly {
		v.Set("from", t.Format("2006-01-02T15"))
		v.Set("to", t.Format("2006-01-02T15"))
	} else {
		v.Set("from", t.Format("2006-01-02"))
		v.Set("to", t.Format("2006-01-02"))
	}
	return "/?" + v.Encode()
}

func startPending(rows []*Row) {
	qMu.Lock()
	if qStatus.Running {
		qMu.Unlock()
		return
	}
	qMu.Unlock()
	var ips []string
	for _, r := range rows {
		if r.Status == "pending" {
			ips = append(ips, r.IP)
		}
	}
	if len(ips) == 0 {
		return
	}
	go queryIPsBackground(ips)
}

func statusHandler(c *gin.Context) {
	qMu.Lock()
	defer qMu.Unlock()
	c.JSON(http.StatusOK, qStatus)
}

func locationsHandler(c *gin.Context) {
	res := make(map[string]map[string]string)
	for _, ip := range strings.Split(c.Query("ips"), ",") {
		ip = strings.TrimSpace(ip)
		if ip == "" {
			continue
		}
		// 每个请求的 IP 都要有回话，否则前端会一直轮询未命中的地址。
		r, ok := dbGet(ip)
		switch {
		case ok && r.Failed:
			res[ip] = map[string]string{"status": "failed", "location": "查询失败", "api_source": r.APISrc}
		case ok && r.Location != "":
			res[ip] = map[string]string{
				"status": "done", "location": r.Location, "api_source": r.APISrc, "region": regionKey(r),
			}
		case !lookupOn:
			res[ip] = map[string]string{"status": "off", "location": "未启用查询"}
		default:
			res[ip] = map[string]string{"status": "pending"}
		}
	}
	c.JSON(http.StatusOK, res)
}

func indexHandler(c *gin.Context) {
	pd := renderIndex(c)
	c.Header("Content-Type", "text/html; charset=utf-8")
	if err := tmpl.ExecuteTemplate(c.Writer, "index.html", pd); err != nil {
		log.Printf("render index: %v", err)
	}
}

func partialHandler(c *gin.Context) {
	pd := renderIndex(c)
	c.Header("Content-Type", "text/html; charset=utf-8")
	if err := tmpl.ExecuteTemplate(c.Writer, "main.html", pd); err != nil {
		log.Printf("render partial: %v", err)
	}
}

// ==================== IP 查询来源 ====================

var countryMap = map[string]string{
	"China": "中国", "United States": "美国", "United Kingdom": "英国",
	"Russia": "俄罗斯", "Germany": "德国", "Japan": "日本",
	"South Korea": "韩国", "Singapore": "新加坡", "Hong Kong": "香港",
	"Taiwan": "台湾", "France": "法国", "India": "印度",
	"Canada": "加拿大", "Australia": "澳大利亚", "Brazil": "巴西",
	"Netherlands": "荷兰", "Ireland": "爱尔兰", "Switzerland": "瑞士",
	"South Africa": "南非",
}

func normLoc(country, region, city, isp string) string {
	var parts []string
	cn := countryMap[country]
	if cn == "" {
		cn = country
	}
	if cn == "中国" {
		if region != "" {
			parts = append(parts, region)
		}
	} else if cn != "" {
		parts = append(parts, cn)
		if region != "" && region != country {
			parts = append(parts, region)
		}
	}
	if city != "" {
		parts = append(parts, city)
	}
	result := strings.Join(parts, " ")
	if isp != "" {
		if ispTxt := simplifyISP(isp); ispTxt != "" {
			result += " [" + ispTxt + "]"
		}
	}
	return strings.TrimSpace(result)
}

var httpClient = &http.Client{Timeout: 8 * time.Second}

func httpGet(u string) ([]byte, error) {
	req, _ := http.NewRequest("GET", u, nil)
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	return io.ReadAll(io.LimitReader(resp.Body, 1<<20))
}

var (
	cipAddrRe = regexp.MustCompile(`地址\s*:\s*(.+)`)
	cipIspRe  = regexp.MustCompile(`运营商\s*:\s*(.+)`)
)

func fetchCIP(ip string) string {
	body, err := httpGet("http://www.cip.cc/" + ip)
	if err != nil {
		return ""
	}
	text := string(body)
	am := cipAddrRe.FindStringSubmatch(text)
	if am == nil {
		return ""
	}
	result := strings.TrimSpace(am[1])
	if im := cipIspRe.FindStringSubmatch(text); im != nil {
		if ispTxt := simplifyISP(strings.TrimSpace(im[1])); ispTxt != "" {
			result += " [" + ispTxt + "]"
		}
	}
	return result
}

func fetchBaidu(ip string) string {
	body, err := httpGet("https://opendata.baidu.com/api.php?co=&resource_id=6006&oe=utf8&query=" + ip)
	if err != nil {
		return ""
	}
	var data struct {
		Status string `json:"status"`
		Data   []struct {
			Location string `json:"location"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &data) != nil || data.Status != "0" || len(data.Data) == 0 {
		return ""
	}
	parts := strings.Fields(data.Data[0].Location)
	if len(parts) == 0 {
		return ""
	}
	result := parts[0]
	if len(parts) > 1 {
		if ispTxt := simplifyISP(parts[1]); ispTxt != "" {
			result += " [" + ispTxt + "]"
		}
	}
	return result
}

func jsonStr(data map[string]interface{}, k string) string {
	if v, ok := data[k].(string); ok {
		return v
	}
	return ""
}

func fetchIPSB(ip string) string {
	body, err := httpGet("https://api.ip.sb/geoip/" + ip)
	if err != nil {
		return ""
	}
	var data map[string]interface{}
	if json.Unmarshal(body, &data) != nil {
		return ""
	}
	return normLoc(jsonStr(data, "country"), jsonStr(data, "region"), jsonStr(data, "city"), jsonStr(data, "isp"))
}

func fetchPconline(ip string) string {
	body, err := httpGet("https://whois.pconline.com.cn/ipJson.jsp?ip=" + ip + "&json=true")
	if err != nil {
		return ""
	}
	utf8, _, err := transform.Bytes(simplifiedchinese.GBK.NewDecoder(), body)
	if err != nil {
		utf8 = body
	}
	var data map[string]interface{}
	if json.Unmarshal(utf8, &data) != nil {
		return ""
	}
	pro, city := jsonStr(data, "pro"), jsonStr(data, "city")
	if pro == "" {
		return ""
	}
	return strings.TrimSpace(pro + " " + city)
}

func fetchIPWhois(ip string) string {
	body, err := httpGet("https://ipwhois.app/json/" + ip)
	if err != nil {
		return ""
	}
	var data map[string]interface{}
	if json.Unmarshal(body, &data) != nil {
		return ""
	}
	return normLoc(jsonStr(data, "country"), jsonStr(data, "region"), jsonStr(data, "city"), jsonStr(data, "isp"))
}

func fetchIPAPI(ip string) string {
	body, err := httpGet("http://demo.ip-api.com/json/" + ip + "?fields=66842623&lang=zh-CN")
	if err != nil {
		return ""
	}
	var data map[string]interface{}
	if json.Unmarshal(body, &data) != nil {
		return ""
	}
	if data["status"] != "success" {
		return ""
	}
	return normLoc(jsonStr(data, "country"), jsonStr(data, "regionName"), jsonStr(data, "city"), jsonStr(data, "isp"))
}

type apiDef struct {
	name string
	fn   func(string) string
	pref int // 数字小者优先，避免属地文本格式随竞态结果漂移
}

var apis = []apiDef{
	{"cip", fetchCIP, 0},
	{"ip.sb", fetchIPSB, 1},
	{"ipwhois", fetchIPWhois, 1},
	{"ip-api", fetchIPAPI, 1},
	{"pconline", fetchPconline, 2},
	{"baidu", fetchBaidu, 3},
}

type apiResult struct {
	loc  string
	name string
	pref int
}

func fetchLocationWithSource(ip string) (location, apiName string) {
	// 🌐 并发查询全部来源，按来源优先级择优；同一批 IP 的文本格式因此保持稳定。
	ch := make(chan apiResult, len(apis))
	for _, a := range apis {
		go func(a apiDef) {
			ch <- apiResult{a.fn(ip), a.name, a.pref}
		}(a)
	}
	var best apiResult
	// 每个协程必定上报一次（失败也上报），否则来源不全时这里永远收不齐、worker 泄漏。
	for i := 0; i < len(apis); i++ {
		r := <-ch
		if r.loc == "" {
			continue
		}
		if best.loc == "" || r.pref < best.pref {
			best = r
		}
	}
	return best.loc, best.name
}

// ==================== 后台查询 ====================

func queryIPsBackground(ips []string) {
	qMu.Lock()
	if qStatus.Running {
		qMu.Unlock()
		return
	}
	qStatus = QueryStatus{Total: len(ips), Running: true}
	qMu.Unlock()

	for idx, ip := range ips {
		if r, ok := dbGet(ip); ok && (r.Location != "" || r.Failed) {
			qMu.Lock()
			qStatus.Done = idx + 1
			qMu.Unlock()
			continue
		}
		delay := time.Second
		var loc, api string
		for attempt := 0; attempt < maxRetry; attempt++ {
			loc, api = fetchLocationWithSource(ip)
			qMu.Lock()
			if api != "" {
				qStatus.API = api
			}
			qStatus.Retry = attempt
			qStatus.NextRetry = 0
			qMu.Unlock()
			if loc != "" {
				break
			}
			qMu.Lock()
			qStatus.NextRetry = delay.Seconds()
			qMu.Unlock()
			time.Sleep(delay)
			if delay < 8*time.Second {
				delay *= 2
			}
		}
		if loc != "" {
			dbSet(ip, loc, api)
		} else {
			dbFail(ip)
		}
		qMu.Lock()
		qStatus.Done = idx + 1
		qMu.Unlock()
		time.Sleep(20 * time.Millisecond)
	}

	qMu.Lock()
	qStatus.Running = false
	qMu.Unlock()
}

// ==================== main ====================

func main() {
	initDB()

	funcs := template.FuncMap{
		"num":  func(n int) string { return groupNum(n) },
		"itoa": strconv.Itoa,
		"add":  func(a, b int) int { return a + b },
		"sub":  func(a, b int) int { return a - b },
		"mul":  func(a, b int) int { return a * b },
		"inc":  func(n int) int { return n + 1 },
	}
	tmpl = template.Must(template.New("").Funcs(funcs).ParseFiles("index.html", "main.html"))

	gin.SetMode(gin.ReleaseMode)
	r := gin.Default()
	r.Use(func(c *gin.Context) {
		if strings.HasPrefix(c.Request.URL.Path, "/static/") {
			c.Header("Cache-Control", "public, max-age=86400")
		}
		c.Next()
	})
	r.Static("/static", "./static")
	r.GET("/", indexHandler)
	r.GET("/partial", partialHandler)
	r.GET("/status", statusHandler)
	r.GET("/locations", locationsHandler)
	log.Printf("nginx-report %s on :%s (log_dir=%s db=%s lookup=%v)", Version, port, logDir, dbPath, lookupOn)
	r.Run(":" + port)
}
