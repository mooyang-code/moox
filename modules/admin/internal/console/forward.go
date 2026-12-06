package console

import (
	"compress/gzip"
	"context"
	"encoding/json"
	pb "github.com/mooyang-code/moox/modules/admin/proto/admingen"
	"net/http"
	"strconv"
	"strings"
	"trpc.group/trpc-go/trpc-go/errs"
	"trpc.group/trpc-go/trpc-go/log"
)

const minGzipForwardResponseBytes = 1024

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

// writeForwardError 把 trpc 框架错误转写为前端可读的响应：HTTP 200 加一份与业务错误同结构的
// JSON body（ret_info），错误码与文案只写在 body 里，前端只认这一处。
func writeForwardError(ctx context.Context, w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "application/json")
	code := errs.Code(err)
	msg := errs.Msg(err)
	log.WarnContextf(ctx, "console RPC 错误: code=%d msg=%s err=%v", code, msg, err)
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(middlewareResp{
		RetInfo: &pb.RetInfo{
			Code: pb.ErrorCode(code),
			Msg:  msg,
		},
	})
}
