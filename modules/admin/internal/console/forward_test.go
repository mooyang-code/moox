package console

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	pb "github.com/mooyang-code/moox/modules/admin/proto/admingen"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"trpc.group/trpc-go/trpc-go/codec"
	"trpc.group/trpc-go/trpc-go/errs"
	"trpc.group/trpc-go/trpc-go/filter"
)

func TestWriteForwardResponseGzipsLargeJSONWhenAccepted(t *testing.T) {
	body := []byte(`{"rows":[` + strings.Repeat(`{"value":"1234567890"},`, 200) + `{}]}`)
	rr := httptest.NewRecorder()

	writeForwardResponse(rr, body, map[string]string{"accept_encoding": "gzip"})

	if got := rr.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if got := rr.Header().Get("Vary"); got != "Accept-Encoding" {
		t.Fatalf("Vary = %q, want Accept-Encoding", got)
	}
	if rr.Body.Len() >= len(body) {
		t.Fatalf("compressed body len = %d, want less than original %d", rr.Body.Len(), len(body))
	}
	zr, err := gzip.NewReader(bytes.NewReader(rr.Body.Bytes()))
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	defer zr.Close()
	decoded, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(decoded, body) {
		t.Fatal("decoded body differs from original")
	}
}

// q 大于 0 的 gzip 照常压缩；q=0 表示不接受（见下一个用例）。
func TestShouldGzipForwardResponseHonoursQuality(t *testing.T) {
	body := []byte(strings.Repeat("x", 2048))
	for header, want := range map[string]bool{
		"gzip": true, "GZIP;q=0.5": true, "br, gzip;q=1": true,
		"gzip;q=0": false, "gzip;q=0.000": false, "deflate": false, "": false,
	} {
		if got := shouldGzipForwardResponse(body, header); got != want {
			t.Errorf("Accept-Encoding %q: gzip = %v, want %v", header, got, want)
		}
	}
}

func TestWriteForwardResponseKeepsSmallOrUnsupportedResponsesPlain(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    []byte
		headers map[string]string
	}{
		{name: "small", body: []byte(`{"ok":true}`), headers: map[string]string{"accept_encoding": "gzip"}},
		{name: "unsupported", body: []byte(strings.Repeat("x", 2048)), headers: map[string]string{}},
		{name: "gzip q=0 refused", body: []byte(strings.Repeat("x", 2048)), headers: map[string]string{"accept_encoding": "br, gzip;q=0"}},
		{name: "gzip q=0.0 refused", body: []byte(strings.Repeat("x", 2048)), headers: map[string]string{"accept_encoding": "gzip; q=0.0, identity"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := httptest.NewRecorder()

			writeForwardResponse(rr, tc.body, tc.headers)

			if got := rr.Header().Get("Content-Encoding"); got != "" {
				t.Fatalf("Content-Encoding = %q, want empty", got)
			}
			if rr.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d", rr.Code, http.StatusOK)
			}
			if !bytes.Equal(rr.Body.Bytes(), tc.body) {
				t.Fatal("body differs from original")
			}
		})
	}
}

// 错误码与文案只写在 body 里，不另写响应头。
func TestWriteForwardError_ShouldWriteRetInfoOnly(t *testing.T) {
	rr := httptest.NewRecorder()
	writeForwardError(context.Background(), rr, errs.New(serverValidateErrCode, "invalid field"))
	assert.Equal(t, http.StatusOK, rr.Code)
	assert.JSONEq(t, `{"ret_info":{"code":100101,"msg":"invalid field"}}`, rr.Body.String())
	assert.Empty(t, rr.Header().Get("trpc-ret"))
	assert.Empty(t, rr.Header().Get("trpc-func-ret"))
}

