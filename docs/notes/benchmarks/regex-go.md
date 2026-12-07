# Go 正则基准：R26 上限的量级依据

> 本文是开发过程记录，仅供追溯，不替代当前版本验证。

- 日期：2026-11-06
- 用途：为 ADR 0018 R26 的「编译后指令数上限 + 单字段字节上限」提供实测数据。**这是量级参考**，
  不是 SLA、不是容量承诺，也不能直接外推到其他机器或其他输入形态。
- 代码：`internal/traffic/filter/regex_bench_test.go`（`package filter`，只依赖标准库 `regexp`）。

## 环境

| 项目 | 值 |
| ---- | ---- |
| 机器 | Apple Silicon（darwin/arm64）开发机 |
| Go | go1.26.4 darwin/arm64 |
| 并行度 | 基准名后缀 `-18`（GOMAXPROCS 18）；每个用例都是单 goroutine 同步匹配，并行度不影响单次耗时 |
| 输入 | 固定随机种子 `20261106`，同一机器重复运行输入完全一致 |

## 复跑方式

```bash
export PATH=<Go bin>:$PATH

# 编译后指令数与锚定前缀
go test ./internal/traffic/filter -run TestRegexProgramInstructionCounts -v

# 单次迭代耗时（本文表格用的就是它：-benchtime=1x -count=3，取中位数）
go test ./internal/traffic/filter -run XXX -bench BenchmarkRegexMatch -benchtime=1x -count=3

# 位置查找（FindIndex）对照
go test ./internal/traffic/filter -run XXX -bench BenchmarkRegexFindIndex -benchtime=1x
```

## 被测量的正则

| 名称 | 正则 | 编译后指令数 | 代表性 |
| ---- | ---- | ------------: | ------ |
| literal-prefix | `^https?://api\.example\.com/v1/users` | 36 | 有字面前缀的简单 URL 过滤 |
| case-insensitive-substring | `(?i)content-type:\s*application/json` | 33 | `(?i)` 子串匹配 |
| char-class | `[a-zA-Z0-9_.-]{3,32}@[a-z0-9-]{2,}\.(com\|cn\|net\|org)` | 83 | 字符类组合 |
| nested-repeat | `(\w+\s*){1,20}qqqq` | 145 | 嵌套重复 |
| large-program | `([a-z0-9]{1,30}:){1,30}Z` | 1892 | 指令数很大（30×30 嵌套重复） |

输入：1 / 3 / 16 MiB 的随机 ASCII 与随机 UTF-8（约 1/4 字符是多字节字符）。

为了让后两个模式每次都走**完整非命中扫描**（预算要覆盖的是上界），随机字母表去掉了 `q` 与 `Z`：
这两个字母是模式结尾的字面量，随机正文偶发命中会让 `Match` 提前返回，测出的就不是最坏值。
这一点在复跑时会在结果里体现（带 `q`/`Z` 的输入在部分规模上快 1–2 个数量级）。

## 匹配耗时（`regexp.Match`，3 次中位数）

| 模式 | 1MiB ASCII | 1MiB UTF-8 | 3MiB ASCII | 3MiB UTF-8 | 16MiB ASCII | 16MiB UTF-8 |
| ---- | ---------: | ---------: | ---------: | ---------: | ----------: | ----------: |
| literal-prefix | 11µs | 13µs | 11µs | 10µs | 8µs | 10µs |
| case-insensitive-substring | 12ms | 11ms | 41ms | 39ms | 195ms | 174ms |
| char-class | 81ms | 83ms | 236ms | 243ms | 1294ms | 1301ms |
| nested-repeat | 161ms | 79ms | 508ms | 86ms | 2468ms | 145ms |
| large-program | 27ms | 81ms | 82ms | 245ms | 453ms | 1463ms |

