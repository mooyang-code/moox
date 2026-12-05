package storage

import (
	"unicode"
	"unicode/utf8"
)

// 布隆过滤器收录的词：VictoriaLogs 的分词结果，加上连续汉字的相邻两字组合。
//
// VictoriaLogs 把连续的字母（含汉字）当成一个词，“跟随应用行变更”整串是一个词，按“应用”查不到。
// 本模块对含汉字的查询词一律按子串匹配（设计 6.5），所以另外收录相邻两字组合：
// 查询词含两个及以上相邻汉字时，它的每个两字组合都必须出现在列值里，否则可以跳过这一块。
// 两字组合直接在原始字符串上取，不在分词结果里取：个别汉字（如“〇”）不算字母，不会出现在分词结果里。

// Tokens 返回 s 的去重后的词：分词结果与汉字两字组合。精确值条件用它判断能否跳过块。
func Tokens(s string) []string {
	t := getTokenizer()
	dst := appendTokens(t, nil, s)
	putTokenizer(t)
	return dst
}

// HanBigrams 返回 s 里连续汉字的相邻两字组合（去重）。含汉字的子串条件只能用它跳过块：
// 子串两端不一定落在词的边界上，分词结果不能用。
func HanBigrams(s string) []string {
	t := getTokenizer()
	dst := appendHanBigrams(t, nil, s)
	putTokenizer(t)
	return dst
}

// appendTokens 把 s 的分词结果与汉字两字组合追加到 dst；t 负责去重，同一个 t 连续处理多个值时跨值去重。
func appendTokens(t *tokenizer, dst []string, s string) []string {
	dst = t.tokenizeString(dst, s, false)
	if isASCII(s) {
		return dst
	}
	return appendHanBigrams(t, dst, s)
}

func appendHanBigrams(t *tokenizer, dst []string, s string) []string {
	prev := -1 // 上一个字符是汉字时为它的起始位置，否则为 -1
	for i, r := range s {
		if r < utf8.RuneSelf || !unicode.Is(unicode.Han, r) {
			prev = -1
			continue
		}
		if prev >= 0 {
			token := s[prev : i+utf8.RuneLen(r)]
			if _, ok := t.m[token]; !ok {
				t.m[token] = struct{}{}
				dst = append(dst, token)
			}
		}
		prev = i
	}
	return dst
}

// IsTokenRune 报告 r 是否是词的组成字符（字母、数字、下划线，与 VictoriaLogs 的分词相同）；LogsQL 的词法与词匹配用它。
func IsTokenRune(r rune) bool { return isTokenRune(r) }

// HasHan 报告 s 是否含汉字：含汉字的词、短语、前缀按子串匹配（设计 6.5）。
func HasHan(s string) bool {
	for _, r := range s {
		if r >= utf8.RuneSelf && unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}
