# 🚀 nginx-report 0.4.0 性能优化与架构重构

> **0.4.1 勘误**：以下为 0.4.0 历史记录。原测试漏掉了状态码、共享报表竞态、尾行和容量低估；原 HTML 比较还会忽略部分 IP 和扫描行数。Python 两组基准方法不同，不能据此计算加速比。实际配置和限制见[新版说明](../../../readme.zh-cn.md)。

> 日期：2026-12-23 · 作者：opencode（GLM）· 协作：Codex
> 详细版（架构图、代码讲解、压测数据）：[index.html](./index.html)

## 背景

2026-12-22，部署 nginx-report 的阿里云 ECS（2 核 / 1.64 GiB）一天内两次整机卡死：
Swap（7 GiB）全部耗尽、I/O wait 79.6%、load 70+，SSH/FRP/EasyTier 全部失联。
监控与日志交叉定位：报表后端在并发请求下重复解析日志、内存分配失控是最可疑的诱因。

本地基准（15 个合成日志文件，约 33 万行）复现了问题：

| 场景（0.3.0 Go） | 实测 |
|---|---:|
| 追加 1 行日志后的重新解析分配 | 16.89 MiB |
| 8 并发同时失效的重复解析 | 8 份对象 / 135.10 MiB |

## 十项优化

| # | 优化 | 0.3.0 问题 | 0.4.0 方案 |
|---|---|---|---|
| 01 | 并发解析合并 | 锁只保护 map，失效后各自解析 | singleflight：同 key 并发只算一次 |
| 02 | 日志增量读取 | size/mtime 变化即全量重读 | inode+偏移+尾行处理，只读新增字节 |
| 03 | 有界并发 | 每请求直接进入重计算 | 信号量+等待队列+过载降级页 |
| 04 | 内存滞留 | IP/Host 切片引用整行日志 | 只存必要字段（TS/IP/Cls/Host） |
| 05 | 请求取消 | 客户端断开仍继续计算 | WorkCtx 贯穿聚合链路 |
| 06 | 聚合结果缓存 | 每请求全量重算 | 按「影响口径的参数+数据版本」缓存 |
| 07 | 排序/分页 | 每次翻页全量排序且原地修改 | 排序索引缓存，不污染共享快照 |
| 08 | 解析器优化 | 正则/Split/Fields 大量分配 | 手写解析、days-from-civil 无分配 |
| 09 | 属地查询 | 当前页触发全量检查 | 去重有界队列+常驻 worker |
| 10 | 缓存预算 | 超 96 个文件全清空 | 字节预算 LRU（默认 96 MiB） |

## 新增配置（两端一致）

`REPORT_WORKERS`(2) `REPORT_QUEUE_SIZE`(8) `QUEUE_TIMEOUT`(3s) `REPORT_TIMEOUT`(15s)
`FILE_CACHE_MB`(96) `REPORT_CACHE_MB`(32) `REPORT_CACHE_TTL`(10s) `LOOKUP_QUEUE_SIZE`(1024)

## 双端对称结构

```text
go/                              python/
├── main.go      入口/路由       ├── main.py
├── config.go    环境变量        ├── config.py
├── version.go   0.4.0           ├── version.py
├── models.go    数据结构        └──（models 语义合并进 logs/report）
├── parser.go    单行解析
├── logs.go      增量/singleflight
├── cache.go     字节预算 LRU
├── work.go      信号量/取消
├── report.go    聚合+报表缓存
├── page.go      排序索引/图表桶
├── locations.go 属地+SQLite+队列
├── api.go       外部属地 API
└── templates/ static/          └── templates/ static/
```

## 实测结果（Go，GOMAXPROCS=2，15 文件 ≈33.5 万行）

| 场景 | 0.3.0 | 0.4.0 | 改善 |
|---|---:|---:|---|
| 追加 1 行累计分配 | 16.89 MiB | **0.02 MiB** | ~845× |
| 8 并发追加累计分配 | 135.10 MiB | **0.02 MiB** | ~6755× |
| 8 并发独立快照 | 8 份 | **1 份** | singleflight 生效 |
| 追加后 7 天报表渲染 | 39.1 ms / 19.18 MiB | **10.6 ms / 2.44 MiB** | ~3.7× / ~8× |
| 热缓存报表 | 14.1 ms | 11.0 ms | 持平偏优 |

Python 端（同一测试逻辑）：追加 8 并发从 1571 ms → **1.5 ms**，独立快照 8 → 1。

## 正确性验证

- `go test -race`：通过（并发合并、增量读取、报表缓存、排序隔离）。
- 双端一致性：同一批 6000 条合成日志，Go/Python 渲染 HTML **逐字节一致**
  （`scripts/parity_check.py --compare`，仅版本行与 Edition 字样允许不同）。
- 兼容性：旧 SQLite 库缺列自动补齐逻辑保留。

## 复现命令

```bash
cd go
go test -race -run 'TestSmoke|TestDec22' -count=1 -v .

# 双端一致性
python scripts/parity_check.py --gen-fixtures /tmp/parity --files 3 --lines 2000
# 分别以 LOG_DIR=/tmp/parity LOOKUP=0 启动两端，保存 / 输出后：
python scripts/parity_check.py --compare go.html py.html
```

## 遗留与后续

- 0.4.1 计划：日期时间范围选择器、状态码筛选（数据结构已保留秒级 TS 与完整 Cls 基础）。
- 部署建议：容器内存限制 + `GOMEMLIMIT`，详见 readme 部署章节。
