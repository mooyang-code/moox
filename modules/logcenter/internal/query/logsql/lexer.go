// 移植自 VictoriaLogs v1.55.0 `lib/logstorage/parser.go`（词法器 lexer、引号规则 quoteTokenIfNeeded 等），
// Copyright 2019-2026 VictoriaMetrics, Inc.，Apache-2.0（许可证见 modules/logcenter/third_party/victorialogs/LICENSE），有修改：
// 去掉查询选项栈与数学表达式用的停止词；词字符判断改用 storage.IsTokenRune；管道名、统计函数名、数学函数名改成静态名单
// （VictoriaLogs 从各自的解析器表里取，本模块只实现其中一部分，但引号规则与“暂不支持”的报错仍要认得全部名字）；
// 报错改为中文。

package logsql

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/mooyang-code/moox/modules/logcenter/internal/storage"
)

type lexer struct {
	// s 是还没解析的部分
	s string
	// sOrig 是完整的原文
	sOrig string
	// token 是当前的词（引号里的已去掉引号）；空表示到了结尾
	token string
	// rawToken 是当前的词去引号之前的原文
	rawToken string
	// prevRawToken 是上一个词去引号之前的原文
	prevRawToken string
	// isSkippedSpace 表示当前的词前面有空白
	isSkippedSpace bool
	// now 是解析时的“现在”（Unix 毫秒），用于 _time:5m 这类相对时间
	now int64
	// depth 是当前括号与 NOT 的嵌套层数，超过 maxNestingDepth 报错，免得深嵌套把栈撑爆
	depth int
	// regexpBytes 是已解析的正则合计字节数，超过 MaxRegexpBytes 报错
	regexpBytes int
}

// addRegexp 记下一个正则的长度；一条查询里的正则合计超过 MaxRegexpBytes 时报错。
func (lex *lexer) addRegexp(expr string) error {
	lex.regexpBytes += len(expr)
	if lex.regexpBytes > MaxRegexpBytes {
		return fmt.Errorf("正则合计太长（至少 %d 字节），一条查询里的正则合计最多 %d 字节", lex.regexpBytes, MaxRegexpBytes)
	}
	return nil
}

func newLexer(s string, now int64) *lexer {
	lex := &lexer{s: s, sOrig: s, now: now}
	lex.nextToken()
	return lex
}

func (lex *lexer) backupState() lexer { return *lex }

func (lex *lexer) restoreState(ls lexer) { *lex = ls }

func (lex *lexer) isEnd() bool {
	return len(lex.s) == 0 && len(lex.token) == 0 && len(lex.rawToken) == 0
}

func (lex *lexer) isQuotedToken() bool {
	return lex.token != lex.rawToken
}

func (lex *lexer) nextCompoundToken() (string, error) {
	return lex.nextCompoundTokenExt(nil)
}

// nextCompoundTokenExt 读一个复合词：相邻（中间没有空白）的普通词与连接符（+ - / : . $）拼在一起，如 2026-12-04T08:00:00+08:00、
// view/follow_apply.go:308；引号里的词单独成词。stopTokens 里的词不能出现在复合词里。
func (lex *lexer) nextCompoundTokenExt(stopTokens []string) (string, error) {
	if lex.isQuotedToken() {
		s := lex.token
		lex.nextToken()
		return s, nil
	}

	if !lex.isSkippedSpace && lex.isKeywordAny(deniedFirstCompoundTokens) && isWord(lex.prevRawToken) {
		return "", fmt.Errorf("%q 与 %q 之间缺少空白", lex.prevRawToken, lex.token)
	}

	if !lex.isAllowedCompoundToken(stopTokens) {
		return "", fmt.Errorf("这里不能以 %q 开头，需要时请加引号", lex.token)
	}

	s := lex.token
	lex.nextToken()

	for !lex.isSkippedSpace && lex.isAllowedCompoundToken(stopTokens) {
		s += lex.rawToken
		lex.nextToken()
	}

	if slices.Contains(glueCompoundTokens, s) {
		// 单个连接符容易写错，要求加引号
		return "", fmt.Errorf("不能单独写 %q，需要时请加引号", s)
	}
	return s, nil
}

func (lex *lexer) isAllowedCompoundToken(stopTokens []string) bool {
	if lex.isQuotedToken() {
		return false
	}
	if len(lex.token) == 0 {
		return false
	}
	if lex.isKeywordAny(stopTokens) {
		return false
	}
	if lex.isKeywordAny(glueCompoundTokens) {
		return true
	}
	return isWord(lex.token)
}

