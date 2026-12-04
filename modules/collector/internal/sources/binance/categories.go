package binance

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// 币安网页端的公开产品列表：每个交易对带基础币（b）和产品标签（tags，如 bStocks、stablecoin）。
// 官方 REST 接口（exchangeInfo）不带分类；钱包配置接口带名称但要签名。这个接口一次返回全部现货产品，约 0.7 MB。
const (
	productDomain = "www.binance.com"
	productPath   = "/bapi/asset/v2/public/asset-service/product/get-products"
)

// JSONGetter 是不带额外请求头的 JSON GET（httpclient.HTTPClient 实现它）。
type JSONGetter interface {
	Get(ctx context.Context, domain, path string, query url.Values, result interface{}) error
}

// ProductCategories 读币安产品列表里的分类，供标签同步按 sync.exclude_categories 剔除股票代币、稳定币等。
type ProductCategories struct {
	Client JSONGetter
}

type productList struct {
	Code    string `json:"code"`
	Success bool   `json:"success"`
	Data    []struct {
		Base string   `json:"b"`
		Tags []string `json:"tags"`
	} `json:"data"`
}

// BaseCategories 返回基础币（大写）→ 分类（小写、去重）：同一基础币在各计价币下的标签取并集，没有标签的基础币不出现。
// 接口返回失败或产品列表为空时报错，调用方据此让本轮同步失败、成员不变。
func (p *ProductCategories) BaseCategories(ctx context.Context) (map[string][]string, error) {
	if p == nil || p.Client == nil {
		return nil, errors.New("币安产品分类没有配置 HTTP 客户端")
	}
	var list productList
	if err := p.Client.Get(ctx, productDomain, productPath, url.Values{"includeEtf": {"true"}}, &list); err != nil {
		return nil, fmt.Errorf("读取币安产品列表: %w", err)
	}
	if !list.Success || len(list.Data) == 0 {
		return nil, fmt.Errorf("币安产品列表异常：code=%q success=%v 条数=%d", list.Code, list.Success, len(list.Data))
	}
	out := make(map[string][]string)
	for _, item := range list.Data {
		base := strings.ToUpper(strings.TrimSpace(item.Base))
		if base == "" {
			continue
		}
		for _, tag := range item.Tags {
			tag = strings.ToLower(strings.TrimSpace(tag))
			if tag != "" && !slices.Contains(out[base], tag) {
				out[base] = append(out[base], tag)
			}
		}
	}
	return out, nil
}
