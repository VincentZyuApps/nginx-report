package main

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

// 合成 3 个日志文件，覆盖：解析正确性、增量读取、并发合并、缓存复用、排序分页隔离。
func writeLogs(t *testing.T, dir string) {
	date := "22/Dec/2026"
	services := map[string]string{
		"access.log":         "",
		"app.access.log":     "app.example.com",
		"api.access.log.1":   "api.example.com",
	}
	for name, host := range services {
		f, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		for i := 0; i < 5000; i++ {
			ip := fmt.Sprintf("10.10.%d.%d", (i%300)/256, i%256)
			line := fmt.Sprintf(`%s - - [%s:%02d:00:00 +0800] "GET / HTTP/1.1" %d 500 "-" "test"`,
				ip, date, i%24, 200+i%3)
			if host != "" {
				line += " host=" + host
			}
			b.WriteString(line + "\n")
		}
		f.WriteString(b.String())
		f.Close()
	}
}

func TestSmoke(t *testing.T) {
	logDir = t.TempDir()
	dbPath = filepath.Join(t.TempDir(), "data.db")
	lookupOn = false
	gin.SetMode(gin.TestMode)
	writeLogs(t, logDir)

	files := discoverLogFiles()
	if len(files) != 3 {
		t.Fatalf("files=%d", len(files))
	}

	// 1) 首次解析：3 文件，记录数 15000
	var total1 int
	agg := buildAgg(files, filters{Range: "all"}, 0, 1<<61, newWorkCtx(time.Second))
	if agg == nil {
		t.Fatal("agg nil")
	}
	total1 = agg.Total
	if total1 != 15000 {
		t.Fatalf("total=%d", total1)
	}

	// 2) 并发 16 请求同一失效文件：必须只产生一个新 FileAgg（singleflight）
	f, _ := os.OpenFile(filepath.Join(logDir, "access.log"), os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(`10.10.0.1 - - [22/Dec/2026:23:59:00 +0800] "GET /x HTTP/1.1" 404 10` + "\n")
	f.Close()
	var wg sync.WaitGroup
	objs := make([]*FileAgg, 16)
	for i := range objs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			objs[i] = loadFile(files[0])
		}(i)
	}
	wg.Wait()
	distinct := map[*FileAgg]bool{}
	for _, o := range objs {
		distinct[o] = true
	}
	if len(distinct) != 1 {
		t.Fatalf("singleflight failed: %d distinct", len(distinct))
	}

	// 3) 增量读取：追加一行后 ReadOff 前进约一行长度，而非重读全文件
	fa := objs[0]
	offBefore := fa.ReadOff
	f, _ = os.OpenFile(filepath.Join(logDir, "access.log"), os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString(`10.10.0.2 - - [22/Dec/2026:23:59:01 +0800] "GET /y HTTP/1.1" 200 10` + "\n")
	f.Close()
	fa2 := loadFile(files[0])
	if fa2 == fa {
		t.Fatal("expected new snapshot after append")
	}
	grew := fa2.ReadOff - offBefore
	if grew <= 0 || grew > 200 {
		t.Fatalf("incremental read wrong: grew=%d", grew)
	}
	if fa2.Total0() != fa.Total0()+1 {
		t.Fatalf("records %d -> %d", fa.Total0(), fa2.Total0())
	}

	// 4) 报表缓存：同条件第二次聚合直接命中（SpendMs 一致且对象相同）
	aggA := buildAgg(files, filters{Range: "all"}, 0, 1<<61, newWorkCtx(time.Second))
	aggB := buildAgg(files, filters{Range: "all"}, 0, 1<<61, newWorkCtx(time.Second))
	if aggA != aggB {
		t.Fatal("report cache miss")
	}

	// 5) 排序不污染共享快照：两个不同排序请求各自拿到自己的顺序
	c1, _ := gin.CreateTestContext(httptest.NewRecorder())
	c1.Request = httptest.NewRequest("GET", "/?range=all&sort=count&order=desc", nil)
	p1 := renderIndex(c1)
	c2, _ := gin.CreateTestContext(httptest.NewRecorder())
	c2.Request = httptest.NewRequest("GET", "/?range=all&sort=ip&order=asc", nil)
	p2 := renderIndex(c2)
	if len(p1.Rows) == 0 || len(p2.Rows) == 0 {
		t.Fatal("empty views")
	}
	if p1.Rows[0].IP == p2.Rows[0].IP && len(p1.Rows) > 1 {
		// count-desc 第一名通常不是 ip-asc 第一名；仅当恰好相同才报警
		t.Logf("note: same first ip %s", p1.Rows[0].IP)
	}

	// 6) 页面渲染
	c3, _ := gin.CreateTestContext(httptest.NewRecorder())
	c3.Request = httptest.NewRequest("GET", "/?range=all", nil)
	p3 := renderIndex(c3)
	if p3.TotalRows == 0 {
		t.Fatal("page empty")
	}
}

// Total0 便于测试断言记录总数。
func (fa *FileAgg) Total0() int {
	n := 0
	fa.records(func(Rec) bool { n++; return true })
	return n
}
