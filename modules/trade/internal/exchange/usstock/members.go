package usstock

import (
	"context"
	"fmt"

	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/packages/gatewayclient"
)

// 标的范围取自采集维护的美股标签：空间 stockus 的 us_spx（标普 500），与默认美股策略实例用的是同一个标签。
const (
	memberSpaceID  = "stockus"
	memberTagID    = "us_spx"
	memberPageSize = 1000
	metadataSvc    = "trpc.moox.storage.Metadata"
)

// StorageMembers 返回经网关读 Storage 标签成员的 MemberSource：只取启用成员，按页读完。
func StorageMembers(gateway gatewayclient.Invoker) MemberSource {
	return func(ctx context.Context) ([]string, error) {
		var ids []string
		for page := uint32(1); ; page++ {
			request := &storagepb.ListTagMembersReq{SpaceId: memberSpaceID, TagId: memberTagID, Status: "active", Page: &storagepb.Page{Page: page, Size: memberPageSize}}
			response := &storagepb.ListTagMembersRsp{}
			if err := gateway.Invoke(ctx, metadataSvc, "ListTagMembers", request, response); err != nil {
				return nil, fmt.Errorf("读美股标签成员 %s/%s：%w", memberSpaceID, memberTagID, err)
			}
			if code := response.GetRetInfo().GetCode(); code != storagepb.ErrorCode_SUCCESS {
				return nil, fmt.Errorf("读美股标签成员 %s/%s：%s（%s）", memberSpaceID, memberTagID, response.GetRetInfo().GetMsg(), code)
			}
			for _, member := range response.GetMembers() {
				ids = append(ids, member.GetSubject().GetSubjectId())
			}
			if len(response.GetMembers()) < memberPageSize || !response.GetPageResult().GetHasMore() {
				return ids, nil
			}
		}
	}
}
