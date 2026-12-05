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

本模块另加的部分（不是移植）：`internal/storage/tokens.go` 在分词结果之外收录连续汉字的相邻两字组合，供含汉字的子串条件跳过块。
