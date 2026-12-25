package stockfeed

import (
	"context"
	"errors"
	"fmt"

	storagepb "github.com/mooyang-code/moox/modules/storage/proto/storagegen"
	"github.com/mooyang-code/moox/modules/trade/internal/exchange"
	"github.com/mooyang-code/moox/packages/gatewayclient"
	"trpc.group/trpc-go/trpc-go/log"
)

const (
	memberPageSize = 1000
	metadataSvc    = "trpc.moox.storage.Metadata"
)

// MemberSource 读场所的标的范围：标的 ID（600519.XSHG、00700.XHKG、BRK.B.XNYS），交易所以采集给的为准。
type MemberSource func(context.Context) ([]string, error)

// TagMembers 返回经网关读 Storage 标签成员的 MemberSource：空间 spaceID 里标签 tagID 的启用成员，按页读完。
// 三个股票场所的标的范围都取自采集维护的标签（A 股 cn_a_share、港股 hk_hsi、美股 us_spx），策略目标里的标的也来自采集标签，
// 两边是同一份名单。标签没有启用成员时报错：刷新失败、沿用已有列表、稍后重试，不把空名单当成范围。
// 网关为空（测试、只注册不联网的装配）时读成员报错，不在调用时空指针崩溃。
func TagMembers(gateway gatewayclient.Invoker, spaceID, tagID string) MemberSource {
	return func(ctx context.Context) ([]string, error) {
		if gateway == nil {
			return nil, fmt.Errorf("读标签成员 %s/%s：网关客户端未配置", spaceID, tagID)
		}
		var ids []string
		for page := uint32(1); ; page++ {
			request := &storagepb.ListTagMembersReq{SpaceId: spaceID, TagId: tagID, Status: "active", Page: &storagepb.Page{Page: page, Size: memberPageSize}}
			response := &storagepb.ListTagMembersRsp{}
			if err := gateway.Invoke(ctx, metadataSvc, "ListTagMembers", request, response); err != nil {
				return nil, fmt.Errorf("读标签成员 %s/%s：%w", spaceID, tagID, err)
			}
			if code := response.GetRetInfo().GetCode(); code != storagepb.ErrorCode_SUCCESS {
				return nil, fmt.Errorf("读标签成员 %s/%s：%s（%s）", spaceID, tagID, response.GetRetInfo().GetMsg(), code)
			}
			for _, member := range response.GetMembers() {
				ids = append(ids, member.GetSubject().GetSubjectId())
			}
			if len(response.GetMembers()) < memberPageSize || !response.GetPageResult().GetHasMore() {
				break
			}
		}
		if len(ids) == 0 {
			return nil, fmt.Errorf("标签 %s/%s 没有启用成员", spaceID, tagID)
		}
		return ids, nil
	}
}

// MemberInstruments 生成按标的 ID 就能定交易规则的标的表（A 股、美股）：成员逐个由 build 换成标的（重复的只取一次），
// 定不了规则的跳过，全部定不了才报错；再并上库里已有、不在成员里的标的——被调出范围、停用、退市或换了交易所的旧标的可能还有持仓，不能从表里消失，沿用库里的规则。
func MemberInstruments(ctx context.Context, members MemberSource, seed Seed, build func(instrumentID string) (exchange.Instrument, error)) ([]exchange.Instrument, error) {
	if members == nil {
		return nil, errors.New("标的范围来源未配置")
	}
	ids, err := members(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]struct{}, len(ids))
	instruments := make([]exchange.Instrument, 0, len(ids))
	var skipped []string
	var lastErr error
	for _, id := range ids {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		instrument, err := build(id)
		if err != nil {
			// 一个成员定不了规则不能让整张表作废：跳过它，库里有旧记录的在下面沿用。
			skipped, lastErr = append(skipped, id), err
			delete(seen, id)
			continue
		}
		instruments = append(instruments, instrument)
	}
	if len(skipped) > 0 {
		if len(instruments) == 0 {
			return nil, lastErr
		}
		log.WarnContextf(ctx, "标签成员定不了交易规则，不收录：%v（最后一个的原因：%v）", skipped, lastErr)
	}
	if seed == nil {
		return instruments, nil
	}
	seeded, err := seed(ctx)
	if err != nil {
		return nil, err
	}
	for _, instrument := range seeded {
		if _, dup := seen[instrument.InstrumentID]; !dup {
			seen[instrument.InstrumentID] = struct{}{}
			instruments = append(instruments, instrument)
		}
	}
	return instruments, nil
}
