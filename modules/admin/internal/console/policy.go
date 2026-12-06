package console

import (
	"fmt"
	"strings"

	"github.com/mooyang-code/moox/packages/servicecatalog"
	"github.com/mooyang-code/moox/packages/spacecontext"
)

// methodSpacePolicy 从服务目录读取控制台请求 (serviceID, method) 的三档空间策略：
// global（纯全局）、space_optional（空间可选）、space_required（空间必需，目录省略时的默认值）。
func methodSpacePolicy(catalog servicecatalog.Catalog, serviceID, method string) string {
	return catalog.ConsoleSpacePolicy(serviceID, method)
}

// effectiveSpaceID 返回请求授权所针对的空间：请求头优先；没有请求头时取请求体里
// 唯一的 space_id。请求体里出现与授权空间不一致的 space_id 一律拒绝。
func effectiveSpaceID(header string, body []byte) (string, error) {
	header = strings.TrimSpace(header)
	ids, err := spacecontext.BodySpaceIDs(body)
	if err != nil {
		return "", err
	}
	space := header
	for _, id := range ids {
		if space == "" {
			space = id
		}
		if id != space {
			return "", fmt.Errorf("请求体里的 space_id %q 与授权的空间 %q 不一致", id, space)
		}
	}
	return space, nil
}
