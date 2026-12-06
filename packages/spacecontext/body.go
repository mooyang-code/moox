package spacecontext

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// BodySpaceIDs 收集 JSON 请求体（含嵌套对象）里出现的 space_id（也认 spaceId），空串不算。
func BodySpaceIDs(body []byte) ([]string, error) {
	if len(strings.TrimSpace(string(body))) == 0 {
		return nil, nil
	}
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		return nil, fmt.Errorf("分空间请求的请求体不是合法 JSON：%w", err)
	}
	var ids []string
	var walk func(any)
	walk = func(item any) {
		switch node := item.(type) {
		case map[string]any:
			for key, child := range node {
				if strings.EqualFold(key, "space_id") || strings.EqualFold(key, "spaceId") {
					if text, ok := child.(string); ok && strings.TrimSpace(text) != "" {
						ids = append(ids, strings.TrimSpace(text))
					}
				}
				walk(child)
			}
		case []any:
			for _, child := range node {
				walk(child)
			}
		}
	}
	walk(value)
	return ids, nil
}

// RequestBodySpace 是空间内 Storage 方法实际作用的空间：Storage 只认请求体的 space_id，空串当作全部空间、不读请求头，
// 所以请求体必须声明 space_id，声明的空间要唯一、且与 header（请求头或命令行给的空间，可为空）一致。
// 管理台转发 Storage 与 moox-cli gateway call 直调 Storage 共用这条校验。
func RequestBodySpace(header string, body []byte) (string, error) {
	ids, err := BodySpaceIDs(body)
	if err != nil {
		return "", err
	}
	header = strings.TrimSpace(header)
	if len(ids) == 0 {
		return "", errors.New("请求体缺少 space_id：Storage 只认请求体里的空间，不写会作用于全部空间")
	}
	for _, id := range ids {
		if id != ids[0] || header != "" && id != header {
			return "", fmt.Errorf("请求体里的 space_id %q 与指定的空间 %q 不一致", id, header)
		}
	}
	return ids[0], nil
}
