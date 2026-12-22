package main

import (
	"html/template"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
)

func logPrintf(format string, args ...interface{}) { log.Printf(format, args...) }

// ==================== 路由与渲染 ====================

var tmpl *template.Template

func indexHandler(c *gin.Context) {
	pd := renderIndex(c)
	c.Header("Content-Type", "text/html; charset=utf-8")
	if err := tmpl.ExecuteTemplate(c.Writer, "index.html", pd); err != nil {
		logPrintf("render index: %v", err)
	}
}

func partialHandler(c *gin.Context) {
	pd := renderIndex(c)
	c.Header("Content-Type", "text/html; charset=utf-8")
	if err := tmpl.ExecuteTemplate(c.Writer, "main.html", pd); err != nil {
		logPrintf("render partial: %v", err)
	}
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

// renderIndex 组装页面数据：聚合走缓存/共享计算，排序走索引缓存，分页只做切片。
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

	// 有界并发 + 超时：拿不到计算名额时退回旧缓存或 503。
	ctx := newWorkCtx(reportTimeout)
	release, err := reportSem.acquireCtx(ctx)
	if err != nil {
		return busyPage(c, f)
	}
	defer release()
	agg := buildAgg(files, f, from, to, ctx)
	if agg == nil {
		return busyPage(c, f) // 计算被取消（客户端断开/超时）
	}
	// 合并默认参数后的查询串（与 0.3.0 及 Python 版一致的链接口径），
	// 须在 regionTop/serviceOptions 等 href 生成之前注入。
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
	mergedQ := q
	agg.qRef = func() url.Values { return mergedQ }

	rows := sortedRows(agg, agg.cacheKey, f)

	total := len(rows)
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
	view := rows[start:end]

	// 0.4.0：只把当前页的待查询 IP 交给后台队列。
	pending := 0
	var pendingIPs []string
	for _, r := range view {
		if r.Status == "pending" {
			pending++
			pendingIPs = append(pendingIPs, r.IP)
		}
	}
	if pending > 0 && lookupOn {
		lookup.enqueue(pendingIPs)
	}

	cover := "无可用日志"
	if agg.First != 0 {
		cover = fmtLocal(agg.First, off, "2006-01-02 15:04") + " ~ " + fmtLocal(agg.Last, off, "2006-01-02 15:04")
	}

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

	return &PageData{
		Agg:        agg,
		Rows:       view,
		TotalRows:  total,
		Pages:      pages,
		F:          f,
		Q:          q,
		Files:      files,
		TzOff:      off,
		TzLabel:    tzText(off),
		RangeLabel: rangeLabel,
		Coverage:   cover,
		Buckets:    buckets,
		RegionTop:  agg.regionTop(8),
		RegionOps:  agg.regionOptions(),
		ServiceOps: agg.serviceOptions(),
		Running:    snapshotQueryStatus().Running,
		QS:         snapshotQueryStatus(),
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

// busyPage 过载或取消时的降级页：保留筛选参数，提示稍后重试。
func busyPage(c *gin.Context, f filters) *PageData {
	q := c.Request.URL.Query()
	return &PageData{
		F:          f,
		Q:          q,
		Version:    Version,
		RangeLabel: "服务器繁忙",
		Coverage:   "当前计算资源紧张，请稍后刷新重试",
	}
}

// reportSem 限制同时进行的报表计算数量。
var reportSem = newSem(reportWorkers, reportQueueSize)

// ==================== main ====================

func main() {
	applyRuntimeLimits()
	initDB()

	funcs := template.FuncMap{
		"num":  func(n int) string { return groupNum(n) },
		"itoa": strconv.Itoa,
		"add":  func(a, b int) int { return a + b },
		"sub":  func(a, b int) int { return a - b },
		"mul":  func(a, b int) int { return a * b },
		"inc":  func(n int) int { return n + 1 },
	}
	tmpl = template.Must(template.New("").Funcs(funcs).ParseFiles("templates/index.html", "templates/main.html"))

	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(gin.Recovery())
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
	logPrintf("nginx-report %s on :%s (log_dir=%s db=%s lookup=%v workers=%d queue=%d fileCacheMB=%d)",
		Version, port, logDir, dbPath, lookupOn, reportWorkers, reportQueueSize, fileCacheBytes>>20)
	_ = r.Run(":" + port)
}
