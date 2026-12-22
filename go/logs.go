package main

import (
	"bufio"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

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

// ==================== 加载协调：singleflight + LRU + 增量读取 ====================

var (
	fileGroup   = newFlightGroup()
	parseSem    = newSem(1, 64) // 同时只允许一个文件解析任务
	fileCacheMu sync.Mutex
	fileCache   = newLRU(fileCacheBytes)
)

// loadFile 返回该文件的解析快照；未变化时复用，追加时增量解析。
// 相同 key 的并发请求共享同一次解析（singleflight），包括增量路径。
func loadFile(lf LogFile) *FileAgg {
	path := filepath.Join(logDir, lf.Filename)
	fi, err := os.Stat(path)
	if err != nil {
		return nil
	}
	ino := fileID(fi)

	// 快路径：缓存命中且无需任何读取。
	fileCacheMu.Lock()
	cached, _ := fileCache.get(lf.Key)
	fileCacheMu.Unlock()
	if fa, ok := cached.(*FileAgg); ok && fa != nil && fa.Ino == ino && fi.Size() == fa.ReadOff {
		return fa
	}

	// 慢路径：singleflight 合并（增量或全量都只允许一个 owner 执行）。
	f, exists := fileGroup.start(lf.Key)
	if exists {
		<-f.done
		fileCacheMu.Lock()
		v, _ := fileCache.get(lf.Key)
		fileCacheMu.Unlock()
		if v, ok := v.(*FileAgg); ok {
			return v
		}
		return nil
	}
	defer fileGroup.finish(lf.Key, f)

	// owner：重新检查缓存（可能在排队期间已被其他请求更新）。
	fileCacheMu.Lock()
	cached, _ = fileCache.get(lf.Key)
	fileCacheMu.Unlock()
	if fa, ok := cached.(*FileAgg); ok && fa != nil && fa.Ino == ino {
		switch {
		case fi.Size() == fa.ReadOff:
			return fa
		case fi.Size() > fa.ReadOff && !lf.IsGz && fi.Size()-fa.ReadOff < (16<<20):
			if na := appendFile(fa, fi, ino); na != nil {
				fileCacheMu.Lock()
				for _, ev := range fileCache.put(lf.Key, na, na.Mem) {
					_ = ev
				}
				fileCacheMu.Unlock()
				return na
			}
		}
	}

	fa := parseFull(lf, path, fi, ino)
	fileCacheMu.Lock()
	if fa != nil {
		for _, ev := range fileCache.put(lf.Key, fa, fa.Mem) {
			_ = ev // 被淘汰的旧快照交给 GC
		}
	}
	fileCacheMu.Unlock()
	return fa
}

// appendFile 只读取 ReadOff 之后的新增字节，产出新快照（旧 chunk 原样复用）。
func appendFile(fa *FileAgg, fi os.FileInfo, ino uint64) *FileAgg {
	f, err := os.Open(fa.Path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if _, err := f.Seek(fa.ReadOff, io.SeekStart); err != nil {
		return nil
	}
	data := make([]byte, fi.Size()-fa.ReadOff)
	if _, err := io.ReadFull(f, data); err != nil {
		return nil
	}

	na := *fa
	na.Size, na.MTime, na.Ino = fi.Size(), fi.ModTime(), ino
	buf := make([]byte, 0, len(fa.tail)+len(data))
	buf = append(buf, fa.tail...)
	buf = append(buf, data...)

	recs := make([]Rec, 0, 256)
	first, last := int64(0), int64(0)
	var offSum, offCnt int64
	var bad int64
	consumed := 0
	for len(buf) > 0 {
		nl := bytesIndexByte(buf, '\n')
		if nl < 0 {
			break // 未完成尾行
		}
		line := buf[:nl]
		buf = buf[nl+1:]
		consumed += nl + 1
		s := strings.TrimSuffix(string(line), "\r")
		if s == "" {
			continue
		}
		ip, ts, cls, host, off, ok := parseAccessLine(s)
		if !ok {
			bad++
			continue
		}
		recs = append(recs, Rec{TS: ts, IP: ip, Cls: cls, Host: host, Off: off})
		if first == 0 || ts < first {
			first = ts
		}
		if ts > last {
			last = ts
		}
		offSum += int64(off)
		offCnt++
	}

	if consumed == 0 {
		return fa // 没有完整新行
	}
	na.ReadOff += int64(consumed)
	na.tail = append([]byte{}, buf...)
	if first != 0 && (na.First == 0 || first < na.First) {
		na.First = first
	}
	if last > na.Last {
		na.Last = last
	}
	na.Bad += bad
	if offCnt > 0 {
		na.offSum += offSum
		na.offCnt += offCnt
		na.Offset = int(na.offSum / na.offCnt)
		na.OffSet = true
	}
	ch := &chunk{recs: recs, start: fa.ReadOff, end: na.ReadOff}
	na.Chunks = append(append([]*chunk{}, fa.Chunks...), ch)
	na.Mem = estimateMem(&na)
	return &na
}

func bytesIndexByte(b []byte, c byte) int {
	for i := range b {
		if b[i] == c {
			return i
		}
	}
	return -1
}

// parseFull 全量解析（首次加载、轮转、截断、gz），按 chunk 分段存储。
func parseFull(lf LogFile, path string, fi os.FileInfo, ino uint64) *FileAgg {
	rel, err := parseSem.acquire(parseTimeout)
	if err != nil {
		// 解析槽被占：返回缓存中的旧快照（可能略旧），避免击穿。
		fileCacheMu.Lock()
		v, _ := fileCache.get(lf.Key)
		fileCacheMu.Unlock()
		if v, ok := v.(*FileAgg); ok {
			return v
		}
		return nil
	}
	defer rel()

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
	fa := &FileAgg{Path: path, Size: fi.Size(), MTime: fi.ModTime(), Ino: ino}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1024*1024)
	var recs []Rec
	first, last := int64(0), int64(0)
	flush := func() {
		if len(recs) == 0 {
			return
		}
		cp := make([]Rec, len(recs))
		copy(cp, recs)
		fa.Chunks = append(fa.Chunks, &chunk{recs: cp})
		recs = recs[:0]
	}
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		ip, ts, cls, host, off, ok := parseAccessLine(line)
		if !ok {
			fa.Bad++
			continue
		}
		recs = append(recs, Rec{TS: ts, IP: ip, Cls: cls, Host: host, Off: off})
		if first == 0 || ts < first {
			first = ts
		}
		if ts > last {
			last = ts
		}
		fa.offSum += int64(off)
		fa.offCnt++
		if len(recs) >= 8192 {
			flush()
		}
	}
	if err := sc.Err(); err != nil {
		// 读取中断：发布已解析部分，而不是像 0.3.0 那样静默丢弃。
		flush()
		fa.ReadOff = fi.Size()
		fa.LoadMs = time.Since(t0).Milliseconds()
		fa.Mem = estimateMem(fa)
		if fa.offCnt > 0 {
			fa.Offset = int(fa.offSum / fa.offCnt)
			fa.OffSet = true
		}
		return fa
	}
	flush()
	if fa.offCnt > 0 {
		fa.Offset = int(fa.offSum / fa.offCnt)
		fa.OffSet = true
	}
	fa.First, fa.Last = first, last
	fa.ReadOff = fi.Size()
	fa.LoadMs = time.Since(t0).Milliseconds()
	fa.Mem = estimateMem(fa)
	return fa
}

// records 只读遍历全部记录，yield 返回 false 时提前停止。
func (fa *FileAgg) records(yield func(Rec) bool) {
	for _, c := range fa.Chunks {
		if c == nil {
			continue
		}
		for _, r := range c.recs {
			if !yield(r) {
				return
			}
		}
	}
}

func estimateMem(fa *FileAgg) int64 {
	n := int64(0)
	for _, c := range fa.Chunks {
		if c != nil {
			n += int64(len(c.recs)) * 72
		}
	}
	return n + int64(len(fa.tail)) + 256
}
