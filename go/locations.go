package main

import (
	"database/sql"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

const (
	cacheTTL = 30 * 24 * 3600 // IP→属地 缓存有效期
	failTTL  = 6 * 3600       // 查询失败冷却
	maxRetry = 3              // 单个 IP 最多重试轮数

	unknownRegion = "未查询" // 属地分布里没有缓存结果的分组名
)

var db *sql.DB
var locationVersion atomic.Uint64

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

type DBRow struct {
	Location string
	APISrc   string
	Failed   bool
	Country  string
	Province string
	Isp      string
	ts       int64
}

var (
	cacheMu sync.Mutex
	ipCache = newLRU(locationBudget)
)

func initDB() {
	mustMkdir(dbPath)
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
	if err := db.Ping(); err != nil {
		log.Fatal(err)
	}
	locationVersion.Add(1)
}

func validLocation(r *DBRow, now int64) bool {
	ttl := int64(cacheTTL)
	if r.Failed {
		ttl = failTTL
	} else if r.Location == "" {
		ttl = 60
	}
	return now-r.ts < ttl
}

func dbGet(ip string) (*DBRow, bool) {
	if db == nil {
		return nil, false
	}
	now := time.Now().Unix()
	if v, ok := ipCache.get(ip); ok {
		r := v.(*DBRow)
		if validLocation(r, now) {
			return r, r.Failed || r.Location != ""
		}
	}
	cacheMu.Lock()
	defer cacheMu.Unlock()
	r := &DBRow{}
	err := db.QueryRow(`SELECT IFNULL(location,''), IFNULL(api_source,''), timestamp,IFNULL(country,''),IFNULL(province,''),IFNULL(isp,''),IFNULL(failed,0) FROM ip_cache WHERE ip=?`, ip).Scan(&r.Location, &r.APISrc, &r.ts, &r.Country, &r.Province, &r.Isp, &r.Failed)
	if err != nil || !validLocation(r, now) {
		r = &DBRow{ts: now}
	}
	remember(ip, r)
	return r, r.Failed || r.Location != ""
}

func remember(ip string, r *DBRow) {
	ipCache.put(ip, r, int64(384+len(ip)+len(r.Location)+len(r.APISrc)+len(r.Country)+len(r.Province)+len(r.Isp)))
}

func dbSet(ip, location, apiSource string) {
	c, p, isp := normalizeLocation(location)
	cacheMu.Lock()
	defer cacheMu.Unlock()
	now := time.Now().Unix()
	_, err := db.Exec("INSERT OR REPLACE INTO ip_cache (ip,location,api_source,timestamp,country,province,isp,failed) VALUES (?,?,?,?,?,?,?,?)", ip, location, apiSource, now, c, p, isp, location == "")
	if err != nil {
		log.Printf("save location: %v", err)
	}
	remember(ip, &DBRow{Location: location, APISrc: apiSource, Country: c, Province: p, Isp: isp, ts: now, Failed: location == ""})
	locationVersion.Add(1)
}

func dbFail(ip string) {
	dbSet(ip, "", "")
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

func mustMkdir(dbPath string) {
	dir := dirOf(dbPath)
	if dir != "" {
		mkdirAll(dir, 0o755)
	}
}