func isWord(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !storage.IsTokenRune(r) {
			return false
		}
	}
	return true
}

// deniedFirstCompoundTokens 是复合词前面没有空白时不能作为开头的连接符。
var deniedFirstCompoundTokens = []string{"/", ".", "$"}

// glueCompoundTokens 是可以出现在不带引号的复合词里的连接符。
var glueCompoundTokens = []string{
	"+", // 时间里的时区：2025-07-20T10:20:30+03:00
	"-", // 主机名：foo-bar-baz
	"/", // 路径：foo/bar/baz
	":", // 地址：foo:1235
	".", // 域名：foobar.com
	"$", // 变量：$foo
}

func (lex *lexer) isPrevRawToken(tokens []string) bool {
	return slices.Contains(tokens, strings.ToLower(lex.prevRawToken))
}

func (lex *lexer) checkPrevAdjacentToken(tokens ...string) error {
	if lex.isSkippedSpace || lex.prevRawToken == "" {
		return nil
	}
	if !lex.isPrevRawToken(tokens) {
		return fmt.Errorf("%q 与 %q 之间缺少空白或冒号；可能需要把整串加引号", lex.prevRawToken, lex.token)
	}
	return nil
}

func (lex *lexer) isQueryPartTrailer() bool {
	return lex.isKeywordAny(queryPartTrailers)
}

// queryPartTrailers 是过滤与管道的结束符：| 分隔管道，) 结束括号里的查询，; 与结尾结束整个查询。
var queryPartTrailers = []string{"|", ")", ";", ""}

func (lex *lexer) isKeyword(keywords ...string) bool {
	return lex.isKeywordAny(keywords)
}

func (lex *lexer) isKeywordAny(keywords []string) bool {
	if lex.isQuotedToken() {
		return false
	}
	return slices.Contains(keywords, strings.ToLower(lex.token))
}

// context 返回已解析部分的最后 50 个字节，放进报错里帮助定位。
func (lex *lexer) context() string {
	tail := lex.sOrig[:len(lex.sOrig)-len(lex.s)]
	if len(tail) > 50 {
		tail = tail[len(tail)-50:]
		for len(tail) > 0 && !utf8.RuneStart(tail[0]) {
			tail = tail[1:]
		}
	}
	return tail
}

func (lex *lexer) nextCharToken(s string, size int) {
	lex.token = s[:size]
	lex.rawToken = lex.token
	lex.s = s[size:]
}

// nextToken 把 lex.token 移到下一个词。
func (lex *lexer) nextToken() {
	s := lex.s
	lex.prevRawToken = lex.rawToken
	lex.token = ""
	lex.rawToken = ""
	lex.isSkippedSpace = false

	if len(s) == 0 {
		return
	}

again:
	r, size := utf8.DecodeRuneInString(s)
	if r == utf8.RuneError {
		lex.nextCharToken(s, size)
		return
	}

	// 跳过空白
	for unicode.IsSpace(r) {
		lex.isSkippedSpace = true
		s = s[size:]
		r, size = utf8.DecodeRuneInString(s)
	}

	if r == '#' {
		// 注释到行尾
		n := strings.IndexByte(s, '\n')
		if n < 0 {
			s = ""
		} else {
			s = s[n+1:]
		}
		goto again
	}

	// 普通词
	tokenLen := 0
	for storage.IsTokenRune(r) {
		tokenLen += size
		r, size = utf8.DecodeRuneInString(s[tokenLen:])
	}
	if tokenLen > 0 {
		lex.nextCharToken(s, tokenLen)
		return
	}

	switch r {
	case '"', '`':
		prefix, err := strconv.QuotedPrefix(s)
		if err != nil {
			lex.nextCharToken(s, 1)
			return
		}
		token, err := strconv.Unquote(prefix)
		if err != nil {
			lex.nextCharToken(s, 1)
			return
		}
		lex.token = token
		lex.rawToken = prefix
		lex.s = s[len(prefix):]
		return
	case '\'':
		var b []byte
		for !strings.HasPrefix(s[size:], "'") {
			ch, _, newTail, err := strconv.UnquoteChar(s[size:], '\'')
			if err != nil {
				lex.nextCharToken(s, 1)
				return
			}
			b = utf8.AppendRune(b, ch)
			size = len(s) - len(newTail)
		}
		size++
		lex.token = string(b)
		lex.rawToken = s[:size]
		lex.s = s[size:]
		return
	case '=':
		if strings.HasPrefix(s[size:], "~") {
			lex.nextCharToken(s, 2)
			return
		}
		lex.nextCharToken(s, 1)
		return
	case '!':
		if strings.HasPrefix(s[size:], "~") || strings.HasPrefix(s[size:], "=") {
			lex.nextCharToken(s, 2)
			return
		}
		lex.nextCharToken(s, 1)
		return
	default:
		lex.nextCharToken(s, size)
		return
	}
}

