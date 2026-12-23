package main

import (
	"bufio"
	"compress/gzip"
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

var accessFileRe = regexp.MustCompile(`^((.+)[._-](access|main)|access)\.log(\.(\d+))?(\.gz)?$`)
var skipFileRe = regexp.MustCompile(`(^|[._-])error([._-]|$)`)

func discoverLogFiles() []LogFile {
	entries, _ := os.ReadDir(logDir)
	var files []LogFile
	for _, e := range entries {
		name := e.Name()
		m := accessFileRe.FindStringSubmatch(name)
		if m == nil || e.IsDir() || skipFileRe.MatchString(name) {
			continue
		}
		n, _ := strconv.Atoi(m[5])
		path, _ := filepath.Abs(filepath.Join(logDir, name))
		files = append(files, LogFile{Key: path, Filename: name, Service: m[2], Label: strings.TrimSuffix(strings.TrimSuffix(name, ".gz"), m[4]), Offset: n, IsGz: m[6] != ""})
	}
	sort.SliceStable(files, func(i, j int) bool {
		if files[i].Service == files[j].Service {
			return files[i].Offset < files[j].Offset
		}
		return files[i].Service < files[j].Service
	})
	return files
}

var fileCache = newLRU(fileCacheBytes)
var fileGroup flights[FileAgg]
var generations atomic.Uint64
var parseSlots = make(chan struct{}, parseWorkers)

func loadFile(lf LogFile) *FileAgg { return loadContext(context.Background(), lf) }
func loadContext(parent context.Context, lf LogFile) *FileAgg {
	ctx, cancel := context.WithTimeout(parent, parseTimeout)
	defer cancel()
	return fileGroup.do(ctx, lf.Key, func() *FileAgg {
		f, err := os.Open(lf.Key)
		if err != nil {
			return nil
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			return nil
		}
		val, _ := fileCache.get(lf.Key)
		old, _ := val.(*FileAgg)
		same := old != nil && os.SameFile(old.Info, info)
		if same && old.Info.Size() == info.Size() && old.Info.ModTime() == info.ModTime() && boundary(f, old.ReadOff) == old.boundary {
			return old
		}
		select {
		case parseSlots <- struct{}{}:
			defer func() { <-parseSlots }()
		case <-ctx.Done():
			return nil
		}
		started := time.Now()
		a := &FileAgg{Path: lf.Key, Mem: 512}
		if same && !lf.IsGz && info.Size() > old.Info.Size() && boundary(f, old.ReadOff) == old.boundary {
			*a = *old
			a.Chunks = append([]*chunk(nil), old.Chunks...)
		}
		a.Info = info
		// Read a fixed extent. Do not count bytes appended during this scan twice.
		var src io.Reader = io.NewSectionReader(f, a.ReadOff, info.Size()-a.ReadOff)
		if lf.IsGz {
			z, e := gzip.NewReader(src)
			if e != nil {
				return nil
			}
			defer z.Close()
			src = z
		}
		if !a.scan(ctx, src, lf.IsGz) || a.Mem > snapshotLimit || ctx.Err() != nil {
			return nil
		}
		if lf.IsGz {
			a.ReadOff = info.Size()
		}
		end, err := f.Stat()
		if err != nil || end.Size() < info.Size() || (end.Size() == info.Size() && !end.ModTime().Equal(info.ModTime())) {
			return nil
		}
		a.boundary = boundary(f, a.ReadOff)
		a.Generation = generations.Add(1)
		a.LoadMs = time.Since(started).Milliseconds()
		fileCache.put(lf.Key, a, a.Mem)
		return a
	})
}

// Check both ends of the consumed prefix for copytruncate + regrowth.
func boundary(f *os.File, n int64) string {
	var b [256]byte
	k, _ := f.ReadAt(b[:min(n, 128)], 0)
	j, _ := f.ReadAt(b[k:k+int(min(n, 128))], max(0, n-128))
	return string(b[:k+j])
}

func (a *FileAgg) scan(ctx context.Context, src io.Reader, compressed bool) bool {
	rd := bufio.NewReaderSize(src, 4096)
	// A bounded dictionary owns its strings, never slices of whole log lines.
	pool := map[string]string{}
	intern := func(s string) string {
		if s == "" {
			return ""
		}
		if v, ok := pool[s]; ok {
			return v
		}
		v := strings.Clone(s)
		if len(pool) < 65536 {
			pool[v] = v
		}
		a.Mem += int64(len(v) + 16)
		return v
	}
	var batch []Rec
	flush := func() {
		if len(batch) == 0 {
			return
		}
		// Merge only the small last chunk. Published backing arrays are immutable.
		n := len(a.Chunks)
		var prefix []Rec
		if n > 0 && len(a.Chunks[n-1].recs) < 256 {
			prefix = a.Chunks[n-1].recs
			a.Chunks = a.Chunks[:n-1]
			a.Mem -= 64
		}
		recs := make([]Rec, len(prefix)+len(batch))
		copy(recs, prefix)
		copy(recs[len(prefix):], batch)
		a.Chunks = append(a.Chunks, &chunk{recs: recs})
		a.Mem += 64 + int64(len(batch))*56
		batch = batch[:0]
	}
	for ctx.Err() == nil {
		raw, err := rd.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			combined := append([]byte(nil), raw...)
			for err == bufio.ErrBufferFull && len(combined) <= 1<<20 {
				raw, err = rd.ReadSlice('\n')
				combined = append(combined, raw...)
			}
			if len(combined) > 1<<20 {
				return false
			}
			raw = combined
		}
		if err != nil && err != io.EOF {
			return false
		}
		line := string(raw)
		if err == io.EOF && (!compressed || len(line) == 0) {
			flush()
			return true
		}
		a.ReadOff += int64(len(line))
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			continue
		}
		ip, ts, status, host, off, ok := parseAccessLine(line)
		if !ok {
			a.Bad++
			continue
		}
		if !a.OffSet || ts < a.First {
			a.First = ts
		}
		if !a.OffSet || ts >= a.Last {
			a.Last = ts
			a.Offset = off
		}
		a.OffSet = true
		batch = append(batch, Rec{TS: ts, Status: status, IP: intern(ip), Host: intern(host)})
		if len(batch) == 4096 {
			flush()
			if a.Mem > snapshotLimit {
				return false
			}
		}
	}
	return false
}
func (a *FileAgg) records(yield func(Rec) bool) {
	for _, c := range a.Chunks {
		for _, r := range c.recs {
			if !yield(r) {
				return
			}
		}
	}
}
