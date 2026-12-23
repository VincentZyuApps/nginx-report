package main

import (
	"context"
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

func fixture(t *testing.T) string {
	gin.SetMode(gin.TestMode)
	logDir = t.TempDir()
	lookupOn = false
	tzHours = ""
	path := filepath.Join(logDir, "access.log")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func logLine(code int) string {
	return fmt.Sprintf("192.0.2.1 - - [22/Dec/2026:13:45:56 +0000] \"GET / HTTP/1.1\" %d 500\r\n", code)
}

func TestSmallAppends(t *testing.T) {
	path := fixture(t)
	lf := discoverLogFiles()[0]
	s := logLine(499)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	add := func(x string) *FileAgg {
		if _, err := f.WriteString(x); err != nil {
			t.Fatal(err)
		}
		v := loadFile(lf)
		if v == nil {
			t.Fatal("nil snapshot")
		}
		return v
	}
	if add(s[:8]).Total0() != 0 {
		t.Fatal("early partial row")
	}
	old := add(s[8:] + s[:8])
	v := add(s[8:])
	if old.Total0() != 1 || v.Total0() != 2 || v.Bad != 0 {
		t.Fatal("split line")
	}
	for i := 0; i < 1000; i++ {
		v = add(s)
	}
	if v.Total0() != 1002 || v.ReadOff != int64(len(s)*1002) || len(v.Chunks) > 5 {
		t.Fatal(v.Total0(), v.ReadOff, len(v.Chunks))
	}
	for _, ch := range v.Chunks {
		if len(ch.recs) != cap(ch.recs) || ch.recs[0].Status != 499 {
			t.Fatal("unused capacity or lost status")
		}
	}
	t.Logf("1002 rows: %d chunks, %d estimated bytes", len(v.Chunks), v.Mem)
}

func TestConcurrentPages(t *testing.T) {
	path := fixture(t)
	var s strings.Builder
	for _, code := range []int{200, 301, 404, 499, 502} {
		s.WriteString(logLine(code))
	}
	if err := os.WriteFile(path, []byte(s.String()+"bad\n"), 0600); err != nil {
		t.Fatal(err)
	}
	loadTemplates()
	page := func(theme string) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("GET", "/?range=all&theme="+theme, nil)
		return c
	}
	p := renderIndex(page("light"))
	if p == nil || p.Agg.Status != [6]int{0, 0, 1, 1, 2, 1} || p.TzOff != 0 || p.Buckets[0].Err != 3 {
		t.Fatal("incorrect stats")
	}
	var wg sync.WaitGroup
	for _, theme := range []string{"light", "dark"} {
		wg.Add(1)
		go func(th string) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				p := renderIndex(page(th))
				if p == nil || !strings.Contains(p.ServiceOps[0].Href, "theme="+th) {
					t.Error("crossed requests")
					return
				}
			}
		}(theme)
	}
	wg.Wait()
	saved := reportSem
	defer func() { reportSem = saved }()
	reportSem = newSem(1, 0)
	release, _ := reportSem.acquire(context.Background(), time.Second)
	defer release()
	c := page("light")
	indexHandler(c)
	if c.Writer.Status() != 503 || c.Writer.Header().Get("Retry-After") == "" {
		t.Fatal("missing backpressure")
	}
}

func TestBoundedAdmission(t *testing.T) {
	s := newSem(2, 8)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	var mu sync.Mutex
	accepted := 0
	for i := 0; i < 128; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, ok := s.acquire(ctx, 2*time.Second)
			if ok {
				defer release()
				mu.Lock()
				accepted++
				mu.Unlock()
				<-ctx.Done()
			}
		}()
	}
	deadline := time.Now().Add(time.Second)
	for (len(s.admitted) < 10 || len(s.workers) < 2) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(s.workers) != 2 || len(s.admitted) != 10 {
		t.Error("wrong active or queued count")
	}
	cancel()
	wg.Wait()
	if accepted > 2 || len(s.workers)+len(s.admitted) != 0 {
		t.Fatal("leaked slot")
	}
}

func TestBudget(t *testing.T) {
	c := newLRU(16)
	c.put("a", 1, 8)
	c.put("b", 2, 9)
	c.put("c", 3, 17)
	if c.used != 9 || c.len() != 1 {
		t.Fatal(c.used)
	}
}
