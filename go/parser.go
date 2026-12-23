package main

import (
	"net/netip"
	"strconv"
	"strings"
)

var monthNum = map[string]int{
	"Jan": 1, "Feb": 2, "Mar": 3, "Apr": 4, "May": 5, "Jun": 6,
	"Jul": 7, "Aug": 8, "Sep": 9, "Oct": 10, "Nov": 11, "Dec": 12,
}

// atoiFast 是 strconv.Atoi 的无分配路径，成功时 ok=true。
func atoiFast(s string) (int, bool) {
	if s == "" {
		return 0, false
	}
	n := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int(c-'0')
		if n > 9999999 {
			return 0, false
		}
	}
	return n, true
}

// parseTimeLocal 解析 nginx $time_local："11/Dec/2026:00:01:02 +0800"。
// 修复 0.3.0 在 len==25 时读 s[24:26] 的越界问题。
func parseTimeLocal(s string) (ts int64, off int, ok bool) {
	if len(s) != 26 || s[2] != '/' || s[6] != '/' || s[11] != ':' || s[14] != ':' || s[17] != ':' || s[20] != ' ' || (s[21] != '+' && s[21] != '-') {
		return
	}
	dd, ddOK := atoiFast(s[0:2])
	mo, moOK := monthNum[s[3:6]]
	yyyy, yyyyOK := atoiFast(s[7:11])
	hh, hhOK := atoiFast(s[12:14])
	mm, mmOK := atoiFast(s[15:17])
	ss, ssOK := atoiFast(s[18:20])
	if !ddOK || !moOK || !yyyyOK || !hhOK || !mmOK || !ssOK {
		return
	}
	sh, shOK := atoiFast(s[22:24])
	sm, smOK := atoiFast(s[24:26])
	if !shOK || !smOK || sm > 59 || sh > 14 || (sh == 14 && sm != 0) {
		return
	}
	off = sh*3600 + sm*60
	if s[21] == '-' {
		off = -off
	}
	if hh > 23 || mm > 59 || ss > 59 || !validDate(yyyy, mo, dd) {
		return
	}
	// days from civil (Howard Hinnant 算法)，避免 time.Date 的分配。
	days := daysFromCivil(yyyy, mo, dd)
	ts = days*86400 + int64(hh)*3600 + int64(mm)*60 + int64(ss) - int64(off)
	return ts, off, true
}

func validDate(y, m, d int) bool {
	if y < 1970 || y > 9999 || m < 1 || m > 12 || d < 1 {
		return false
	}
	last := [...]int{0, 31, 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}[m]
	if m == 2 && y%4 == 0 && (y%100 != 0 || y%400 == 0) {
		last++
	}
	return d <= last
}

func daysFromCivil(y, m, d int) int64 {
	if m <= 2 {
		y--
	}
	var era int64
	if y >= 0 {
		era = int64(y) / 400
	} else {
		era = (int64(y) - 399) / 400
	}
	yoe := int64(y) - era*400
	var mp int64
	if m > 2 {
		mp = int64(m) - 3
	} else {
		mp = int64(m) + 9
	}
	doy := (153*mp+2)/5 + int64(d) - 1
	doe := yoe*365 + yoe/4 - yoe/100 + doy
	return era*146097 + doe - 719468
}

// validIP 校验 IPv4（拒绝前导零）与简洁 IPv6，语义与 0.3.0 一致但无正则。
func validIP(s string) bool {
	if strings.Contains(s, ":") {
		if len(s) > 45 || strings.ContainsAny(s, " \t\"[]%") {
			return false
		}
		for i := 0; i < len(s); i++ {
			c := s[i]
			if !(c == ':' || c == '.' || (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
		_, err := netip.ParseAddr(s)
		return err == nil
	}
	dots := strings.Count(s, ".")
	if dots != 3 {
		return false
	}
	start := 0
	for i := 0; i <= len(s); i++ {
		if i != len(s) && s[i] != '.' {
			continue
		}
		part := s[start:i]
		if len(part) == 0 || len(part) > 3 {
			return false
		}
		if len(part) > 1 && part[0] == '0' {
			return false
		}
		n, ok := atoiFast(part)
		if !ok || n > 255 {
			return false
		}
		start = i + 1
	}
	return true
}

// parseAccessLine 提取 IP / 时间 / 状态码类别；若行尾带扩展字段 host=xxx 一并取出。
func parseAccessLine(line string) (ip string, ts int64, status uint16, host string, off int, ok bool) {
	sp := strings.IndexByte(line, ' ')
	if sp <= 0 {
		return
	}
	cand := line[:sp]
	if !validIP(cand) {
		return
	}
	lb := strings.IndexByte(line, '[')
	if lb < 0 || len(line) <= lb+27 || line[lb+27] != ']' {
		return
	}
	ts, off, pOk := parseTimeLocal(line[lb+1 : min(len(line), lb+27)])
	if !pOk {
		return
	}
	ip, ok = cand, true
	if q1 := strings.IndexByte(line, '"'); q1 > 0 {
		if rel := strings.IndexByte(line[q1+1:], '"'); rel > 0 {
			// 状态码紧跟第二个引号之后，取第一个空白分隔字段即可，无需 Fields 全切。
			rest := strings.TrimLeft(line[q1+1+rel+1:], " \t")
			end := strings.IndexAny(rest, " \t")
			if end < 0 {
				end = len(rest)
			}
			if n, e := atoiFast(rest[:end]); end == 3 && e && n > 99 && n < 600 {
				status = uint16(n)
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
	return
}

func itoa(n int) string { return strconv.Itoa(n) }
