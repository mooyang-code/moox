package console

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	pb "github.com/mooyang-code/moox/modules/admin/proto/admingen"
	"net/http"
	"strconv"
	"strings"
	"trpc.group/trpc-go/trpc-go/errs"
	"trpc.group/trpc-go/trpc-go/log"
)

const (
	minGzipForwardResponseBytes = 1024
	// serverValidateErrCode 与各服务 trpc_go.yaml 中 trpc-filter/validation 插件的
	// server_validate_err_code 保持一致；全仓业务错误统一写在响应体的 ret_info 里，
	// RPC error 通道上只有该校验器的 100101 属于合法校验错误。
	serverValidateErrCode = 100101
)

// writeForwardResponse 写入透传成功响应（原样返回 JSON body）。
func writeForwardResponse(w http.ResponseWriter, respBody []byte, headers map[string]string) {
	w.Header().Set("Content-Type", "application/json")
	if shouldGzipForwardResponse(respBody, headers["accept_encoding"]) {
		w.Header().Set("Content-Encoding", "gzip")
		addVaryHeader(w, "Accept-Encoding")
		zw := gzip.NewWriter(w)
		_, _ = zw.Write(respBody)
		_ = zw.Close()
		return
	}
	w.Write(respBody)
}

func shouldGzipForwardResponse(respBody []byte, acceptEncoding string) bool {
	if len(respBody) < minGzipForwardResponseBytes {
		return false
	}
	for _, encoding := range strings.Split(acceptEncoding, ",") {
		coding, params, _ := strings.Cut(encoding, ";")
		if !strings.EqualFold(strings.TrimSpace(coding), "gzip") {
			continue
		}
		// gzip;q=0 表示客户端明确不接受 gzip。
		if q, ok := strings.CutPrefix(strings.TrimSpace(params), "q="); ok {
			value, err := strconv.ParseFloat(strings.TrimSpace(q), 64)
			return err == nil && value > 0
		}
		return true
	}
	return false
}

func addVaryHeader(w http.ResponseWriter, value string) {
	current := w.Header().Get("Vary")
	if current == "" {
		w.Header().Set("Vary", value)
		return
	}
	for _, part := range strings.Split(current, ",") {
		if strings.EqualFold(strings.TrimSpace(part), value) {
			return
		}
	}
	w.Header().Set("Vary", current+", "+value)
}

// writeForwardError 把 trpc 错误转写为前端可读的响应：HTTP 200 加一份与业务错误同结构的
// JSON body（ret_info），错误码与文案只写在 body 里，前端只认这一处。
// 框架错误码与业务错误码的取值空间重叠（框架的 2 是解码失败、业务的 2 是未登录；框架的 12 是找不到方法、
// 业务的 12 是 View 缺列），且跨机经 host-gateway 转发的下游框架错误（ErrorTypeCalleeFramework）
// 在 Admin 侧会被 tRPC 解成 ErrorTypeBusiness；原样透传会让前端按业务码分支处理，例如把"结果未确认"
// 错判成"明确被拒"。因此对 RPC error 通道只保留 trpc-filter/validation 校验错误
// （ErrorTypeBusiness 且 code == 100101），其余一律收敛为 INNER_ERR，原错误码写进文案。
func writeForwardError(ctx context.Context, w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "application/json")
	code := errs.Code(err)
	msg := errs.Msg(err)
	log.WarnContextf(ctx, "console RPC 错误: code=%d msg=%s err=%v", code, msg, err)
	retCode, retMsg := pb.ErrorCode_INNER_ERR, fmt.Sprintf("内部错误（框架码 %d）：%s", code, msg)
	var typed *errs.Error
	if errors.As(err, &typed) && typed != nil && typed.Type == errs.ErrorTypeBusiness && int(typed.Code) == serverValidateErrCode {
		retCode = pb.ErrorCode(code)
		retMsg = msg
	}
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(middlewareResp{
		RetInfo: &pb.RetInfo{
			Code: retCode,
			Msg:  retMsg,
		},
	})
}
