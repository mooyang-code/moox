// 移植自 VictoriaLogs v1.55.0 `lib/logstorage/filter_phrase.go`、`filter_prefix.go`、`filter_any_case_phrase.go`、
// `filter_any_case_prefix.go`、`filter_substring.go`、`filter_exact_prefix.go` 里的逐值匹配函数，
// Copyright 2019-2026 VictoriaMetrics, Inc.，Apache-2.0（许可证见 modules/logcenter/third_party/victorialogs/LICENSE），有修改：
// 只保留对单个字符串值的匹配（VictoriaLogs 按列类型、字典与布隆过滤器的批量匹配不要）；小写转换改用 strings.ToLower；
// 含汉字的词、短语、前缀按子串匹配是本模块另加的规则（设计 6.5），见各函数的说明。

package logsql

import (
	"strings"
	"unicode/utf8"

	"github.com/mooyang-code/moox/modules/logcenter/internal/storage"
)

// matchPhrase 报告 s 是否含有词或短语 phrase：phrase 以词字符开头（结尾）时，它在 s 里的前（后）一个字符不能是词字符。
// 空 phrase 只匹配空值。phrase 含汉字时按子串匹配（VictoriaLogs 把连续汉字当成一个词，按词匹配查不到词中间的汉字）。
func matchPhrase(s, phrase string) bool {
	if len(phrase) == 0 {
		return len(s) == 0
	}
	if storage.HasHan(phrase) {
		return strings.Contains(s, phrase)
	}
	return getPhrasePos(s, phrase) >= 0
}

func getPhrasePos(s, phrase string) int {
	if len(phrase) == 0 {
		return 0
	}
	if len(phrase) > len(s) {
		return -1
	}

	r := rune(phrase[0])
	if r >= utf8.RuneSelf {
		r, _ = utf8.DecodeRuneInString(phrase)
	}
	startsWithToken := storage.IsTokenRune(r)

	r = rune(phrase[len(phrase)-1])
	if r >= utf8.RuneSelf {
		r, _ = utf8.DecodeLastRuneInString(phrase)
	}
	endsWithToken := storage.IsTokenRune(r)

	pos := 0
	for {
		n := strings.Index(s[pos:], phrase)
		if n < 0 {
			return -1
		}
		pos += n
		// 找到的位置前后必须是非词字符
		if startsWithToken && pos > 0 {
			r := rune(s[pos-1])
			if r >= utf8.RuneSelf {
				r, _ = utf8.DecodeLastRuneInString(s[:pos])
			}
			if r == utf8.RuneError || storage.IsTokenRune(r) {
				pos++
				continue
			}
		}
		if endsWithToken && pos+len(phrase) < len(s) {
			r := rune(s[pos+len(phrase)])
			if r >= utf8.RuneSelf {
				r, _ = utf8.DecodeRuneInString(s[pos+len(phrase):])
			}
			if r == utf8.RuneError || storage.IsTokenRune(r) {
				pos++
				continue
			}
		}
		return pos
	}
}

// matchPrefix 报告 s 里是否有以 prefix 开头的词：prefix 以词字符开头时，它在 s 里的前一个字符不能是词字符。
// 空 prefix 匹配任何非空值。prefix 含汉字时按子串匹配（理由同 matchPhrase）。
func matchPrefix(s, prefix string) bool {
	if len(prefix) == 0 {
		return len(s) > 0
	}
	if len(prefix) > len(s) {
		return false
	}
	if storage.HasHan(prefix) {
		return strings.Contains(s, prefix)
	}

	r := rune(prefix[0])
	if r >= utf8.RuneSelf {
		r, _ = utf8.DecodeRuneInString(prefix)
	}
	startsWithToken := storage.IsTokenRune(r)
	offset := 0
	for {
		n := strings.Index(s[offset:], prefix)
		if n < 0 {
			return false
		}
		offset += n
		if startsWithToken && offset > 0 {
			r := rune(s[offset-1])
			if r >= utf8.RuneSelf {
				r, _ = utf8.DecodeLastRuneInString(s[:offset])
			}
			if r == utf8.RuneError || storage.IsTokenRune(r) {
				offset++
				continue
			}
		}
		return true
	}
}

// matchAnyCasePhrase 同 matchPhrase，不分大小写；phraseLowercase 已转成小写。
func matchAnyCasePhrase(s, phraseLowercase string) bool {
	if len(phraseLowercase) == 0 {
		return len(s) == 0
	}
	if len(phraseLowercase) > len(s) {
		return false
	}
	return matchPhrase(strings.ToLower(s), phraseLowercase)
}

// matchAnyCasePrefix 同 matchPrefix，不分大小写；prefixLowercase 已转成小写。
func matchAnyCasePrefix(s, prefixLowercase string) bool {
	if len(prefixLowercase) == 0 {
		return len(s) > 0
	}
	if len(prefixLowercase) > len(s) {
		return false
	}
	return matchPrefix(strings.ToLower(s), prefixLowercase)
}

// matchSubstring 报告 s 是否含有子串 substring；空子串匹配任何值（含空值）。
func matchSubstring(s, substring string) bool {
	if len(substring) == 0 {
		return true
	}
	if len(substring) > len(s) {
		return false
	}
	return strings.Contains(s, substring)
}

// matchExactPrefix 报告 s 是否以 prefix 开头（空 prefix 匹配任何值，含空值）。
func matchExactPrefix(s, prefix string) bool {
	return strings.HasPrefix(s, prefix)
}
