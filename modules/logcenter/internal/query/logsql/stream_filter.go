// 移植自 VictoriaLogs v1.55.0 `lib/logstorage/stream_filter.go`（parseStreamFilter、parseAndStreamFilter、parseStreamTagFilter），
// Copyright 2019-2026 VictoriaMetrics, Inc.，Apache-2.0（许可证见 modules/logcenter/third_party/victorialogs/LICENSE），有修改：
// 解析结果直接是本模块的 Stream 节点；in、not_in 保留为取值列表（VictoriaLogs 转成转义后的正则，结果相同），
// 正则用 Go regexp 整串匹配（VictoriaLogs 用 Prometheus 风格的锚定正则）；流名的解析与匹配不要（本模块的流只有组件@主机）；报错改为中文。

package logsql

import (
	"fmt"
	"strings"
)

func parseStreamFilter(lex *lexer) (*Stream, error) {
	if !lex.isKeyword("{") {
		return nil, fmt.Errorf("流过滤要以 '{' 开头，收到 %q", lex.token)
	}
	lex.nextToken()
	var groups [][]TagFilter
	for {
		group, err := parseAndStreamFilter(lex)
		if err != nil {
			return nil, err
		}
		groups = append(groups, group)
		switch {
		case lex.isKeyword("}"):
			lex.nextToken()
			return &Stream{Or: groups}, nil
		case lex.isKeyword("or"):
			lex.nextToken()
			if lex.isKeyword("}") {
				return nil, fmt.Errorf("流过滤里 'or' 之后不能直接是 '}'")
			}
		default:
			return nil, fmt.Errorf("流过滤里多余的 %q；要写 '}' 或 'or'", lex.token)
		}
	}
}

func parseAndStreamFilter(lex *lexer) ([]TagFilter, error) {
	var filters []TagFilter
	for {
		if lex.isKeyword("}") {
			return filters, nil
		}
		f, err := parseStreamTagFilter(lex)
		if err != nil {
			return nil, err
		}
		filters = append(filters, f)
		switch {
		case lex.isKeyword("or", "}"):
			return filters, nil
		case lex.isKeyword(","):
			lex.nextToken()
		default:
			return nil, fmt.Errorf("流过滤里 %s 之后多余的 %q；要写 'or'、'}' 或 ','", f.String(), lex.token)
		}
	}
}

func parseStreamTagFilter(lex *lexer) (TagFilter, error) {
	tagName, err := lex.nextCompoundToken()
	if err != nil {
		return TagFilter{}, fmt.Errorf("无法读取流过滤里的字段名：%w", err)
	}
	if !lex.isKeyword("=", "!=", "=~", "!~", "in", "not_in") {
		return TagFilter{}, fmt.Errorf("流过滤里 %q 之后的 %q 不支持；只支持 =、!=、=~、!~、in、not_in", tagName, lex.token)
	}
	// 关键字不分大小写（isKeyword 也是），后面按小写比较
	op := strings.ToLower(lex.token)
	lex.nextToken()

	var values []string
	if op == "in" || op == "not_in" {
		args, isWildcard, err := parseArgsInParensPossibleWildcard(lex)
		if err != nil {
			return TagFilter{}, fmt.Errorf("流过滤里 %s(…) 的取值：%w", op, err)
		}
		if isWildcard {
			// in (*) 匹配任何值，not_in (*) 不匹配任何值（与 VictoriaLogs 的 =~".*"、!~".*" 相同）
			op = map[string]string{"in": "=~", "not_in": "!~"}[op]
			values = []string{".*"}
		} else {
			values = args
		}
	} else {
		v, err := lex.nextCompoundToken()
		if err != nil {
			return TagFilter{}, fmt.Errorf("无法读取流过滤里 %q 的取值：%w", tagName, err)
		}
		values = []string{v}
	}
	if op == "=~" || op == "!~" {
		if err := lex.addRegexp(values[0]); err != nil {
			return TagFilter{}, err
		}
	}
	t, err := NewTagFilter(tagName, op, values)
	if err != nil {
		return TagFilter{}, fmt.Errorf("流过滤里 %q 的正则 %q 不合法：%w", tagName, values[0], err)
	}
	return t, nil
}
