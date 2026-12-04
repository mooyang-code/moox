package binance

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"reflect"
	"testing"
)

type fakeJSONGetter struct {
	body   string
	err    error
	domain string
	path   string
}

func (f *fakeJSONGetter) Get(_ context.Context, domain, path string, _ url.Values, result interface{}) error {
	f.domain, f.path = domain, path
	if f.err != nil {
		return f.err
	}
	return json.Unmarshal([]byte(f.body), result)
}

// 同一基础币在各计价币下的标签取并集，基础币转大写、标签转小写去重；没有标签的基础币不出现。
func TestProductCategoriesByBase(t *testing.T) {
	getter := &fakeJSONGetter{body: `{"code":"000000","success":true,"data":[
		{"b":"AAPLB","q":"USDT","tags":["bStocks"]},
		{"b":"usdc","q":"USDT","tags":["stablecoin"]},
		{"b":"USDC","q":"FDUSD","tags":["Stablecoin","defi"]},
		{"b":"BTC","q":"USDT","tags":[]}]}`}
	got, err := (&ProductCategories{Client: getter}).BaseCategories(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{"AAPLB": {"bstocks"}, "USDC": {"stablecoin", "defi"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("分类 = %v", got)
	}
	if getter.domain != productDomain || getter.path != productPath {
		t.Fatalf("请求地址 = %s%s", getter.domain, getter.path)
	}
}

// 接口失败、返回不成功或列表为空都报错，调用方据此让同步失败、成员不变。
func TestProductCategoriesRejectsBadResponses(t *testing.T) {
	for name, getter := range map[string]*fakeJSONGetter{
		"请求失败":  {err: errors.New("EOF")},
		"返回不成功": {body: `{"code":"100001","success":false,"data":[{"b":"X","tags":["bStocks"]}]}`},
		"列表为空":  {body: `{"code":"000000","success":true,"data":[]}`},
	} {
		if _, err := (&ProductCategories{Client: getter}).BaseCategories(context.Background()); err == nil {
			t.Fatalf("%s：应当报错", name)
		}
	}
	if _, err := (&ProductCategories{}).BaseCategories(context.Background()); err == nil {
		t.Fatal("没有客户端应当报错")
	}
}
