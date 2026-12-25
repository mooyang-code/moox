package stockfeed

import (
	"context"
	"errors"
	"fmt"
	"testing"

	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/modules/trade/internal/domain/shared"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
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

// 按页读完指定空间、标签的启用成员，标的 ID 原样返回。
func TestTagMembersReadsActiveMembersPageByPage(t *testing.T) {
	first := make([]string, memberPageSize)
	for i := range first {
		first[i] = fmt.Sprintf("%06d.XSHE", i)
	}
	fake := &fakeMetadata{pages: [][]string{first, {"600519.XSHG"}}}
	ids, err := TagMembers(fake, "stockcn", "cn_a_share")(context.Background())
	require.NoError(t, err)
	require.Len(t, ids, memberPageSize+1)
	require.Equal(t, "600519.XSHG", ids[memberPageSize])
	require.Len(t, fake.requests, 2)
	for i, req := range fake.requests {
		require.Equal(t, "stockcn", req.GetSpaceId())
		require.Equal(t, "cn_a_share", req.GetTagId())
		require.Equal(t, "active", req.GetStatus())
		require.EqualValues(t, i+1, req.GetPage().GetPage())
		require.EqualValues(t, memberPageSize, req.GetPage().GetSize())
	}
}

// 读取失败、Storage 报错、标签没有启用成员都报错，错误里带空间和标签：刷新失败，沿用已有列表。
func TestTagMembersFailsWithoutMembers(t *testing.T) {
	failed := &fakeMetadata{pages: [][]string{{}}, code: storagepb.ErrorCode_INNER_ERR}
	_, err := TagMembers(failed, "stockus", "us_spx")(context.Background())
	require.ErrorContains(t, err, "读标签成员 stockus/us_spx")

	empty := &fakeMetadata{pages: [][]string{{}}}
	_, err = TagMembers(empty, "stockhk", "hk_hsi")(context.Background())
	require.ErrorContains(t, err, "标签 stockhk/hk_hsi 没有启用成员")
}

// 网关或标的范围来源为空（测试、只注册不联网的装配）时报错，不在调用时空指针崩溃。
func TestMemberReadersRejectMissingSource(t *testing.T) {
	_, err := TagMembers(nil, "stockcn", "cn_a_share")(context.Background())
	require.ErrorContains(t, err, "读标签成员 stockcn/cn_a_share：网关客户端未配置")
	_, err = MemberInstruments(context.Background(), nil, nil, func(string) (exchange.Instrument, error) { return exchange.Instrument{}, nil })
	require.ErrorContains(t, err, "标的范围来源未配置")
}

// 成员按 build 换成标的、重复的只取一次；再并上库里已有、不在成员里的标的（沿用库里的规则），成员里的用新规则。
func TestMemberInstrumentsMergesSeeded(t *testing.T) {
	build := func(id string) (exchange.Instrument, error) {
		return exchange.Instrument{InstrumentID: id, Status: "TRADING", PriceTick: shared.MustDecimal("0.01")}, nil
	}
	members := func(context.Context) ([]string, error) { return []string{"A", "B", "A"}, nil }
	old := exchange.Instrument{InstrumentID: "OLD", Status: "TRADING", PriceTick: shared.MustDecimal("0.001")}
	seed := func(context.Context) ([]exchange.Instrument, error) {
		return []exchange.Instrument{{InstrumentID: "B", PriceTick: shared.MustDecimal("0.001")}, old}, nil
	}
	instruments, err := MemberInstruments(context.Background(), members, seed, build)
	require.NoError(t, err)
	require.Len(t, instruments, 3)
	require.Equal(t, []string{"A", "B", "OLD"}, []string{instruments[0].InstrumentID, instruments[1].InstrumentID, instruments[2].InstrumentID})
	require.Equal(t, "0.01", instruments[1].PriceTick.String(), "成员里的用新规则")
	require.Equal(t, old, instruments[2], "不在成员里的沿用库里的规则")

	// 某个成员定不了规则：跳过它，库里有旧记录的沿用旧记录。
	instruments, err = MemberInstruments(context.Background(), members, seed, func(id string) (exchange.Instrument, error) {
		if id == "B" {
			return exchange.Instrument{}, errors.New("成员 B 不合法")
		}
		return build(id)
	})
	require.NoError(t, err)
	require.Len(t, instruments, 3)
	require.Equal(t, "B", instruments[1].InstrumentID)
	require.Equal(t, "0.001", instruments[1].PriceTick.String(), "沿用库里的规则")

	// 成员读不到、全部成员都定不了规则、读库失败：整次失败。
	_, err = MemberInstruments(context.Background(), func(context.Context) ([]string, error) { return nil, errors.New("超时") }, seed, build)
	require.ErrorContains(t, err, "超时")
	_, err = MemberInstruments(context.Background(), members, seed, func(id string) (exchange.Instrument, error) {
		return exchange.Instrument{}, fmt.Errorf("成员 %s 不合法", id)
	})
	require.ErrorContains(t, err, "成员 A 不合法")
	_, err = MemberInstruments(context.Background(), members, func(context.Context) ([]exchange.Instrument, error) { return nil, errors.New("读库失败") }, build)
	require.ErrorContains(t, err, "读库失败")
}
