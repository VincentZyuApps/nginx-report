import json
import re
import time
import urllib.request
from concurrent.futures import ThreadPoolExecutor, as_completed

COUNTRY_MAP = {
    "China": "中国", "United States": "美国", "United Kingdom": "英国",
    "Russia": "俄罗斯", "Germany": "德国", "Japan": "日本",
    "South Korea": "韩国", "Singapore": "新加坡", "Hong Kong": "香港",
    "Taiwan": "台湾", "France": "法国", "India": "印度",
    "Canada": "加拿大", "Australia": "澳大利亚", "Brazil": "巴西",
    "Netherlands": "荷兰", "Ireland": "爱尔兰", "Switzerland": "瑞士",
    "South Africa": "南非",
}

# 与 Go 实现的 ispKeywords 保持一致，保证落盘的属地文本逐字相同。
ISP_KEYWORDS = [
    "电信", "联通", "移动", "铁通", "教育网", "科技网", "广电", "鹏博士", "长城宽带",
    "阿里", "腾讯", "华为", "亚马逊", "谷歌", "微软", "Cloudflare", "Akamai",
]

def _isp(s):
    if not s:
        return ""
    for k in ISP_KEYWORDS:
        if k in s:
            return k
    return s[:15] if len(s) > 15 else s

def _loc(country, region, city, isp=""):
    parts = []
    cn = COUNTRY_MAP.get(country, country)
    if cn == "中国":
        if region:
            parts.append(region)
    elif cn:
        parts.append(cn)
        if region and region != country:
            parts.append(region)
    if city:
        parts.append(city)
    result = " ".join(parts)
    isp_txt = _isp(isp)
    if isp_txt:
        result += f" [{isp_txt}]"
    return result.strip()

def _get(url, encoding="utf-8", timeout=8):
    req = urllib.request.Request(url, headers={"User-Agent": "Mozilla/5.0"})
    with urllib.request.urlopen(req, timeout=timeout) as r:
        return r.read(1 << 20).decode(encoding, "ignore")

def _str(data, key):
    """🔍 只接受字符串字段，非字符串按空串处理，与 Go 的 jsonStr 一致。"""
    v = data.get(key)
    return v if isinstance(v, str) else ""

def fetch_cip(ip):
    try:
        text = _get(f"http://www.cip.cc/{ip}")
        addr = re.search(r"地址\s*:\s*(.+)", text)
        isp  = re.search(r"运营商\s*:\s*(.+)", text)
        if addr:
            result = addr.group(1).strip()
            isp_txt = _isp(isp.group(1).strip() if isp else "")
            if isp_txt:
                result += f" [{isp_txt}]"
            return result
    except Exception as e:
        print(f"[cip] {e}")
    return None

def fetch_baidu(ip):
    try:
        data = json.loads(_get(f"https://opendata.baidu.com/api.php?co=&resource_id=6006&oe=utf8&query={ip}"))
        rows = data.get("data")
        if data.get("status") == "0" and isinstance(rows, list) and rows:
            loc = _str(rows[0], "location") if isinstance(rows[0], dict) else ""
            parts = loc.split()
            if parts:
                result = parts[0]
                if len(parts) > 1:
                    isp_txt = _isp(parts[1])
                    if isp_txt:
                        result += f" [{isp_txt}]"
                return result
    except Exception as e:
        print(f"[baidu] {e}")
    return None

def fetch_ipsb(ip):
    try:
        data = json.loads(_get(f"https://api.ip.sb/geoip/{ip}"))
        return _loc(_str(data, "country"), _str(data, "region"), _str(data, "city"), _str(data, "isp"))
    except Exception as e:
        print(f"[ip.sb] {e}")
    return None

def fetch_pconline(ip):
    try:
        data = json.loads(_get(f"https://whois.pconline.com.cn/ipJson.jsp?ip={ip}&json=true", encoding="gbk"))
        pro = _str(data, "pro")
        if pro:
            return f"{pro} {_str(data, 'city')}".strip()
    except Exception as e:
        print(f"[pconline] {e}")
    return None

def fetch_ipwhois(ip):
    try:
        data = json.loads(_get(f"https://ipwhois.app/json/{ip}"))
        return _loc(_str(data, "country"), _str(data, "region"), _str(data, "city"), _str(data, "isp"))
    except Exception as e:
        print(f"[ipwhois] {e}")
    return None

def fetch_ipapi(ip):
    try:
        data = json.loads(_get(f"http://demo.ip-api.com/json/{ip}?fields=66842623&lang=zh-CN"))
        if data.get("status") != "success":
            return None
        return _loc(_str(data, "country"), _str(data, "regionName"), _str(data, "city"), _str(data, "isp"))
    except Exception as e:
        print(f"[ip-api] {e}")
    return None

# (name, func, pref)：数字小者优先，避免属地文本格式随竞态结果漂移。
APIS = [
    ("cip",      fetch_cip,      0),
    ("ip.sb",    fetch_ipsb,     1),
    ("ipwhois",  fetch_ipwhois,  1),
    ("ip-api",   fetch_ipapi,    1),
    ("pconline", fetch_pconline, 2),
    ("baidu",    fetch_baidu,    3),
]

def _try_api(name, func, pref, ip):
    try:
        return name, pref, func(ip) or ""
    except Exception:
        return name, pref, ""

def fetch_location_with_source(ip: str):
    """🌐 并发查询全部来源，按来源优先级择优；同一批 IP 的文本格式因此保持稳定。"""
    best = ("", "", 0)  # location, api_name, pref
    with ThreadPoolExecutor(max_workers=len(APIS)) as executor:
        futures = [executor.submit(_try_api, name, func, pref, ip) for name, func, pref in APIS]
        for future in as_completed(futures):
            name, pref, location = future.result()
            if not location:
                continue
            if not best[0] or pref < best[2]:
                best = (location, name, pref)
    return best[0], best[1]
