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
	"trpc.group/trpc-go/trpc-go/errs"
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
	writeForwardError(context.Background(), rr, errs.New(10001, "forward failed"))
	assert.Equal(t, http.StatusOK, rr.Code)
	assert.JSONEq(t, `{"ret_info":{"code":10001,"msg":"forward failed"}}`, rr.Body.String())
	assert.Empty(t, rr.Header().Get("trpc-ret"))
	assert.Empty(t, rr.Header().Get("trpc-func-ret"))
}

// 框架错误码与业务错误码的取值空间重叠（框架的 2 是解码失败、业务的 2 是未登录；框架的 12 是找不到方法、
// 业务的 12 是 View 缺列）：框架错误一律写成 INNER_ERR，原错误码只出现在文案里，业务错误原样透传。
func TestWriteForwardError_ShouldNotSendFrameworkCodesAsBusinessCodes(t *testing.T) {
	for _, err := range []error{
		errs.NewFrameError(1, "decode failed"),
		errs.NewFrameError(2, "encode failed"),
		errs.NewFrameError(11, "no service"),
		errs.NewFrameError(12, "no func"),
		errs.NewFrameError(21, "server timeout"),
		errors.New("transport lost while forwarding"),
	} {
		rr := httptest.NewRecorder()
		writeForwardError(context.Background(), rr, err)
		assert.Equal(t, http.StatusOK, rr.Code)
		var got middlewareResp
		require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
		assert.Equal(t, pb.ErrorCode_INNER_ERR, got.RetInfo.GetCode(), "%v", err)
		assert.Contains(t, got.RetInfo.GetMsg(), fmt.Sprintf("框架码 %d", errs.Code(err)))
	}

	rr := httptest.NewRecorder()
	writeForwardError(context.Background(), rr, errs.New(int(pb.ErrorCode_NO_AUTH), "未登录"))
	var got middlewareResp
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
	assert.Equal(t, pb.ErrorCode_NO_AUTH, got.RetInfo.GetCode(), "业务错误原样透传")
	assert.Equal(t, "未登录", got.RetInfo.GetMsg())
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
