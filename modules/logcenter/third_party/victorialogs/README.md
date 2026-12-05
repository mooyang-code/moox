# VictoriaLogs 移植说明

日志中心（`modules/logcenter`）的存储与查询以 VictoriaLogs 为蓝本自己写，只有下表里的文件是从 VictoriaLogs 移植来的。

- 来源：<https://github.com/VictoriaMetrics/VictoriaLogs>，标签 `v1.55.0`
- 版权与许可：Copyright 2019-2026 VictoriaMetrics, Inc.，Apache License 2.0，全文见本目录的 `LICENSE`。VictoriaLogs 的源码文件没有逐文件的版权头，也没有 NOTICE 文件。
- 移植的 Go 文件开头都注明了出处与修改。

| 本模块文件 | 来源文件 | 修改 |
| --- | --- | --- |
| `internal/storage/tokenizer.go` | `lib/logstorage/tokenizer.go` | 只改包名 |
| `internal/storage/tokenizer_test.go` | `lib/logstorage/tokenizer_test.go` | 只改包名 |
| `internal/storage/bloomfilter.go` | `lib/logstorage/bloomfilter.go` | 不引入 VictoriaMetrics 的 `lib/*`：大端序编解码改用 `encoding/binary`，`SetLength` 改为本文件的 `setLength`，字符串哈希改用 `xxhash.Sum64String`，缓冲池改为直接分配；哈希值按小端序写进缓冲（与 amd64、arm64 上原文按本机字节序写的结果相同）；删掉按预先算好的哈希建过滤器的那条路径（它依赖没有移植的 `tokenizeHashes`） |
| `internal/storage/bloomfilter_test.go` | `lib/logstorage/bloomfilter_test.go` | 删掉依赖 `tokenizeHashes` 的两处，其余用例不变 |
| `internal/query/logsql/lexer.go` | `lib/logstorage/parser.go`（词法器、引号规则） | 去掉查询选项栈与数学表达式的停止词；词字符判断改用 `storage.IsTokenRune`；管道名、统计函数名、数学函数名改成静态名单（本模块只实现其中一部分，但引号规则与“暂不支持”的报错要认得全部名字）；报错改为中文 |
| `internal/query/logsql/parser.go` | `lib/logstorage/parser.go`、`parser_utils.go`，以及 `pipe.go`、`pipe_fields.go`、`pipe_sort.go`、`pipe_limit.go`、`pipe_offset.go`、`pipe_filter.go`、`pipe_top.go`、`pipe_uniq.go`、`pipe_stats.go`、`stats_*.go` 里的解析函数 | 只保留设计 6.5 子集，解析结果直接是本模块的过滤节点与管道；其余写法报中文错误；查询选项、子查询、`_stream_id`、`day_range`/`week_range`、通配字段名、stats 的 `if`/`switch`、sort 的 `partition by`/`rank`、top 的 `rank`、uniq 的 `filter` 不支持；字段比较只收数值；时间用毫秒 |
| `internal/query/logsql/stream_filter.go` | `lib/logstorage/stream_filter.go` | 解析结果直接是 `Stream` 节点；`in`、`not_in` 保留为取值列表；正则用 Go `regexp` 整串匹配；流名的解析与匹配不要 |
| `internal/query/logsql/time.go` | `lib/logstorage/parser.go`（`adjustEndTimestamp` 等）、`values_encoder.go`（`tryParseDuration`） | VictoriaMetrics `lib/timeutil.ParseTimeAt` 改写为 `parseTimeAt`（不引入 VictoriaMetrics 的 `lib/*`）；不带时区的时间按本机时区解释 |
| `internal/query/logsql/match.go` | `lib/logstorage/filter_phrase.go`、`filter_prefix.go`、`filter_any_case_phrase.go`、`filter_any_case_prefix.go`、`filter_substring.go`、`filter_exact_prefix.go` 的逐值匹配函数 | 只保留对单个字符串值的匹配；含汉字的词、短语、前缀按子串匹配（本模块另加的规则，设计 6.5） |

本模块另加的部分（不是移植）：`internal/storage/tokens.go` 在分词结果之外收录连续汉字的相邻两字组合，供含汉字的子串条件跳过块；`internal/query/logsql/filter.go`、`pipes.go` 的过滤节点与管道定义，以及 `internal/query` 里的过滤执行、管道与统计函数，都是对照 VictoriaLogs 文档与源码的语义重写的，不是移植。
