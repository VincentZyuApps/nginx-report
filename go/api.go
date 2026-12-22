package main

import (
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"
)

func regexpMustCompile(pattern string) *regexp.Regexp { return regexp.MustCompile(pattern) }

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
	cipAddrRe = regexpMustCompile(`地址\s*:\s*(.+)`)
	cipIspRe  = regexpMustCompile(`运营商\s*:\s*(.+)`)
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

// ==================== 后台查询队列（0.4.0：去重 + 有界 + 当前页优先） ====================

type lookupQueue struct {
	mu       sync.Mutex
	pending  []string         // 待查询，保持插入顺序
	queued   map[string]bool  // 已在队列或正在查询
	cond     *sync.Cond
	running  bool
	stopped  bool
	results  chan string      // 完成一个 IP 通知一次（非阻塞投递）
}

var lookup = &lookupQueue{queued: map[string]bool{}, results: make(chan string, 256)}

func init() { lookup.cond = sync.NewCond(&lookup.mu); go lookupLoop() }

// enqueue 把未缓存且未在队列中的 IP 加入队尾；队列满时丢弃新项并返回丢弃数。
func (q *lookupQueue) enqueue(ips []string) int {
	q.mu.Lock()
	dropped := 0
	for _, ip := range ips {
		if q.queued[ip] || len(q.pending) >= lookupQueueCap {
			dropped++
			continue
		}
		q.queued[ip] = true
		q.pending = append(q.pending, ip)
	}
	q.mu.Unlock()
	q.cond.Signal()
	return dropped
}

func (q *lookupQueue) take() (string, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.pending) == 0 && !q.stopped {
		q.cond.Wait()
	}
	if len(q.pending) == 0 {
		return "", false
	}
	ip := q.pending[0]
	q.pending = q.pending[1:]
	return ip, true
}

func lookupLoop() {
	for {
		ip, ok := lookup.take()
		if !ok {
			return
		}
		if r, ok := dbGet(ip); ok && (r.Location != "" || r.Failed) {
			notifyLookupDone()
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
		lookup.mu.Lock()
		delete(lookup.queued, ip)
		lookup.mu.Unlock()
		notifyLookupDone()
		time.Sleep(20 * time.Millisecond)
	}
}

var resultNotifyMu sync.Mutex
var resultNotify []func()

// onLookupDone 注册完成回调（页面轮询用）；0.4.0 起 HTTP 轮询仍以 /status 为主，此通道预留。
func onLookupDone(fn func()) {
	resultNotifyMu.Lock()
	resultNotify = append(resultNotify, fn)
	resultNotifyMu.Unlock()
}

func notifyLookupDone() {
	resultNotifyMu.Lock()
	fns := append([]func(){}, resultNotify...)
	resultNotifyMu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

// updateQueryStatus 供页面组装时读取运行状态。
func snapshotQueryStatus() QueryStatus {
	qMu.Lock()
	defer qMu.Unlock()
	return qStatus
}