// quoteTokenIfNeeded 在 s 不是普通词、或是保留字、管道名、统计函数名、数学函数名时加双引号。
func quoteTokenIfNeeded(s string) string {
	if !needQuoteToken(s) {
		return s
	}
	return strconv.Quote(s)
}

func isNumberPrefix(s string) bool {
	if len(s) == 0 {
		return false
	}
	if s[0] == '-' || s[0] == '+' {
		s = s[1:]
		if len(s) == 0 {
			return false
		}
	}
	if len(s) >= 3 && strings.EqualFold(s, "inf") {
		return true
	}
	if s[0] == '.' {
		s = s[1:]
		if len(s) == 0 {
			return false
		}
	}
	return s[0] >= '0' && s[0] <= '9'
}

func needQuoteToken(s string) bool {
	if !isWord(s) {
		return true
	}
	sLower := strings.ToLower(s)
	if _, ok := reservedKeywords[sLower]; ok {
		return true
	}
	return isPipeName(sLower) || isStatsFuncName(sLower) || slices.Contains(mathFuncNames, sLower)
}

func isPipeName(s string) bool { return slices.Contains(pipeNames, strings.ToLower(s)) }

func isStatsFuncName(s string) bool { return slices.Contains(statsFuncNames, strings.ToLower(s)) }

// reservedKeywords 是不加引号就会被当成语法的词。
var reservedKeywords = func() map[string]struct{} {
	kws := []string{
		// 空串表示结尾
		"",
		// 逻辑运算
		"and", "or", "not", "!",
		// 括号
		"(", ")",
		// 流过滤 _stream:{foo=~"bar", baz="a"}
		"{", "}", "=", "!=", "=~", "!~", ",",
		// 管道分隔
		"|",
		// 字段名与条件之间
		":",
		// 前缀
		"*",
		// 时间过滤 _time:(now-1h, now]
		"[", "]", "now", "offset", "-",
		// 过滤函数
		"contains_all", "contains_any", "json_array_contains_any", "contains_common_case", "eq_field", "equals_common_case",
		"exact", "i", "in", "ipv4_range", "ipv6_range", "le_field", "len_range", "lt_field", "pattern_match",
		"pattern_match_full", "pattern_match_prefix", "pattern_match_suffix", "range", "re", "seq", "string_range", "value_type",
		// 查询选项
		"options",
		// 管道里的关键字
		"if", "by", "as", "from",
	}
	m := make(map[string]struct{}, len(kws))
	for _, kw := range kws {
		m[kw] = struct{}{}
	}
	return m
}()

// pipeNames 是 VictoriaLogs v1.55.0 的全部管道名（本模块只实现设计 6.5 里的几个，其余报“暂不支持”）。
var pipeNames = []string{
	"block_stats", "blocks_count", "coalesce", "collapse_nums", "copy", "cp", "decolorize", "del", "delete", "drop",
	"drop_empty_fields", "extract", "extract_regexp", "eval", "facets", "field_names", "field_values", "fields", "filter",
	"first", "format", "generate_sequence", "hash", "join", "json_array_concat", "json_array_len", "head", "keep", "last",
	"len", "limit", "math", "mv", "offset", "order", "pack_json", "pack_logfmt", "query_stats", "rename", "replace",
	"replace_regexp", "rm", "running_stats", "sample", "set_stream_fields", "skip", "sort", "split", "stats",
	"stats_remote", "stream_context", "time_add", "top", "total_stats", "union", "uniq", "unpack_json", "unpack_logfmt",
	"unpack_syslog", "unpack_words", "unroll", "where",
}

// statsFuncNames 是 VictoriaLogs v1.55.0 的全部统计函数名。
var statsFuncNames = []string{
	"any", "avg", "count", "count_empty", "count_uniq", "count_uniq_hash", "field_max", "field_min", "histogram",
	"json_values", "max", "median", "min", "quantile", "rate", "rate_sum", "row_any", "row_max", "row_min", "stddev",
	"sum", "sum_len", "uniq_values", "values",
}

// mathFuncNames 是 VictoriaLogs v1.55.0 math 管道的函数名（只用于引号规则）。
var mathFuncNames = []string{"abs", "ceil", "exp", "floor", "ln", "max", "min", "now", "rand", "round"}
