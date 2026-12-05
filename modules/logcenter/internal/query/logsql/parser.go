// 移植自 VictoriaLogs v1.55.0 `lib/logstorage/parser.go`、`parser_utils.go`，以及各管道与统计函数的解析
// （`pipe.go`、`pipe_fields.go`、`pipe_sort.go`、`pipe_limit.go`、`pipe_offset.go`、`pipe_filter.go`、`pipe_top.go`、
// `pipe_uniq.go`、`pipe_stats.go`、`stats_*.go` 里的 parse* 函数），Copyright 2019-2026 VictoriaMetrics, Inc.，Apache-2.0
// （许可证见 modules/logcenter/third_party/victorialogs/LICENSE），有修改：
//   - 只保留设计 6.5 子集的过滤、管道与统计函数，解析结果直接是本模块的过滤节点与管道；其余写法报中文错误（如“暂不支持管道 extract”），
//     不悄悄忽略；
//   - 查询选项 options(…)、子查询 in(<查询>)、_stream_id、day_range、week_range、通配字段名（*:x、foo*:x）、stats 的 if 与 switch、
//     sort 的 partition by 与 rank、top 的 rank、uniq 的 filter、fields 的通配都不支持；
//   - 字段比较只收数值（VictoriaLogs 对非数值做字符串比较）；时间用毫秒；报错改为中文。

package logsql

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Parse 解析 LogsQL 文本。now 是“现在”（Unix 毫秒），用于 _time:5m 这类相对时间。
func Parse(s string, now int64) (*Query, error) {
	if len(s) > MaxQueryBytes {
		return nil, fmt.Errorf("LogsQL 太长（%d 字节），最多 %d 字节", len(s), MaxQueryBytes)
	}
	lex := newLexer(s, now)
	q, err := parseQuery(lex)
	if err != nil {
		return nil, err
	}
	if !lex.isEnd() {
		return nil, fmt.Errorf("LogsQL 在 [%s] 之后有多余的内容 %q", lex.context(), lex.token)
	}
	if err := checkFieldLists(q); err != nil {
		return nil, err
	}
	return q, nil
}

// MaxListFields 是一个字段列表（fields、sort by、stats by、top/uniq by、统计函数的参数）最多的字段个数。
// 执行时按“行数 × 字段个数”分配，同一长字段重复上万次时一行就要上百 MiB；日志一行最多约 45 个字段，100 足够。
const MaxListFields = 100

