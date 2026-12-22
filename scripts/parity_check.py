# 🔄 双端一致性验证脚本：同一批日志，Go 与 Python 统计结果必须一致。
#
# 用法：
#   1. python scripts/parity_check.py --gen-fixtures <目录>   # 生成合成日志
#   2. 分别启动两端（不同端口、相同 LOG_DIR），抓取 / 与 /partial
#   3. python scripts/parity_check.py --compare <go.html> <py.html>
#
# 0.4.0 起纳入 CI（见 .github/workflows/build.yml 的 parity job）。

import argparse
import os
import random
import sys
from datetime import datetime, timedelta

SERVICES = ["", "app.example.com", "api.example.com", "cdn.example.com"]
STATUSES = [200, 204, 301, 304, 400, 403, 404, 429, 500, 502]


def gen_fixtures(directory: str, files: int = 3, lines: int = 5000, seed: int = 42) -> None:
    """生成确定性合成日志（同 seed 两端共享）。"""
    rng = random.Random(seed)
    os.makedirs(directory, exist_ok=True)
    now = datetime.now().replace(minute=0, second=0, microsecond=0)
    for i in range(files):
        name = "access.log" if i == 0 else f"svc{i}.access.log"
        host = SERVICES[i % len(SERVICES)]
        date = (now - timedelta(days=i)).strftime("%d/%b/%Y:%H:%M:%S %z")
        with open(os.path.join(directory, name), "w", encoding="utf-8") as f:
            for _ in range(lines):
                ip = f"{rng.randint(1,223)}.{rng.randint(0,255)}.{rng.randint(0,255)}.{rng.randint(1,254)}"
                line = (f'{ip} - - [{date}] "GET /p{rng.randint(1,99)} HTTP/1.1" '
                        f'{rng.choice(STATUSES)} {rng.randint(10, 90000)} "-" "parity"')
                if host:
                    line += f" host={host}"
                f.write(line + "\n")
    print(f"fixtures written to {directory} ({files} files x {lines} lines, seed={seed})")


def normalize(html: str) -> str:
    """抹掉两端必然不同的动态片段（耗时、版本行等）再比较。"""
    import re
    html = re.sub(r"\d+\.\d+\.\d+", "V", html)            # 版本号
    html = re.sub(r"/\s*\d+\s*ms", "/ T ms", html)         # 耗时
    html = re.sub(r"\d+ 行", "N 行", html)
    html = html.replace("Go Edition", "Edition").replace("Python Edition", "Edition")
    return html.strip()


def compare(go_html_path: str, py_html_path: str) -> int:
    with open(go_html_path, encoding="utf-8") as f:
        go = normalize(f.read())
    with open(py_html_path, encoding="utf-8") as f:
        py = normalize(f.read())
    if go == py:
        print("PARITY OK: Go 与 Python 页面输出一致")
        return 0
    # 给出首个差异位置，便于定位
    import difflib
    diff = list(difflib.unified_diff(go.splitlines(), py.splitlines(), "go", "python", lineterm=""))
    print(f"PARITY FAIL: {len(diff)} diff lines; first 40:")
    for line in diff[:40]:
        print(line)
    return 1


def main() -> int:
    ap = argparse.ArgumentParser()
    ap.add_argument("--gen-fixtures", metavar="DIR")
    ap.add_argument("--files", type=int, default=3)
    ap.add_argument("--lines", type=int, default=5000)
    ap.add_argument("--seed", type=int, default=42)
    ap.add_argument("--compare", nargs=2, metavar=("GO_HTML", "PY_HTML"))
    args = ap.parse_args()
    if args.gen_fixtures:
        gen_fixtures(args.gen_fixtures, args.files, args.lines, args.seed)
        return 0
    if args.compare:
        return compare(*args.compare)
    ap.print_help()
    return 2


if __name__ == "__main__":
    sys.exit(main())
