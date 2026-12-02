package usstock

import (
	"context"
	"fmt"
	"testing"

	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

type fakeMetadata struct {
	pages    [][]string
	requests []*storagepb.ListTagMembersReq
	code     storagepb.ErrorCode
}

func (f *fakeMetadata) Invoke(_ context.Context, service, method string, request, response any) error {
	if service != metadataSvc || method != "ListTagMembers" {
		return fmt.Errorf("unexpected %s/%s", service, method)
	}
	req := request.(*storagepb.ListTagMembersReq)
	f.requests = append(f.requests, proto.Clone(req).(*storagepb.ListTagMembersReq))
	rsp := response.(*storagepb.ListTagMembersRsp)
	rsp.RetInfo = &storagepb.RetInfo{Code: f.code, Msg: "失败"}
	index := int(req.GetPage().GetPage()) - 1
	for _, id := range f.pages[index] {
		rsp.Members = append(rsp.Members, &storagepb.TagMember{Subject: &storagepb.Subject{SubjectId: id}})
	}
	rsp.PageResult = &storagepb.PageResult{HasMore: index+1 < len(f.pages)}
	return nil
}

// 按页读完 stockus/us_spx 的启用成员，标的 ID 原样返回。
func TestStorageMembersReadsActiveTagMembers(t *testing.T) {
	first := make([]string, memberPageSize)
	for i := range first {
		first[i] = fmt.Sprintf("C%04d.XNYS", i)
	}
	fake := &fakeMetadata{pages: [][]string{first, {"GM.XNYS"}}}
	ids, err := StorageMembers(fake)(context.Background())
	require.NoError(t, err)
	require.Len(t, ids, memberPageSize+1)
	require.Equal(t, "GM.XNYS", ids[memberPageSize])
	require.Len(t, fake.requests, 2)
	for i, req := range fake.requests {
		require.Equal(t, "stockus", req.GetSpaceId())
		require.Equal(t, "us_spx", req.GetTagId())
		require.Equal(t, "active", req.GetStatus())
		require.EqualValues(t, i+1, req.GetPage().GetPage())
	}

	failed := &fakeMetadata{pages: [][]string{{}}, code: storagepb.ErrorCode_INNER_ERR}
	_, err = StorageMembers(failed)(context.Background())
	require.ErrorContains(t, err, "读美股标签成员 stockus/us_spx")
}