// 框架错误码与业务错误码的取值空间重叠（框架的 2 是解码失败、业务的 2 是未登录；框架的 12 是找不到方法、
// 业务的 12 是 View 缺列），且经 host-gateway 转发的下游框架错误会被 tRPC 解成 ErrorTypeBusiness：
// RPC error 通道仅保留 trpc-filter/validation 校验错误（ErrorTypeBusiness 且 code == 100101），
// 其余本机框架错误、下游框架错误、非 100101 的 ErrorTypeBusiness 及普通 error 一律收敛为 INNER_ERR。
func TestWriteForwardError_ShouldNotSendFrameworkCodesAsBusinessCodes(t *testing.T) {
	for _, err := range []error{
		// 本机框架错误（含与 100101 同码但类型为框架错误的场景）
		errs.NewFrameError(errs.RetServerDecodeFail, "decode failed"),
		errs.NewFrameError(errs.RetServerEncodeFail, "encode failed"),
		errs.NewFrameError(errs.RetServerNoService, "no service"),
		errs.NewFrameError(errs.RetServerNoFunc, "no func"),
		errs.NewFrameError(errs.RetServerTimeout, "server timeout"),
		errs.NewFrameError(errs.RetServerAuthFail, "console method is not allowed"),
		errs.NewFrameError(errs.RetServerSystemErr, "local Admin handler failed"),
		errs.NewFrameError(serverValidateErrCode, "framework code collision"),
		// 下游框架错误（直连返回 ErrorTypeCalleeFramework）
		&errs.Error{Type: errs.ErrorTypeCalleeFramework, Code: errs.RetServerNoFunc, Msg: "downstream no func"},
		// 经 host-gateway 透传后表现为 ErrorTypeBusiness 但非 100101 的下游框架错误
		errs.New(int(pb.ErrorCode_NO_AUTH), "downstream encode failed"),
		errs.New(int(pb.ErrorCode_VIEW_COLUMN_NOT_FOUND), "downstream no func"),
		errs.New(errs.RetServerTimeout, "downstream server timeout"),
		errs.New(10001, "non-validation business error"),
		fmt.Errorf("wrapped gateway error: %w", errs.New(errs.RetServerNoFunc, "no func")),
		// 普通 Go error
		errors.New("transport lost while forwarding"),
	} {
		rr := httptest.NewRecorder()
		writeForwardError(context.Background(), rr, err)
		assert.Equal(t, http.StatusOK, rr.Code)
		var got middlewareResp
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
		assert.Equal(t, pb.ErrorCode_INNER_ERR, got.RetInfo.GetCode(), "%v", err)
		assert.Contains(t, got.RetInfo.GetMsg(), fmt.Sprintf("框架码 %d", errs.Code(err)))
		assert.Empty(t, rr.Header().Get("trpc-ret"))
		assert.Empty(t, rr.Header().Get("trpc-func-ret"))
	}

	// trpc-filter/validation 校验错误（ErrorTypeBusiness 且 code == 100101）保持校验错误语义。
	for _, tc := range []struct {
		name string
		err  error
		msg  string
	}{
		{
			name: "direct validation error",
			err:  errs.New(serverValidateErrCode, "字段 space_id 不能为空"),
			msg:  "字段 space_id 不能为空",
		},
		{
			name: "wrapped validation error",
			err:  fmt.Errorf("validate request: %w", errs.New(serverValidateErrCode, "invalid limit")),
			msg:  "invalid limit",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rr := httptest.NewRecorder()
			writeForwardError(context.Background(), rr, tc.err)
			assert.Equal(t, http.StatusOK, rr.Code)
			var got middlewareResp
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
			assert.Equal(t, pb.ErrorCode(serverValidateErrCode), got.RetInfo.GetCode())
			assert.Equal(t, tc.msg, got.RetInfo.GetMsg())
			assert.NotContains(t, got.RetInfo.GetMsg(), "框架码")
		})
	}
}

// LocalDispatcher 产生的本机框架错误经 writeForwardError 收敛为 INNER_ERR，
// 本机 trpc-filter/validation 校验错误（100101）保持校验错误输出。
func TestWriteForwardError_LocalDispatcherFrameworkAndValidation(t *testing.T) {
	d, err := NewLocalDispatcher()
	require.NoError(t, err)
	validationErr := errs.New(serverValidateErrCode, "username is required")
	require.NoError(t, d.Register(&pb.AuthServer_ServiceDesc, &localAuth{}, func(context.Context, any, filter.ServerHandleFunc) (any, error) {
		return nil, validationErr
	}))

	_, localErr := d.Forward(context.Background(), "trpc.moox.infra.Auth", "GetUserInfo", codec.SerializationTypeJSON, []byte(`{broken`))
	require.Error(t, localErr)
	rr := httptest.NewRecorder()
	writeForwardError(context.Background(), rr, localErr)
	var got middlewareResp
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
	assert.Equal(t, pb.ErrorCode_INNER_ERR, got.RetInfo.GetCode())
	assert.Contains(t, got.RetInfo.GetMsg(), fmt.Sprintf("框架码 %d", errs.RetServerDecodeFail))

	_, valErr := d.Forward(context.Background(), "trpc.moox.infra.Auth", "GetUserInfo", codec.SerializationTypeJSON, []byte(`{}`))
	require.ErrorIs(t, valErr, validationErr)
	rr = httptest.NewRecorder()
	writeForwardError(context.Background(), rr, valErr)
	got = middlewareResp{}
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
	assert.Equal(t, pb.ErrorCode(serverValidateErrCode), got.RetInfo.GetCode())
	assert.Equal(t, "username is required", got.RetInfo.GetMsg())
}

func TestAddVaryHeader_ExistingValue_ShouldAppend(t *testing.T) {
	rr := httptest.NewRecorder()
	rr.Header().Set("Vary", "Origin")
	addVaryHeader(rr, "Accept-Encoding")
	assert.Equal(t, "Origin, Accept-Encoding", rr.Header().Get("Vary"))
}

func TestAddVaryHeader_DuplicateValue_ShouldKeepSingle(t *testing.T) {
	rr := httptest.NewRecorder()
	rr.Header().Set("Vary", "Accept-Encoding")
	addVaryHeader(rr, "Accept-Encoding")
	assert.Equal(t, "Accept-Encoding", rr.Header().Get("Vary"))
}