吞吐（MB/s，同一批数据）：literal-prefix 几乎 FREE（0.04–2.6 GB/s，Go 用锚定字面前缀做了索引扫描）；
case-insensitive-substring ≈ 75–96 MB/s；char-class ≈ 13 MB/s；nested-repeat 6–116 MB/s（随输入形态变化很大）；
large-program 11–38 MB/s。

`FindIndex`（取位置，不只是布尔判定）与 `Match` 在同一量级：最慢的 `nested-repeat/16MiB/ASCII` 约 2.8s，
`char-class/16MiB` 约 1.4s，其余同规模差异在 ±20% 内。因此“需要位置才用 FindIndex”不是新的风险来源。

## 读这张表能得到的结论

1. **指令数不是耗时的主要驱动因素。** 1892 指令的 `large-program` 比 83 指令的 `char-class` 快；
   最慢的两个用例分别是 145 指令和 83 指令。指令数影响的是编译时间/内存与最坏活跃状态数，
   不能当成“耗时上界”的唯一代理。
2. **字面前缀收益极大。** `^https?://api\.example\.com/v1/users` 在 16 MiB 上是微秒级，
   因为 Go 提取了完整锚定前缀后只做索引查找。用户写“具体 host + 路径”的 URL 过滤几乎免费。
3. **无前缀的字符类组合是最常见的真实慢路径**（13 MB/s）：3 MiB 约 0.24s，16 MiB 约 1.3s。
4. **16 MiB 单字段不可接受**：最坏用例 2.5–2.8s，一个 body 正则就能吃掉 search 的 5s 总预算的一半以上。

## 对 R26 两个参数的建议

| 参数 | 建议值 | 依据 |
| ---- | ------ | ---- |
| 单字段字节上限 | **3 MiB（确认现有决定）** | 3 MiB 时实测最坏单字段求值 ≈ 0.5s（`nested-repeat/3MiB/ASCII` 508ms），常见形态 0.04–0.24s。按“字段之间检查截止”的实现，5s 总预算可覆盖约 10 个最坏字段，或数百个常见字段。16 MiB 时最坏 2.5s+，单个字段就可能撞上预算，所以不放宽。 |
| 编译后指令数上限 | **2000** | ① Go 自身已经限制嵌套重复的「最大重复数乘积 ≤ 1000」（`regexp/syntax` 的 `repeatIsValid`），实测 `([a-z0-9]{1,31}:){1,31}Z` = 2017 指令是能通过解析的最大同族写法；2000 与这条内建边界同量级。② 实测 1892 指令的模式在 3 MiB 上 ≤ 250ms，不超过字段预算。③ 上限的主要作用是把“巨大交替/字符类”程序挡在编译前（`\p{L}` 一类字符类一次就是上千条指令），而不是拟合耗时曲线。 |

配套要求（不属于本包实现）：指令数上限必须在读源前用 `syntax.Parse`+`syntax.Compile` 判定并报
`FILTER_REGEX_UNSUPPORTED` 同类错误；单字段截断按 ADR 0018 R26 的三值语义报告“被截断”，
不能把截断后的“未命中”当成“整段未命中”。

## 局限

- 单次迭代测量（`-benchtime=1x`），只取 3 次中位数；重复运行间的波动在 ±20% 内，16 MiB 大用例更大。
  这些数字适合判断量级与相对关系，不适合作为性能回归门槛。
- 输入是随机正文，不是真实业务流量。真实文本的字符分布、重复结构与 UTF-8 比例都会改变常数因子。
- 只测了 Go `regexp` 单次求值，不含 base64 解码、JSON 解析、字段截断与 deadline 检查；
  端到端预算必须把那些成本加回去实测（检查点 3 的验收脚本负责）。
- 没有测编译时间随指令数的增长（只测了 1892 指令约 121µs 的编译耗时）。若未来允许更大程序，
  需要单独测量编译期内存与延迟。
- 没有覆盖 PCRE 专有构造（lookaround/backreference）：Go 不支持，ADR 0018 要求报错而不是近似改写。
