package rpc

import (
	"context"
	"encoding/json"
	"testing"

	pb "github.com/mooyang-code/moox/modules/admin/proto/admingen"
	"github.com/stretchr/testify/require"
)

// 只读接口不回显 OKX passphrase 等敏感项；保存时回传占位表示保持原值。
func TestExtraConfigRedactionAndMerge(t *testing.T) {
	stored := `{"passphrase":"p-1","region":"ap-guangzhou","api_token":"t-1"}`
	redacted := redactExtraConfig(stored)
	var object map[string]string
	require.NoError(t, json.Unmarshal([]byte(redacted), &object))
	require.Equal(t, map[string]string{"passphrase": "******", "region": "ap-guangzhou", "api_token": "******"}, object)
	require.NotContains(t, redacted, "p-1")
	require.Equal(t, maskedExtraValue, redactExtraConfig(`not json`), "无法解析时整体隐藏")
	require.Equal(t, "", redactExtraConfig(""))

	merged, err := mergeExtraConfig(stored, redacted)
	require.NoError(t, err)
	var kept map[string]string
	require.NoError(t, json.Unmarshal([]byte(merged), &kept))
	require.Equal(t, "p-1", kept["passphrase"])
	require.Equal(t, "t-1", kept["api_token"])

	changed, err := mergeExtraConfig(stored, `{"passphrase":"new","region":"x"}`)
	require.NoError(t, err)
	var next map[string]string
	require.NoError(t, json.Unmarshal([]byte(changed), &next))
	require.Equal(t, "new", next["passphrase"])
}

// 嵌套对象与数组里的敏感项同样脱敏，编辑保存往返后沿用原值。
func TestExtraConfigRedactsNestedSensitiveValues(t *testing.T) {
	stored := `{"credentials":{"password":"p-1","user":"u"},"accounts":[{"token":"t-1","name":"a"},{"name":"b","nested":{"api_secret":"s-1"}}],"limit":10}`
	redacted := redactExtraConfig(stored)
	for _, leaked := range []string{"p-1", "t-1", "s-1"} {
		require.NotContains(t, redacted, leaked)
	}
	require.Contains(t, redacted, `"user":"u"`)
	require.Contains(t, redacted, `"limit":10`)
	merged, err := mergeExtraConfig(stored, redacted)
	require.NoError(t, err)
	require.JSONEq(t, stored, merged)
	edited, err := mergeExtraConfig(stored, `{"credentials":{"password":"new","user":"u"},"accounts":[{"token":"******","name":"a"},{"name":"b","nested":{"api_secret":"******"}}],"limit":10}`)
	require.NoError(t, err)
	require.Contains(t, edited, `"password":"new"`)
	require.Contains(t, edited, `"token":"t-1"`)
	require.Contains(t, edited, `"api_secret":"s-1"`)
}

// 数组删除、插入、重排后无法确定占位对应哪个原元素：必须拒绝，不能把别的元素的凭据存进来。
func TestExtraConfigMergeRejectsAmbiguousArrayPlaceholders(t *testing.T) {
	stored := `{"accounts":[{"name":"a","token":"ta"},{"name":"b","token":"tb"}]}`
	for name, submitted := range map[string]string{
		"删除首项": `{"accounts":[{"name":"b","token":"******"}]}`,
		"重排":   `{"accounts":[{"name":"b","token":"******"},{"name":"a","token":"******"}]}`,
		"插入":   `{"accounts":[{"name":"a","token":"******"},{"name":"c","token":"******"},{"name":"b","token":"******"}]}`,
	} {
		_, err := mergeExtraConfig(stored, submitted)
		require.ErrorIs(t, err, errUnresolvedMask, name)
	}
	// 新增元素并为它提供明文凭据、其余元素不变：允许。
	merged, err := mergeExtraConfig(stored, `{"accounts":[{"name":"a","token":"******"},{"name":"b","token":"******"}]}`)
	require.NoError(t, err)
	require.JSONEq(t, stored, merged)
	added, err := mergeExtraConfig(stored, `{"accounts":[{"name":"a","token":"ta"},{"name":"b","token":"tb"},{"name":"c","token":"tc"}]}`)
	require.NoError(t, err)
	require.Contains(t, added, `"tc"`)
}

// extra_config 整段必须恰好是一个 JSON 对象：数组、标量、null、对象后面还有内容都不行；合并时提交值不是对象直接报错。
func TestExtraConfigMustBeJSONObject(t *testing.T) {
	for _, raw := range []string{`[]`, `"text"`, `42`, `null`, `not json`, `{"a":1} {"b":2}`, `{"a":1} trailing`} {
		_, err := decodeExtraConfig(raw)
		require.ErrorIs(t, err, errExtraConfigNotObject, raw)
		_, err = mergeExtraConfig(`{"a":1}`, raw)
		require.ErrorIs(t, err, errExtraConfigNotObject, raw)
	}
	object, err := decodeExtraConfig(" {\"a\":1}\n")
	require.NoError(t, err)
	require.Contains(t, object, "a")
}

