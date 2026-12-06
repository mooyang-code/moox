package console

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/mooyang-code/moox/packages/servicecatalog"
)

// methodSpacePolicy 从服务目录读取控制台请求 (serviceID, method) 的三档空间策略：
// global（纯全局）、space_optional（空间可选）、space_required（空间必需，目录省略时的默认值）。
func methodSpacePolicy(catalog servicecatalog.Catalog, serviceID, method string) string {
	return catalog.ConsoleSpacePolicy(serviceID, method)
}

// bodySpaceIDs 收集请求体（含嵌套对象）里出现的 space_id。
func bodySpaceIDs(body []byte) ([]string, error) {
	if len(strings.TrimSpace(string(body))) == 0 {
		return nil, nil
	}
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		return nil, fmt.Errorf("invalid space-scoped request body: %w", err)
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

// effectiveSpaceID 返回请求授权所针对的空间：请求头优先；没有请求头时取请求体里
// 唯一的 space_id。请求体里出现与授权空间不一致的 space_id 一律拒绝。
func effectiveSpaceID(header string, body []byte) (string, error) {
	header = strings.TrimSpace(header)
	ids, err := bodySpaceIDs(body)
	if err != nil {
		return "", err
	}
	space := header
	for _, id := range ids {
		if space == "" {
			space = id
		}
		if id != space {
			return "", fmt.Errorf("space_id %q does not match authorized space %q", id, space)
		}
	}
	return space, nil
}

// requestBodySpace 是空间内 Storage 方法实际作用的空间：请求体必须声明 space_id，声明的空间要唯一、且与请求头一致。
// 请求体没有声明空间时拒绝（400），不拿请求头的空间代劳：Storage 会把空 space_id 当作全部空间。
func requestBodySpace(header string, body []byte) (string, error) {
	ids, err := bodySpaceIDs(body)
	if err != nil {
		return "", err
	}
	header = strings.TrimSpace(header)
	if len(ids) == 0 {
		return "", errors.New("space_id is required in the request body")
	}
	for _, id := range ids {
		if id != ids[0] || header != "" && id != header {
			return "", fmt.Errorf("space_id %q does not match authorized space %q", id, header)
		}
	}
	return ids[0], nil
}
