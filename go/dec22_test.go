package main

// Dec22 基准：与 0.3.0 相同的合成数据（15 文件、GOMAXPROCS=2），对比优化效果。

import (
	"bufio"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestDec22(t *testing.T) {
	old := runtime.GOMAXPROCS(2)
	defer runtime.GOMAXPROCS(old)
	logDir = t.TempDir()
	dbPath = filepath.Join(t.TempDir(), "data.db")
	lookupOn = false
	gin.SetMode(gin.TestMode)
	for i, n := range []int{23851, 23569, 17474, 15970, 12686, 39140, 28500, 25272, 17281, 19019, 21652, 23241, 17284, 14565, 20166} {
		name := "access.log"
		if i > 0 {
			name += fmt.Sprintf(".%d", i)
		}
		f, err := os.Create(filepath.Join(logDir, name))
		if err != nil {
			t.Fatal(err)
		}
		w := bufio.NewWriter(f)
		size := 235
		if i == 0 {
			size = 300
		}
		date := time.Now().AddDate(0, 0, -i).Format("02/Jan/2006:15:04:05 -0700")
		for j := 0; j < n; j++ {
			id := j % 4096
			line := fmt.Sprintf(`10.10.%d.%d - - [%s] "GET / HTTP/1.1" 200 500 "-" "test"`, id/256, id%256, date)
			fmt.Fprintln(w, line+strings.Repeat(" ", size-len(line)-1))
		}
		if w.Flush() != nil || f.Close() != nil {
			t.Fatal("write")
		}
	}
	files := discoverLogFiles()
	if len(files) != 15 {
		t.Fatal(len(files))
	}
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	for _, lf := range files {
		loadFile(lf)
	}
	runtime.GC()
	runtime.ReadMemStats(&b)
	t.Logf("15 files live heap delta %.1f MiB", float64(b.HeapAlloc-a.HeapAlloc)/(1<<20))

	add := func() {
		f, e := os.OpenFile(filepath.Join(logDir, "access.log"), os.O_APPEND|os.O_WRONLY, 0o600)
		if e != nil {
			t.Fatal(e)
		}
		fmt.Fprintln(f, `10.10.0.1 - - [22/Dec/2026:12:00:00 +0800] "GET / HTTP/1.1" 200 500`)
		f.Close()
	}
	for _, mode := range []string{"warm", "append-one", "append-eight", "render-7d-warm", "render-7d-append"} {
		if strings.Contains(mode, "append") {
			add()
		}
		count := 1
		if mode == "append-eight" {
			count = 8
		}
		var group sync.WaitGroup
		group.Add(count)
		gate := make(chan struct{})
		results := make([]*FileAgg, count)
		rows := 0
		var rowsMu sync.Mutex
		for i := range results {
			go func(i int) {
				defer group.Done()
				<-gate
				if strings.HasPrefix(mode, "render") {
					c, _ := gin.CreateTestContext(httptest.NewRecorder())
					c.Request = httptest.NewRequest("GET", "/", nil)
					r := renderIndex(c)
					rowsMu.Lock()
					rows = r.TotalRows
					rowsMu.Unlock()
					return
				}
				results[i] = loadFile(files[0])
			}(i)
		}
		runtime.GC()
		runtime.ReadMemStats(&a)
		start := time.Now()
		close(gate)
		group.Wait()
		elapsed := time.Since(start)
		runtime.ReadMemStats(&b)
		distinct := map[*FileAgg]bool{}
		for _, v := range results {
			if v != nil {
				distinct[v] = true
			}
		}
		t.Logf("%s: elapsed %s allocated %.2f MiB distinct file objects %d rows %d",
			mode, elapsed, float64(b.TotalAlloc-a.TotalAlloc)/(1<<20), len(distinct), rows)
	}
}