func checkFieldLists(q *Query) error {
	check := func(what string, n int) error {
		if n > MaxListFields {
			return fmt.Errorf("%s 写了 %d 个字段，最多 %d 个", what, n, MaxListFields)
		}
		return nil
	}
	for _, p := range q.Pipes {
		var err error
		switch p := p.(type) {
		case *FieldsPipe:
			err = check("fields", len(p.Fields))
		case *SortPipe:
			err = check("sort by", len(p.By))
		case *TopPipe:
			err = check("top by", len(p.By))
		case *UniqPipe:
			err = check("uniq by", len(p.By))
		case *StatsPipe:
			err = check("stats by", len(p.By))
			for i := range p.Funcs {
				if err == nil {
					err = check(p.Funcs[i].Name, len(p.Funcs[i].Fields))
				}
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func parseQuery(lex *lexer) (*Query, error) {
	if lex.isKeyword("options") {
		return nil, fmt.Errorf("暂不支持查询选项 options(…)")
	}
	var q Query
	f, err := parseFilter(lex)
	if err != nil {
		return nil, fmt.Errorf("%w；位置：[%s]", err, lex.context())
	}
	q.Filter = toAnd(f)
	if lex.isKeyword("|") {
		lex.nextToken()
		pipes, err := parsePipes(lex)
		if err != nil {
			return nil, fmt.Errorf("%w；位置：[%s]", err, lex.context())
		}
		q.Pipes = pipes
	}
	if lex.isKeyword(";") {
		lex.nextToken()
	}
	return &q, nil
}

// toAnd 把过滤整理成顶层 AND：嵌套的 AND 展开，匹配全部的 * 去掉。
func toAnd(f Filter) *And {
	out := &And{}
	var add func(f Filter)
	add = func(f Filter) {
		switch f := f.(type) {
		case *And:
			for _, c := range f.Filters {
				add(c)
			}
		case *Noop:
		default:
			out.Filters = append(out.Filters, f)
		}
	}
	add(f)
	return out
}

func parseFilter(lex *lexer) (Filter, error) {
	if lex.isQueryPartTrailer() {
		return nil, fmt.Errorf("缺少过滤条件")
	}
	return parseFilterOr(lex, "")
}

func parseFilterOr(lex *lexer, fieldName string) (Filter, error) {
	var filters []Filter
	for {
		f, err := parseFilterAnd(lex, fieldName)
		if err != nil {
			return nil, err
		}
		filters = append(filters, f)
		switch {
		case lex.isQueryPartTrailer():
			if len(filters) == 1 {
				return filters[0], nil
			}
			// 有一项匹配全部时整个 OR 匹配全部（与 VictoriaLogs 的 removeStarFilters 相同）
			if slices.ContainsFunc(filters, isNoop) {
				return &Noop{}, nil
			}
			return &Or{Filters: filters}, nil
		case lex.isKeyword("or"):
			lex.nextToken()
		}
	}
}

func isNoop(f Filter) bool {
	_, ok := f.(*Noop)
	return ok
}

func parseFilterAnd(lex *lexer, fieldName string) (Filter, error) {
	var filters []Filter
	for {
		f, err := parseFilterGeneric(lex, fieldName)
		if err != nil {
			return nil, err
		}
		filters = append(filters, f)
		switch {
		case lex.isKeyword("or") || lex.isQueryPartTrailer():
			filters = slices.DeleteFunc(filters, isNoop)
			switch len(filters) {
			case 0:
				return &Noop{}, nil
			case 1:
				return filters[0], nil
			}
			return &And{Filters: filters}, nil
		case lex.isKeyword("and"):
			lex.nextToken()
		}
	}
}

// unsupportedFilterFuncs 是 VictoriaLogs 有、本模块不支持的过滤函数（后面跟着括号时报错）。
var unsupportedFilterFuncs = []string{
	"contains_all", "contains_any", "json_array_contains_any", "contains_common_case", "eq_field", "equals_common_case",
	"ipv4_range", "ipv6_range", "le_field", "len_range", "lt_field", "pattern_match", "pattern_match_full",
	"pattern_match_prefix", "pattern_match_suffix", "seq", "string_range", "value_type",
}

func parseFilterGeneric(lex *lexer, fieldName string) (Filter, error) {
	if lex.isKeyword("") {
		return nil, fmt.Errorf("%q 之后缺少过滤条件", lex.prevRawToken)
	}

	// 检查与前一个词之间的分隔
	if lex.isKeyword("(") {
		if err := lex.checkPrevAdjacentToken("|", ":", "(", "!", "-", "not", "and", "or"); err != nil {
			return nil, err
		}
	} else {
		if err := lex.checkPrevAdjacentToken("|", ":", "(", "!", "-"); err != nil {
			return nil, err
		}
	}

	switch {
	case lex.isKeyword("{"):
		return parseFilterStreamInternal(lex, fieldName)
	case lex.isKeyword("*"):
		return parseFilterStar(lex, fieldName)
	case lex.isKeyword("("):
		return parseFilterParens(lex, fieldName)
	case lex.isKeyword(">"):
		return parseFilterGT(lex, fieldName)
	case lex.isKeyword("<"):
		return parseFilterLT(lex, fieldName)
	case lex.isKeyword("="):
		return parseFilterEQ(lex, fieldName)
	case lex.isKeyword("!="):
		return parseFilterNEQ(lex, fieldName)
	case lex.isKeyword("~"):
		return parseFilterTilda(lex, fieldName)
	case lex.isKeyword("!~"):
		return parseFilterNotTilda(lex, fieldName)
	case lex.isKeyword("not", "!", "-"):
		return parseFilterNot(lex, fieldName)
	case lex.isKeyword("exact"):
		return parseFilterExact(lex, fieldName)
	case lex.isKeyword("i"):
		return parseAnyCaseFilter(lex, fieldName)
	case lex.isKeyword("in"):
		return parseFilterIn(lex, fieldName)
	case lex.isKeyword("range"):
		return parseFilterRange(lex, fieldName)
	case lex.isKeyword("re"):
		return parseFilterRegexp(lex, fieldName)
	case lex.isKeywordAny(unsupportedFilterFuncs):
		return parseUnsupportedFunc(lex, fieldName)
	case lex.isKeyword("_time"):
		return parseFilterTimeGeneric(lex, fieldName)
	case lex.isKeyword("_stream_id"):
		return nil, fmt.Errorf("暂不支持 _stream_id 过滤，请用 {component=…, host=…}")
	case lex.isKeyword("_stream"):
		return parseFilterStream(lex, fieldName)
	default:
		return parseFilterPhrase(lex, fieldName)
	}
}

// parseUnsupportedFunc：不支持的过滤函数后面跟着括号时报错，否则当作普通词。
func parseUnsupportedFunc(lex *lexer, fieldName string) (Filter, error) {
	state := lex.backupState()
	funcName := strings.ToLower(lex.token)
	lex.nextToken()
	if lex.isKeyword("(") {
		return nil, fmt.Errorf("暂不支持过滤函数 %s(…)", funcName)
	}
	lex.restoreState(state)
	return parseFilterPhrase(lex, fieldName)
}

func parseFilterPhrase(lex *lexer, fieldName string) (Filter, error) {
	var stopTokens []string
	if fieldName == "" {
		stopTokens = []string{":"}
	}
	phrase, err := lex.nextCompoundTokenExt(stopTokens)
	if err != nil {
		return nil, err
	}

	if !lex.isSkippedSpace && lex.isKeyword("*") {
		lex.nextToken()
		if fieldName == "" && lex.isKeyword(":") {
			return nil, fmt.Errorf("暂不支持通配的字段名 %s*", phrase)
		}
		return newPrefix(fieldName, phrase), nil
	}

	if fieldName == "" && lex.isKeyword(":") {
		// 短语是字段名
		lex.nextToken()
		switch phrase {
		case FieldTime:
			return parseFilterTimeInternal(lex)
		case "_stream_id":
			return nil, fmt.Errorf("暂不支持 _stream_id 过滤，请用 {component=…, host=…}")
		case FieldStreamText:
			return parseFilterStreamInternal(lex, FieldStreamText)
		default:
			return parseFilterGeneric(lex, phrase)
		}
	}

	return &Phrase{Field: canonicalField(fieldName), Phrase: phrase}, nil
}

// canonicalField 把空字段名换成 _msg（与 VictoriaLogs 的 getCanonicalColumnName 相同）。
func canonicalField(name string) string {
	if name == "" {
		return FieldMsg
	}
	return name
}

// newPrefix 建前缀过滤；_msg 上的空前缀（单独一个 *）匹配全部。
func newPrefix(fieldName, prefix string) Filter {
	field := canonicalField(fieldName)
	if field == FieldMsg && prefix == "" {
		return &Noop{}
	}
	return &Prefix{Field: field, Prefix: prefix}
}

// MaxQueryBytes 是 LogsQL 文本的最大长度。解析在取执行名额与开始计时之前，复合词的拼接还是平方复杂度，
// 不限长时 1MB 的文本要解析几十秒。
const MaxQueryBytes = 64 << 10

// maxNestingDepth 是括号与 NOT 嵌套的最大层数。Go 的栈溢出会直接让进程退出，不能靠 recover 接住。
const maxNestingDepth = 100

// enterNesting 进入一层嵌套，返回退出时要调用的函数。
func enterNesting(lex *lexer) (func(), error) {
	if lex.depth >= maxNestingDepth {
		return nil, fmt.Errorf("括号或 NOT 嵌套超过 %d 层", maxNestingDepth)
	}
	lex.depth++
	return func() { lex.depth-- }, nil
}

func parseFilterParens(lex *lexer, fieldName string) (Filter, error) {
	leave, err := enterNesting(lex)
	if err != nil {
		return nil, err
	}
	defer leave()
	lex.nextToken()
	f, err := parseFilterOr(lex, fieldName)
	if err != nil {
		return nil, err
	}
	if !lex.isKeyword(")") {
		return nil, fmt.Errorf("缺少 ')'，收到 %q", lex.token)
	}
	lex.nextToken()
	return f, nil
}

func parseFilterNot(lex *lexer, fieldName string) (Filter, error) {
	leave, err := enterNesting(lex)
	if err != nil {
		return nil, err
	}
	defer leave()
	lex.nextToken()
	f, err := parseFilterGeneric(lex, fieldName)
	if err != nil {
		return nil, err
	}
	if fn, ok := f.(*Not); ok {
		return fn.Filter, nil
	}
	return &Not{Filter: f}, nil
}

func parseAnyCaseFilter(lex *lexer, fieldName string) (Filter, error) {
	return parseFuncArgMaybePrefix(lex, fieldName, func(phrase string, isPrefix bool) (Filter, error) {
		field := canonicalField(fieldName)
		if isPrefix {
			return &AnyCasePrefix{Field: field, Prefix: strings.ToLower(phrase)}, nil
		}
		return &AnyCasePhrase{Field: field, Phrase: strings.ToLower(phrase)}, nil
	})
}

func parseFilterExact(lex *lexer, fieldName string) (Filter, error) {
	return parseFuncArgMaybePrefix(lex, fieldName, func(phrase string, isPrefix bool) (Filter, error) {
		field := canonicalField(fieldName)
		if isPrefix {
			return &ExactPrefix{Field: field, Prefix: phrase}, nil
		}
		return &Exact{Field: field, Value: phrase}, nil
	})
}

func parseFuncArgMaybePrefix(lex *lexer, fieldName string, callback func(arg string, isPrefix bool) (Filter, error)) (Filter, error) {
	state := lex.backupState()
	funcName := lex.token
	lex.nextToken()
	if !lex.isKeyword("(") {
		lex.restoreState(state)
		return parseFilterPhrase(lex, fieldName)
	}
	lex.nextToken()

	arg := ""
	isWildcard := lex.isKeyword("*")
	if isWildcard {
		lex.nextToken()
	} else {
		token, err := lex.nextCompoundToken()
		if err != nil {
			return nil, fmt.Errorf("无法读取 %s() 的参数：%w", funcName, err)
		}
		arg = token
		if !lex.isSkippedSpace && lex.isKeyword("*") {
			lex.nextToken()
			isWildcard = true
		}
	}
	if !lex.isKeyword(")") {
		return nil, fmt.Errorf("%s 缺少 ')'，收到 %q", funcName, lex.token)
	}
	lex.nextToken()
	return callback(arg, isWildcard)
}

func parseFilterIn(lex *lexer, fieldName string) (Filter, error) {
	state := lex.backupState()
	lex.nextToken()
	if !lex.isKeyword("(") {
		lex.restoreState(state)
		return parseFilterPhrase(lex, fieldName)
	}
	args, isWildcard, err := parseArgsInParensPossibleWildcard(lex)
	if err != nil {
		return nil, fmt.Errorf("无法解析 in(…)：%w；暂不支持 in(<子查询>)", err)
	}
	if isWildcard {
		return &Noop{}, nil
	}
	return &In{Field: canonicalField(fieldName), Values: args}, nil
}

func parseFilterRegexp(lex *lexer, fieldName string) (Filter, error) {
	return parseFuncArg(lex, fieldName, func(_, arg string) (Filter, error) {
		if err := lex.addRegexp(arg); err != nil {
			return nil, err
		}
		return newRegexp(fieldName, arg)
	})
}

// MaxRegexpBytes 是一条查询里正则合计最长的字节数（单独建的流过滤也按它限单个正则）：正则在取查询名额之前编译，
// 编译出的程序随正则里的重复次数放大，几十个 1KB 的 .{0,1000} 一次解析就占几百 MiB。
const MaxRegexpBytes = 1 << 10

func compileRegexp(expr string) (*regexp.Regexp, error) {
	if len(expr) > MaxRegexpBytes {
		return nil, fmt.Errorf("正则太长（%d 字节），最多 %d 字节", len(expr), MaxRegexpBytes)
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, fmt.Errorf("正则 %q 不合法：%w", expr, err)
	}
	return re, nil
}

func newRegexp(fieldName, expr string) (Filter, error) {
	// 与 VictoriaLogs 相同的简化：空正则与 .* 匹配全部，.+ 匹配非空值
	if expr == "" || expr == ".*" {
		return &Noop{}, nil
	}
	if expr == ".+" {
		return &Prefix{Field: canonicalField(fieldName)}, nil
	}
	re, err := compileRegexp(expr)
	if err != nil {
		return nil, err
	}
	return &Regexp{Field: canonicalField(fieldName), Re: re}, nil
}

func parseFilterStar(lex *lexer, fieldName string) (Filter, error) {
	lex.nextToken()
	if fieldName == "" && lex.isKeyword(":") {
		return nil, fmt.Errorf("暂不支持通配的字段名 *:")
	}
	if lex.isSkippedSpace || lex.isQueryPartTrailer() {
		// * 或 field:*
		return newPrefix(fieldName, ""), nil
	}

	// *子串*
	phrase, err := lex.nextCompoundToken()
	if err != nil {
		return nil, fmt.Errorf("无法读取 *子串* 过滤：%w", err)
	}
	if lex.isSkippedSpace || !lex.isKeyword("*") {
		return nil, fmt.Errorf("*%q* 缺少结尾的 '*'", phrase)
	}
	lex.nextToken()
	if !lex.isSkippedSpace && !lex.isQueryPartTrailer() {
		return nil, fmt.Errorf("*%q* 与 %q 之间缺少空白", phrase, lex.token)
	}
	return &Substring{Field: canonicalField(fieldName), Sub: phrase}, nil
}

func parseFilterTilda(lex *lexer, fieldName string) (Filter, error) {
	op := lex.token
	lex.nextToken()
	if lex.isKeyword("-") {
		return nil, fmt.Errorf("以 %q 开头的正则要加引号", lex.token)
	}
	if lex.isSkippedSpace && fieldName == "" {
		return nil, fmt.Errorf("%q 前面缺少 ':'，要写成 field:~\"正则\"", op)
	}
	arg, err := lex.nextCompoundToken()
	if err != nil {
		return nil, fmt.Errorf("无法读取正则：%w", err)
	}
	if err := lex.addRegexp(arg); err != nil {
		return nil, err
	}
	return newRegexp(fieldName, arg)
}

func parseFilterNotTilda(lex *lexer, fieldName string) (Filter, error) {
	f, err := parseFilterTilda(lex, fieldName)
	if err != nil {
		return nil, err
	}
	return &Not{Filter: f}, nil
}

func parseFilterEQ(lex *lexer, fieldName string) (Filter, error) {
	op := lex.token
	lex.nextToken()
	if lex.isSkippedSpace && fieldName == "" {
		return nil, fmt.Errorf("%q 前面缺少 ':'，要写成 field:=值", op)
	}
	phrase, err := lex.nextCompoundToken()
	if err != nil {
		return nil, fmt.Errorf("无法读取 %q 之后的值：%w", op, err)
	}
	field := canonicalField(fieldName)
	if !lex.isSkippedSpace && lex.isKeyword("*") {
		lex.nextToken()
		return &ExactPrefix{Field: field, Prefix: phrase}, nil
	}
	return &Exact{Field: field, Value: phrase}, nil
}

func parseFilterNEQ(lex *lexer, fieldName string) (Filter, error) {
	f, err := parseFilterEQ(lex, fieldName)
	if err != nil {
		return nil, err
	}
	return &Not{Filter: f}, nil
}

func parseFilterGT(lex *lexer, fieldName string) (Filter, error) {
	lex.nextToken()
	includeMin := false
	op := ">"
	if !lex.isSkippedSpace && lex.isKeyword("=") {
		lex.nextToken()
		includeMin = true
		op = ">="
	}
	if lex.isSkippedSpace && fieldName == "" {
		return nil, fmt.Errorf("%q 前面缺少 ':'，要写成 field:%s数值", op, op)
	}
	minValue, s, err := parseNumber(lex)
	if err != nil {
		return nil, err
	}
	if !includeMin {
		minValue = math.Nextafter(minValue, math.Inf(1))
	}
	return &Range{Field: canonicalField(fieldName), Min: minValue, Max: math.Inf(1), Repr: op + s}, nil
}

func parseFilterLT(lex *lexer, fieldName string) (Filter, error) {
	lex.nextToken()
	includeMax := false
	op := "<"
	if !lex.isSkippedSpace && lex.isKeyword("=") {
		lex.nextToken()
		includeMax = true
		op = "<="
	}
	if lex.isSkippedSpace && fieldName == "" {
		return nil, fmt.Errorf("%q 前面缺少 ':'，要写成 field:%s数值", op, op)
	}
	maxValue, s, err := parseNumber(lex)
	if err != nil {
		return nil, err
	}
	if !includeMax {
		maxValue = math.Nextafter(maxValue, math.Inf(-1))
	}
	return &Range{Field: canonicalField(fieldName), Min: math.Inf(-1), Max: maxValue, Repr: op + s}, nil
}

func parseFilterRange(lex *lexer, fieldName string) (Filter, error) {
	state := lex.backupState()
	lex.nextToken()

	includeMin := false
	switch {
	case lex.isKeyword("("):
	case lex.isKeyword("["):
		includeMin = true
	default:
		lex.restoreState(state)
		return parseFilterPhrase(lex, fieldName)
	}
	lex.nextToken()

	minValue, minStr, err := parseNumber(lex)
	if err != nil {
		return nil, fmt.Errorf("range 的下限：%w", err)
	}
	if !lex.isKeyword(",") {
		return nil, fmt.Errorf("range 里 %q 之后要写 ','，收到 %q", minStr, lex.token)
	}
	lex.nextToken()
	maxValue, maxStr, err := parseNumber(lex)
	if err != nil {
		return nil, fmt.Errorf("range 的上限：%w", err)
	}
	includeMax := false
	switch {
	case lex.isKeyword(")"):
	case lex.isKeyword("]"):
		includeMax = true
	default:
		return nil, fmt.Errorf("range 要以 ')' 或 ']' 结尾，收到 %q", lex.token)
	}
	lex.nextToken()

	repr := "range"
	if includeMin {
		repr += "["
	} else {
		repr += "("
		minValue = math.Nextafter(minValue, math.Inf(1))
	}
	repr += minStr + ", " + maxStr
	if includeMax {
		repr += "]"
	} else {
		repr += ")"
		maxValue = math.Nextafter(maxValue, math.Inf(-1))
	}
	return &Range{Field: canonicalField(fieldName), Min: minValue, Max: maxValue, Repr: repr}, nil
}

// parseNumber 读一个十进制数（可带正负号）；比较与区间只收数值（VictoriaLogs 另外支持时长、字节数与字符串比较）。
func parseNumber(lex *lexer) (float64, string, error) {
	s, err := lex.nextCompoundToken()
	if err != nil {
		return 0, "", fmt.Errorf("无法读取数值：%w", err)
	}
	f, ok := ParseNumber(s)
	if !ok {
		switch strings.ToLower(s) {
		case "inf", "+inf":
			return math.Inf(1), s, nil
		case "-inf":
			return math.Inf(-1), s, nil
		}
		return 0, s, fmt.Errorf("%q 不是数值；字段比较与 range 只支持数值", s)
	}
	return f, s, nil
}

func parseFuncArg(lex *lexer, fieldName string, callback func(funcName, arg string) (Filter, error)) (Filter, error) {
	state := lex.backupState()
	funcName := lex.token
	lex.nextToken()
	if !lex.isKeyword("(") {
		lex.restoreState(state)
		return parseFilterPhrase(lex, fieldName)
	}
	args, err := parseArgsInParens(lex)
	if err != nil {
		return nil, fmt.Errorf("无法解析 %s()：%w", funcName, err)
	}
	if len(args) != 1 {
		return nil, fmt.Errorf("%s() 要一个参数，收到 %d 个", funcName, len(args))
	}
	return callback(funcName, args[0])
}

func parseArgsInParens(lex *lexer) ([]string, error) {
	args, isWildcard, err := parseArgsInParensPossibleWildcard(lex)
	if err == nil && isWildcard {
		return nil, fmt.Errorf("这里不能写 *")
	}
	return args, err
}

func parseArgsInParensPossibleWildcard(lex *lexer) ([]string, bool, error) {
	if !lex.isKeyword("(") {
		return nil, false, fmt.Errorf("缺少 '('")
	}
	lex.nextToken()

	var args []string
	isWildcard := false
	for !lex.isKeyword(")") {
		if lex.isKeyword(",") {
			return nil, false, fmt.Errorf("多余的 ','")
		}
		if lex.isKeyword("(") {
			return nil, false, fmt.Errorf("多余的 '('")
		}
		arg := ""
		if lex.isKeyword("*") {
			lex.nextToken()
			isWildcard = true
			arg = "*"
		} else {
			token, err := lex.nextCompoundToken()
			if err != nil {
				return nil, false, fmt.Errorf("无法读取参数：%w", err)
			}
			arg = token
		}
		args = append(args, arg)
		if lex.isKeyword(")") {
			break
		}
		if !lex.isKeyword(",") {
			return nil, false, fmt.Errorf("%q 之后缺少 ','，收到 %q", arg, lex.token)
		}
		lex.nextToken()
	}
	lex.nextToken()
	if isWildcard {
		return nil, true, nil
	}
	return args, false, nil
}

func parseFilterTimeGeneric(lex *lexer, fieldName string) (Filter, error) {
	if fieldName != "" {
		return parseFilterPhrase(lex, fieldName)
	}
	state := lex.backupState()
	lex.nextToken()
	if !lex.isKeyword(":") {
		lex.restoreState(state)
		return parseFilterPhrase(lex, "")
	}
	lex.nextToken()
	return parseFilterTimeInternal(lex)
}

func parseFilterTimeInternal(lex *lexer) (Filter, error) {
	if lex.isKeyword("day_range", "week_range") {
		return nil, fmt.Errorf("暂不支持 _time:%s", lex.token)
	}
	if lex.isKeyword("offset") {
		return nil, fmt.Errorf("_time 的 offset 前面要有时间范围")
	}
	minNs, maxNs, repr, err := parseFilterTime(lex)
	if err != nil {
		return nil, err
	}
	if lex.isKeyword("offset") {
		lex.nextToken()
		d, s, err := parseDuration(lex)
		if err != nil {
			return nil, fmt.Errorf("_time 的 offset：%w", err)
		}
		minNs, maxNs = subInt64NoOverflow(minNs, d), subInt64NoOverflow(maxNs, d)
		repr += " offset " + s
	}
	start, end := nsRangeToMillis(minNs, maxNs)
	return &Time{Start: start, End: end, Repr: repr}, nil
}

// parseFilterTime 解析 _time 的取值，返回纳秒闭区间 [minNs, maxNs] 与写法。
func parseFilterTime(lex *lexer) (int64, int64, string, error) {
	now := lex.now * nsecsPerMillisecond
	startInclude := false
	switch {
	case lex.isKeyword(">"):
		return parseFilterTimeGt(lex, now)
	case lex.isKeyword("<"):
		return parseFilterTimeLt(lex, now)
	case lex.isKeyword("["):
		lex.nextToken()
		startInclude = true
	case lex.isKeyword("("):
		lex.nextToken()
	default:
		return parseFilterTimeEq(lex, now)
	}

	startTime, startStr, err := parseTime(lex, now)
	if err != nil {
		return 0, 0, "", fmt.Errorf("_time 的开始时间：%w", err)
	}
	if !lex.isKeyword(",") {
		return 0, 0, "", fmt.Errorf("_time 的开始时间之后要写 ','，收到 %q", lex.token)
	}
	lex.nextToken()
	endTime, endStr, err := parseTime(lex, now)
	if err != nil {
		return 0, 0, "", fmt.Errorf("_time 的结束时间：%w", err)
	}
	endInclude := false
	switch {
	case lex.isKeyword("]"):
		endInclude = true
	case lex.isKeyword(")"):
	default:
		return 0, 0, "", fmt.Errorf("_time 的范围要以 ']' 或 ')' 结尾，收到 %q", lex.token)
	}
	lex.nextToken()

	repr := ""
	if startInclude {
		repr += "["
	} else {
		repr += "("
		startTime++
	}
	repr += startStr + ", " + endStr
	if endInclude {
		repr += "]"
		endTime = adjustEndTimestamp(endTime, endStr)
	} else {
		repr += ")"
		endTime--
	}
	return startTime, endTime, repr, nil
}

func parseFilterTimeGt(lex *lexer, now int64) (int64, int64, string, error) {
	lex.nextToken()
	prefix := ">"
	if lex.isKeyword("=") {
		lex.nextToken()
		prefix = ">="
	}
	if isLikelyTimestamp(lex) {
		startTime, s, err := parseTime(lex, now)
		if err != nil {
			return 0, 0, "", fmt.Errorf("_time 的开始时间：%w", err)
		}
		if prefix == ">" {
			startTime++
		}
		return startTime, math.MaxInt64, prefix + s, nil
	}
	d, s, err := parseDuration(lex)
	if err != nil {
		return 0, 0, "", err
	}
	if d < 0 {
		d = -d
	}
	if prefix == ">" {
		d++
	}
	return math.MinInt64, subInt64NoOverflow(now, d), prefix + s, nil
}

func parseFilterTimeLt(lex *lexer, now int64) (int64, int64, string, error) {
	lex.nextToken()
	prefix := "<"
	if lex.isKeyword("=") {
		lex.nextToken()
		prefix = "<="
	}
	if isLikelyTimestamp(lex) {
		endTime, s, err := parseTime(lex, now)
		if err != nil {
			return 0, 0, "", fmt.Errorf("_time 的结束时间：%w", err)
		}
		if prefix == "<" {
			endTime--
		} else {
			endTime = adjustEndTimestamp(endTime, s)
		}
		return math.MinInt64, endTime, prefix + s, nil
	}
	d, s, err := parseDuration(lex)
	if err != nil {
		return 0, 0, "", err
	}
	if d < 0 {
		d = -d
	}
	if prefix == "<" {
		d--
	}
	return subInt64NoOverflow(now, d), subInt64NoOverflow(now, 1), prefix + s, nil
}

func parseFilterTimeEq(lex *lexer, now int64) (int64, int64, string, error) {
	prefix := ""
	if lex.isKeyword("=") {
		lex.nextToken()
		prefix = "="
	}
	if isLikelyTimestamp(lex) {
		// _time:2026-12-04 是整天 [2026-12-04, 2026-12-05)
		t, s, err := parseTime(lex, now)
		if err != nil {
			return 0, 0, "", err
		}
		return t, adjustEndTimestamp(t, s), prefix + s, nil
	}
	// _time:5m 是 [现在 - 5m, 现在)
	d, s, err := parseDuration(lex)
	if err != nil {
		return 0, 0, "", err
	}
	if d < 0 {
		d = -d
	}
	return subInt64NoOverflow(now, d), subInt64NoOverflow(now, 1), prefix + s, nil
}

func isLikelyTimestamp(lex *lexer) bool {
	return lex.isKeyword("now") || startsWithYear(lex.token)
}

func parseTime(lex *lexer, now int64) (int64, string, error) {
	s, err := lex.nextCompoundToken()
	if err != nil {
		return 0, "", err
	}
	t, err := parseTimeAt(s, now)
	if err != nil {
		return 0, "", err
	}
	return t, s, nil
}

func parseDuration(lex *lexer) (int64, string, error) {
	s, err := lex.nextCompoundToken()
	if err != nil {
		return 0, "", err
	}
	d, ok := tryParseDuration(s)
	if !ok {
		return 0, s, fmt.Errorf("无法解析时长 %q，要写成 5m、1h、2d 这样", s)
	}
	return d, s, nil
}

func parseFilterStream(lex *lexer, fieldName string) (Filter, error) {
	if fieldName != "" {
		return parseFilterPhrase(lex, fieldName)
	}
	state := lex.backupState()
	lex.nextToken()
	if !lex.isKeyword(":") {
		lex.restoreState(state)
		return parseFilterPhrase(lex, "")
	}
	lex.nextToken()
	return parseFilterStreamInternal(lex, FieldStreamText)
}

func parseFilterStreamInternal(lex *lexer, fieldName string) (Filter, error) {
	if fieldName != "" && fieldName != FieldStreamText {
		return nil, fmt.Errorf("流过滤 {…} 只能用在 _stream 上，不能用在 %q 上", fieldName)
	}
	return parseStreamFilter(lex)
}

// parsePipes 解析 | 之后的管道列表。
func parsePipes(lex *lexer) ([]Pipe, error) {
	var pipes []Pipe
	for {
		p, err := parsePipe(lex)
		if err != nil {
			return nil, err
		}
		pipes = append(pipes, p)
		switch {
		case lex.isQueryPartTrailer():
			if !lex.isKeyword("|") {
				return pipes, nil
			}
			lex.nextToken()
		default:
			return nil, fmt.Errorf("[%s] 之后有多余的 %q；要用 '|' 分隔管道", p, lex.token)
		}
	}
}

func parsePipe(lex *lexer) (Pipe, error) {
	switch {
	case lex.isKeyword("fields", "keep"):
		return parsePipeFields(lex)
	case lex.isKeyword("sort", "order"):
		return parsePipeSort(lex)
	case lex.isKeyword("limit", "head"):
		return parsePipeLimit(lex)
	case lex.isKeyword("offset", "skip"):
		return parsePipeOffset(lex)
	case lex.isKeyword("filter", "where"):
		lex.nextToken()
		return parsePipeFilter(lex)
	case lex.isKeyword("top"):
		return parsePipeTop(lex)
	case lex.isKeyword("uniq"):
		return parsePipeUniq(lex)
	case lex.isKeyword("stats"):
		lex.nextToken()
		return parsePipeStats(lex)
	case lex.isKeywordAny(pipeNames):
		return nil, fmt.Errorf("暂不支持管道 %s", strings.ToLower(lex.token))
	case isLikelyStatsPipe(lex):
		// 省略 stats 关键字：| count()、| by (x) count()
		return parsePipeStats(lex)
	case isLikelyFilterPipe(lex):
		// 省略 filter 关键字：| level:error
		return parsePipeFilter(lex)
	}
	return nil, fmt.Errorf("不认识的管道 %q；如果是过滤条件，前面要写 filter", lex.token)
}

func isLikelyStatsPipe(lex *lexer) bool {
	return isStatsFuncName(lex.rawToken) || lex.isKeyword("by", "(")
}

func isLikelyFilterPipe(lex *lexer) bool {
	if lex.isQuotedToken() || !isWord(lex.token) || lex.isKeyword("not") {
		return true
	}
	state := lex.backupState()
	defer lex.restoreState(state)
	if _, err := lex.nextCompoundTokenExt([]string{":"}); err != nil {
		return false
	}
	return lex.isKeyword(":")
}

func parsePipeFilter(lex *lexer) (Pipe, error) {
	f, err := parseFilter(lex)
	if err != nil {
		return nil, fmt.Errorf("filter 管道：%w", err)
	}
	return &FilterPipe{Filter: f}, nil
}

func parsePipeFields(lex *lexer) (Pipe, error) {
	lex.nextToken()
	fields, err := parseCommaSeparatedFieldNames(lex)
	if err != nil {
		return nil, fmt.Errorf("fields 管道：%w", err)
	}
	return &FieldsPipe{Fields: fields}, nil
}

func parsePipeSort(lex *lexer) (Pipe, error) {
	lex.nextToken()
	var p SortPipe
	if !lex.isKeyword("by", "(") {
		return nil, fmt.Errorf("sort 要写 by (字段…)")
	}
	if lex.isKeyword("by") {
		lex.nextToken()
	}
	by, err := parseBySortFields(lex)
	if err != nil {
		return nil, fmt.Errorf("sort 的 by：%w", err)
	}
	p.By = by
	switch {
	case lex.isKeyword("desc"):
		lex.nextToken()
		p.Desc = true
	case lex.isKeyword("asc"):
		lex.nextToken()
	}
	for {
		switch {
		case lex.isKeyword("offset"):
			n, err := parseUintAfter(lex, "offset")
			if err != nil {
				return nil, err
			}
			if p.Offset > 0 {
				return nil, fmt.Errorf("sort 里重复写了 offset")
			}
			p.Offset = n
		case lex.isKeyword("limit"):
			n, err := parseUintAfter(lex, "limit")
			if err != nil {
				return nil, err
			}
			if p.Limit > 0 {
				return nil, fmt.Errorf("sort 里重复写了 limit")
			}
			p.Limit = n
		case lex.isKeyword("rank", "partition"):
			return nil, fmt.Errorf("暂不支持 sort 的 %s", strings.ToLower(lex.token))
		default:
			return &p, nil
		}
	}
}

func parseBySortFields(lex *lexer) ([]SortField, error) {
	if !lex.isKeyword("(") {
		return nil, fmt.Errorf("缺少 '('")
	}
	var out []SortField
	for {
		lex.nextToken()
		if lex.isKeyword(")") {
			lex.nextToken()
			if len(out) == 0 {
				return nil, fmt.Errorf("至少要写一个字段")
			}
			return out, nil
		}
		name, err := parseFieldName(lex)
		if err != nil {
			return nil, err
		}
		f := SortField{Field: name}
		switch {
		case lex.isKeyword("desc"):
			lex.nextToken()
			f.Desc = true
		case lex.isKeyword("asc"):
			lex.nextToken()
		}
		out = append(out, f)
		switch {
		case lex.isKeyword(")"):
			lex.nextToken()
			return out, nil
		case lex.isKeyword(","):
		default:
			return nil, fmt.Errorf("多余的 %q；要写 ',' 或 ')'", lex.token)
		}
	}
}

func parsePipeLimit(lex *lexer) (Pipe, error) {
	lex.nextToken()
	n := uint64(10)
	if !lex.isQueryPartTrailer() {
		s, err := lex.nextCompoundToken()
		if err != nil {
			return nil, fmt.Errorf("limit 的行数：%w", err)
		}
		if n, err = parseUint(s); err != nil {
			return nil, fmt.Errorf("limit 的行数：%w", err)
		}
	}
	return &LimitPipe{N: n}, nil
}

func parsePipeOffset(lex *lexer) (Pipe, error) {
	op := lex.token
	lex.nextToken()
	s, err := lex.nextCompoundToken()
	if err != nil {
		return nil, fmt.Errorf("%s 的行数：%w", op, err)
	}
	n, err := parseUint(s)
	if err != nil {
		return nil, fmt.Errorf("%s 的行数：%w", op, err)
	}
	return &OffsetPipe{N: n}, nil
}

func parsePipeTop(lex *lexer) (Pipe, error) {
	lex.nextToken()
	p := &TopPipe{N: TopPipeDefaultLimit, HitsField: "hits"}
	if isNumberPrefix(lex.token) {
		f, s, err := parseNumber(lex)
		if err != nil {
			return nil, fmt.Errorf("top 的个数：%w", err)
		}
		if f < 1 || f != math.Trunc(f) {
			return nil, fmt.Errorf("top %s 的个数要是大于 0 的整数", s)
		}
		p.N = uint64(f)
	}
	needFields := false
	if lex.isKeyword("by") {
		lex.nextToken()
		needFields = true
	}
	var err error
	switch {
	case lex.isKeyword("("):
		p.By, err = parseFieldNamesInParens(lex)
	case !lex.isKeyword("hits", "rank") && !lex.isQueryPartTrailer():
		p.By, err = parseCommaSeparatedFieldNames(lex)
	case needFields:
		err = fmt.Errorf("by 之后缺少字段")
	}
	if err != nil {
		return nil, fmt.Errorf("top 的 by：%w", err)
	}
	if len(p.By) == 0 {
		return nil, fmt.Errorf("top 至少要写一个字段")
	}
	for {
		switch {
		case lex.isKeyword("hits"):
			lex.nextToken()
			if lex.isKeyword("as") {
				lex.nextToken()
			}
			s, err := lex.nextCompoundToken()
			if err != nil {
				return nil, fmt.Errorf("top 的 hits 列名：%w", err)
			}
			p.HitsField = s
		case lex.isKeyword("rank"):
			return nil, fmt.Errorf("暂不支持 top 的 rank")
		default:
			if slices.Contains(p.By, p.HitsField) {
				return nil, fmt.Errorf("top 的次数列名 %q 与分组字段重名，请用 hits as 换一个名字", p.HitsField)
			}
			return p, nil
		}
	}
}

func parsePipeUniq(lex *lexer) (Pipe, error) {
	lex.nextToken()
	p := &UniqPipe{}
	needFields := false
	if lex.isKeyword("by") {
		lex.nextToken()
		needFields = true
	}
	var err error
	switch {
	case lex.isKeyword("("):
		p.By, err = parseFieldNamesInParens(lex)
	case !lex.isKeyword("filter", "with", "hits", "limit") && !lex.isQueryPartTrailer():
		p.By, err = parseCommaSeparatedFieldNames(lex)
	case needFields:
		err = fmt.Errorf("by 之后缺少字段")
	}
	if err != nil {
		return nil, fmt.Errorf("uniq 的 by：%w", err)
	}
	if len(p.By) == 0 {
		return nil, fmt.Errorf("uniq 至少要写一个字段")
	}
	if lex.isKeyword("filter") {
		return nil, fmt.Errorf("暂不支持 uniq 的 filter")
	}
	if lex.isKeyword("with") {
		lex.nextToken()
		if !lex.isKeyword("hits") {
			return nil, fmt.Errorf("with 之后要写 hits")
		}
	}
	if lex.isKeyword("hits") {
		lex.nextToken()
		if slices.Contains(p.By, "hits") {
			return nil, fmt.Errorf("uniq 的分组字段里有 hits，不能再带 with hits")
		}
		p.Hits = true
	}
	if lex.isKeyword("limit") {
		n, err := parseUintAfter(lex, "limit")
		if err != nil {
			return nil, err
		}
		p.Limit = n
	}
	return p, nil
}

// implementedStatsFuncs 是本模块实现的统计函数（设计 6.5）。
var implementedStatsFuncs = []string{"count", "count_uniq", "sum", "avg", "min", "max", "median", "quantile"}

func parsePipeStats(lex *lexer) (Pipe, error) {
	var p StatsPipe
	if lex.isKeyword("by", "(") {
		if lex.isKeyword("by") {
			lex.nextToken()
		}
		by, err := parseByStatsFields(lex)
		if err != nil {
			return nil, fmt.Errorf("stats 的 by：%w", err)
		}
		p.By = by
	}
	for {
		f, err := parseStatsFunc(lex)
		if err != nil {
			return nil, err
		}
		p.Funcs = append(p.Funcs, f)
		if lex.isQueryPartTrailer() {
			break
		}
		if !lex.isKeyword(",") {
			return nil, fmt.Errorf("[%s] 之后有多余的 %q；要写 ',' 或 '|'", f.String(), lex.token)
		}
		lex.nextToken()
	}
	seen := map[string]bool{}
	for _, b := range p.By {
		seen[b.Field] = true
	}
	for _, f := range p.Funcs {
		if seen[f.Result] {
			return nil, fmt.Errorf("stats 的结果列名 %q 与分组字段或别的结果列重名", f.Result)
		}
		seen[f.Result] = true
	}
	return &p, nil
}

func parseByStatsFields(lex *lexer) ([]StatsBy, error) {
	if !lex.isKeyword("(") {
		return nil, fmt.Errorf("缺少 '('")
	}
	var out []StatsBy
	for {
		lex.nextToken()
		if lex.isKeyword(")") {
			lex.nextToken()
			return out, nil
		}
		name, err := lex.nextCompoundTokenExt([]string{":"})
		if err != nil {
			return nil, fmt.Errorf("无法读取字段名：%w", err)
		}
		b := StatsBy{Field: canonicalField(name)}
		if lex.isKeyword(":") {
			lex.nextToken()
			if b.Field != FieldTime {
				return nil, fmt.Errorf("只有 _time 支持分桶（如 _time:5m），%s 不支持", b.Field)
			}
			s, err := lex.nextCompoundToken()
			if err != nil {
				return nil, fmt.Errorf("_time 的桶宽：%w", err)
			}
			d, ok := tryParseDuration(s)
			if !ok || d < nsecsPerMillisecond {
				return nil, fmt.Errorf("_time 的桶宽 %q 要是不小于 1ms 的时长，如 5m、1h", s)
			}
			b.Bucket, b.BucketMs = s, d/nsecsPerMillisecond
			if lex.isKeyword("offset") {
				lex.nextToken()
				s, err := lex.nextCompoundToken()
				if err != nil {
					return nil, fmt.Errorf("_time 分桶的 offset：%w", err)
				}
				d, ok := tryParseDuration(s)
				if !ok {
					return nil, fmt.Errorf("_time 分桶的 offset %q 要是时长，如 8h", s)
				}
				b.Offset, b.OffsMs = s, d/nsecsPerMillisecond
			}
		}
		out = append(out, b)
		switch {
		case lex.isKeyword(")"):
			lex.nextToken()
			return out, nil
		case lex.isKeyword(","):
		default:
			return nil, fmt.Errorf("多余的 %q；要写 ',' 或 ')'", lex.token)
		}
	}
}

func parseStatsFunc(lex *lexer) (StatsFunc, error) {
	name := strings.ToLower(lex.token)
	if lex.isQuotedToken() || !isStatsFuncName(name) {
		return StatsFunc{}, fmt.Errorf("不认识的统计函数 %q", lex.token)
	}
	if !slices.Contains(implementedStatsFuncs, name) {
		return StatsFunc{}, fmt.Errorf("暂不支持统计函数 %s", name)
	}
	lex.nextToken()
	args, err := parseFieldFiltersInParens(lex)
	if err != nil {
		return StatsFunc{}, fmt.Errorf("%s 的参数：%w", name, err)
	}
	f := StatsFunc{Name: name}
	switch name {
	case "quantile":
		if len(args) == 0 {
			return StatsFunc{}, fmt.Errorf("quantile 缺少分位参数，如 quantile(0.9, fetch_ms)")
		}
		phi, err := strconv.ParseFloat(args[0], 64)
		// 写成“不在 [0, 1] 内”而不是“< 0 或 > 1”：NaN 两个比较都为假，会漏过去
		if err != nil || !(phi >= 0 && phi <= 1) {
			return StatsFunc{}, fmt.Errorf("quantile 的分位要是 0 到 1 之间的数，收到 %q", args[0])
		}
		f.Phi, f.PhiStr = phi, args[0]
		args = args[1:]
	case "median":
		f.Phi, f.PhiStr = 0.5, "0.5"
	}
	if slices.Contains(args, "*") {
		args = nil
	}
	for _, a := range args {
		if strings.HasSuffix(a, "*") {
			return StatsFunc{}, fmt.Errorf("暂不支持统计函数里的通配字段 %s", a)
		}
	}
	if len(args) == 0 && name != "count" {
		return StatsFunc{}, fmt.Errorf("%s 要写出字段名，如 %s(fetch_ms)", name, name)
	}
	f.Fields = args
	if name == "count_uniq" && lex.isKeyword("limit") {
		if f.Limit, err = parseUintAfter(lex, "limit"); err != nil {
			return StatsFunc{}, err
		}
	}
	if lex.isKeyword("if", "switch") {
		return StatsFunc{}, fmt.Errorf("暂不支持统计函数的 %s", strings.ToLower(lex.token))
	}
	f.Result = f.funcString()
	if !lex.isKeyword(",") && !lex.isQueryPartTrailer() {
		if lex.isKeyword("as") {
			lex.nextToken()
		}
		if f.Result, err = parseFieldName(lex); err != nil {
			return StatsFunc{}, fmt.Errorf("%s 的结果列名：%w", name, err)
		}
	}
	return f, nil
}

func parseUintAfter(lex *lexer, keyword string) (uint64, error) {
	lex.nextToken()
	s, err := lex.nextCompoundToken()
	if err != nil {
		return 0, fmt.Errorf("%s 之后的数：%w", keyword, err)
	}
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s 之后要写非负整数，收到 %q", keyword, s)
	}
	return n, nil
}

// parseUint 解析非负整数（limit、offset 的行数）。
func parseUint(s string) (uint64, error) {
	n, err := strconv.ParseUint(s, 0, 64)
	if err != nil {
		return 0, fmt.Errorf("%q 不是非负整数", s)
	}
	return n, nil
}

func parseFieldNamesInParens(lex *lexer) ([]string, error) {
	names, err := parseFieldFiltersInParens(lex)
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		if strings.HasSuffix(n, "*") {
			return nil, fmt.Errorf("暂不支持通配的字段名 %s", n)
		}
	}
	return names, nil
}

func parseFieldFiltersInParens(lex *lexer) ([]string, error) {
	if !lex.isKeyword("(") {
		return nil, fmt.Errorf("缺少 '('")
	}
	var fields []string
	for {
		lex.nextToken()
		if lex.isKeyword(")") {
			lex.nextToken()
			return fields, nil
		}
		if lex.isKeyword(",") {
			return nil, fmt.Errorf("多余的 ','")
		}
		field, err := parseFieldFilter(lex)
		if err != nil {
			return nil, err
		}
		fields = append(fields, field)
		switch {
		case lex.isKeyword(")"):
			lex.nextToken()
			return fields, nil
		case lex.isKeyword(","):
		default:
			return nil, fmt.Errorf("多余的 %q；要写 ',' 或 ')'", lex.token)
		}
	}
}

func parseCommaSeparatedFieldNames(lex *lexer) ([]string, error) {
	var fields []string
	for {
		field, err := parseFieldFilter(lex)
		if err != nil {
			return nil, fmt.Errorf("无法读取字段名：%w", err)
		}
		if strings.HasSuffix(field, "*") {
			return nil, fmt.Errorf("暂不支持通配的字段名 %s", field)
		}
		fields = append(fields, field)
		if !lex.isKeyword(",") {
			return fields, nil
		}
		lex.nextToken()
	}
}

func parseFieldName(lex *lexer) (string, error) {
	name, err := lex.nextCompoundToken()
	if err != nil {
		return "", err
	}
	return canonicalField(name), nil
}

// parseFieldFilter 读一个字段名，或 *、foo* 这样的通配（由调用方决定是否支持）。
func parseFieldFilter(lex *lexer) (string, error) {
	if lex.isKeyword("*") {
		lex.nextToken()
		return "*", nil
	}
	name, err := lex.nextCompoundToken()
	if err != nil {
		return "", err
	}
	name = canonicalField(name)
	if !lex.isSkippedSpace && lex.isKeyword("*") {
		lex.nextToken()
		name += "*"
	}
	return name, nil
}
