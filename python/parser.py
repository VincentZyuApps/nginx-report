"""🔍 单条 Nginx 日志解析：时间、IP、状态码与服务字段。"""

import re
from calendar import monthrange
from ipaddress import IPv6Address

MONTH_NUM = {"Jan": 1, "Feb": 2, "Mar": 3, "Apr": 4, "May": 5, "Jun": 6,
             "Jul": 7, "Aug": 8, "Sep": 9, "Oct": 10, "Nov": 11, "Dec": 12}

IPV4_RE = re.compile(r"^\d{1,3}(\.\d{1,3}){3}$")


def _atoi(s):
    """对齐 Go 的 strconv.Atoi：不接受空串、空白、下划线与小数点。"""
    if not s:
        return None
    body = s[1:] if s[0] in "+-" else s
    return int(s) if len(body)<=18 and body.isascii() and body.isdigit() else None


def _idiv(a, b):
    """Go 的整数除法：向零截断，负数结果与 Python 的 // 不同。"""
    q = abs(a) // abs(b)
    return q if (a >= 0) == (b >= 0) else -q


def valid_ip(s):
    if s.isascii() and IPV4_RE.fullmatch(s):
        for p in s.split("."):
            if len(p) > 1 and p[0] == "0":
                return False
            n = _atoi(p)
            if n is not None and n > 255:
                return False
        return True
    if ":" in s and len(s) <= 45 and not any(c in ' \t"[]%' for c in s):
        for ch in s:
            if not (ch in ":." or "0" <= ch <= "9" or "a" <= ch <= "f" or "A" <= ch <= "F"):
                return False
        try:
            IPv6Address(s)
            return True
        except ValueError:
            pass
    return False


def days_from_civil(y, m, d):
    """Howard Hinnant 算法：公历日期到自纪元天数。"""
    if m <= 2:
        y -= 1
    era = (y if y >= 0 else y - 399) // 400
    yoe = y - era * 400
    mp = (m - 3) % 12
    doy = (153 * mp + 2) // 5 + d - 1
    doe = yoe * 365 + yoe // 4 - yoe // 100 + doy
    return era * 146097 + doe - 719468


def parse_time_local(s):
    """解析 nginx $time_local："11/Dec/2026:00:01:02 +0800"，返回 (unix 秒, 偏移秒)。"""
    if not re.fullmatch(r'[0-9]{2}/[A-Za-z]{3}/[0-9]{4}:[0-9]{2}:[0-9]{2}:[0-9]{2} [+-][0-9]{4}', s):
        return None
    dd, mo = _atoi(s[0:2]), MONTH_NUM.get(s[3:6])
    yyyy, hh = _atoi(s[7:11]), _atoi(s[12:14])
    mm, ss = _atoi(s[15:17]), _atoi(s[18:20])
    if dd is None or mo is None or yyyy is None or hh is None or mm is None or ss is None:
        return None
    off = 0
    if len(s) >= 26 and s[20] == " " and s[21] in "+-":
        sh, sm = _atoi(s[22:24]), _atoi(s[24:26])
        if sh is not None and sm is not None:
            off = sh * 3600 + sm * 60
            if s[21] == "-":
                off = -off
    if (hh > 23 or mm > 59 or ss > 59 or yyyy < 1970 or not 1 <= dd <= monthrange(yyyy, mo)[1]
            or sh > 14 or sm > 59 or (sh == 14 and sm)):
        return None
    ts = days_from_civil(yyyy, mo, dd) * 86400 + hh * 3600 + mm * 60 + ss - off
    return ts, off


def parse_access_line(line):
    """提取 IP / 时间 / 状态码类别；若行尾带扩展字段 host=xxx 一并取出。"""
    sp = line.find(" ")
    if sp <= 0:
        return None
    cand = line[:sp]
    if not valid_ip(cand):
        return None
    lb = line.find("[")
    if lb < 0 or len(line) <= lb + 27 or line[lb+27] != ']':
        return None
    parsed = parse_time_local(line[lb + 1:min(len(line), lb + 27)])
    if not parsed:
        return None
    ts, off = parsed
    cls, host = 0, ""
    q1 = line.find('"')
    if q1 > 0:
        rel = line.find('"', q1 + 1) - (q1 + 1)  # Go 用相对第一段引号的偏移，这里对齐
        if rel > 0:
            start = q1 + rel + 2
            while start < len(line) and line[start] in ' \t':
                start += 1
            n = _atoi(line[start:start+3])
            if n is not None and 99 < n < 600 and line[start+3:start+4] in ' \t':
                cls = n
    i = line.rfind(" host=")
    if i >= 0:
        h = line[i + 6:].strip()
        j = h.find(" ")
        if j > 0:
            h = h[:j]
        if len(h) <= 253 and not any(c in '"[ ]' for c in h):
            host = h
    return cand, ts, cls, host, off