// 创建与更新都拒绝不是 JSON 对象的 extra_config；留空记为 "{}"。
func TestCreateAndUpdateRejectNonObjectExtraConfig(t *testing.T) {
	svc, secretDAO, _ := newTestSecretRPCService(t)
	ctx := context.Background()
	for _, raw := range []string{`["a"]`, `"text"`, `{"a":1} x`} {
		rsp, err := svc.CreateSecret(ctx, &pb.CreateSecretReq{Secret: &pb.Secret{Name: "n", Category: "other", SecretValue: "v", ExtraConfig: raw}})
		require.NoError(t, err)
		require.Equal(t, pb.ErrorCode_INVALID_PARAM, rsp.GetRetInfo().GetCode(), raw)
	}
	created, err := svc.CreateSecret(ctx, &pb.CreateSecretReq{Secret: &pb.Secret{Name: "n", Category: "other", SecretValue: "v"}})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, created.GetRetInfo().GetCode(), created.GetRetInfo().GetMsg())
	stored, err := secretDAO.FindByID(ctx, created.GetSecretId())
	require.NoError(t, err)
	require.Equal(t, "{}", stored.ExtraConfig)

	update := &pb.UpdateSecretReq{SecretId: created.GetSecretId(), Name: "n", Category: "other", ExtraConfig: `[1]`}
	rsp, err := svc.UpdateSecret(ctx, update)
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_INVALID_PARAM, rsp.GetRetInfo().GetCode())
}

// 更新是整体替换：只有 secret_value 留空表示不改；描述、标识、提供方可以清空，名称与分类必填。
func TestUpdateSecretReplacesFieldsExceptEmptySecretValue(t *testing.T) {
	svc, secretDAO, _ := newTestSecretRPCService(t)
	ctx := context.Background()
	created, err := svc.CreateSecret(ctx, &pb.CreateSecretReq{Secret: &pb.Secret{
		Name: "对象存储", Description: "旧描述", Category: "other", Provider: "s3", SecretType: "api_key",
		KeyId: "AK-old", SecretValue: "plain-secret", ExtraConfig: `{"endpoint":"https://s3.example.test","token":"t-1"}`,
	}})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, created.GetRetInfo().GetCode(), created.GetRetInfo().GetMsg())
	id := created.GetSecretId()

	for name, req := range map[string]*pb.UpdateSecretReq{
		"名称为空": {SecretId: id, Category: "other"},
		"分类为空": {SecretId: id, Name: "对象存储"},
		"旧分类":  {SecretId: id, Name: "对象存储", Category: "database"},
	} {
		rsp, err := svc.UpdateSecret(ctx, req)
		require.NoError(t, err)
		require.Equal(t, pb.ErrorCode_INVALID_PARAM, rsp.GetRetInfo().GetCode(), name)
	}

	// 敏感项提交脱敏占位表示沿用原值；描述、标识、提供方清空；秘钥值留空不改。
	rsp, err := svc.UpdateSecret(ctx, &pb.UpdateSecretReq{
		SecretId: id, Name: "对象存储", Category: "other", ExtraConfig: `{"endpoint":"https://s3.example.test","token":"******"}`,
	})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), rsp.GetRetInfo().GetMsg())
	stored, err := secretDAO.FindByID(ctx, id)
	require.NoError(t, err)
	require.Empty(t, stored.Description)
	require.Empty(t, stored.KeyID)
	require.Empty(t, stored.Provider)
	require.Equal(t, "api_key", stored.SecretType, "类型留空记为 api_key")
	require.Equal(t, "plain-secret", stored.SecretValue, "秘钥值留空不改")
	require.JSONEq(t, `{"endpoint":"https://s3.example.test","token":"t-1"}`, stored.ExtraConfig)
	require.Equal(t, "active", stored.Status, "状态不经 UpdateSecret 修改")

	// extra_config 留空表示清空为 {}；新的秘钥值写入。
	rsp, err = svc.UpdateSecret(ctx, &pb.UpdateSecretReq{SecretId: id, Name: "对象存储", Category: "other", SecretValue: "new-secret"})
	require.NoError(t, err)
	require.Equal(t, pb.ErrorCode_SUCCESS, rsp.GetRetInfo().GetCode(), rsp.GetRetInfo().GetMsg())
	stored, err = secretDAO.FindByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "{}", stored.ExtraConfig)
	require.Equal(t, "new-secret", stored.SecretValue)
}
