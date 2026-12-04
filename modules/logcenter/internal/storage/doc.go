// Package storage 是日志中心的存储引擎：按 UTC 日分区、按列存放、zstd 压缩、每块带布隆过滤器（设计 6.3）。
package storage
