// Package rpc 提供 ssh 直连端点（WebSocket 终端、SFTP 流式上传/下载）的裸 HTTP 处理器，
// 经统一 HTTP 转发层 rawhandler 分派。
//
// 会话 Cookie 与 Origin 鉴权在控制台入口完成并把用户 ID 写入 ctx；
// 每个 SSH 裸处理器在进入前统一核对 query.session_id 归属于当前登录用户。
package rpc

import (
	"encoding/json"
	"fmt"
	"mime"
	"net/http"
	"strconv"

	"github.com/mooyang-code/moox/modules/admin/internal/service/auth"
	ssh "github.com/mooyang-code/moox/modules/admin/internal/service/ssh"

	"golang.org/x/net/websocket"
	"trpc.group/trpc-go/trpc-go/log"
)

// requireSessionOwner 在执行任何 SSH 裸请求前校验 session_id 归属于当前登录用户。
func requireSessionOwner(svc ssh.Service, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, _ := r.Context().Value(auth.CtxUserID).(string)
		sessionID := r.URL.Query().Get("session_id")
		if sessionID == "" || userID == "" || !svc.SessionBelongsToUser(sessionID, userID) {
			http.Error(w, "access denied", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// WebSocketConnectHandler 返回 SSH 终端 WebSocket 处理器。
// query: session_id, w, h
func WebSocketConnectHandler(svc ssh.Service) http.HandlerFunc {
	return requireSessionOwner(svc, func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		query := r.URL.Query()
		log.Infof("[SSH WebSocket] 收到握手请求: path=%s upgrade=%s session=%s w=%s h=%s origin=%s",
			r.URL.Path, r.Header.Get("Upgrade"), query.Get("session_id"), query.Get("w"), query.Get("h"), r.Header.Get("Origin"))
		if _, ok := w.(http.Hijacker); !ok {
			log.ErrorContextf(ctx, "[SSH WebSocket] 当前网关响应写入器不支持 WebSocket hijack: %T", w)
			http.Error(w, "websocket upgrade is not supported by the gateway transport", http.StatusInternalServerError)
			return
		}
		defer func() {
			if recovered := recover(); recovered != nil {
				log.ErrorContextf(ctx, "[SSH WebSocket] 握手处理异常: %v", recovered)
			}
		}()

		wsServer := websocket.Server{
			// Origin 已在控制台入口按本站核对，这里不再重复检查。
			Handshake: func(config *websocket.Config, req *http.Request) error {
				log.Infof("[SSH WebSocket] 握手协议已通过: session=%s", req.URL.Query().Get("session_id"))
				return nil
			},
			Handler: func(ws *websocket.Conn) {
				ctx := ws.Request().Context()
				sessionID := ws.Request().URL.Query().Get("session_id")

				wv, err := strconv.Atoi(ws.Request().URL.Query().Get("w"))
				if err != nil || wv < 40 || wv > 8192 {
					log.WarnContextf(ctx, "[SSH WebSocket] 拒绝无效终端宽度: session=%s width=%s", sessionID, ws.Request().URL.Query().Get("w"))
					_ = websocket.Message.Send(ws, "invalid window width")
					return
				}
				hv, err := strconv.Atoi(ws.Request().URL.Query().Get("h"))
				if err != nil || hv < 2 || hv > 4096 {
					log.WarnContextf(ctx, "[SSH WebSocket] 拒绝无效终端高度: session=%s height=%s", sessionID, ws.Request().URL.Query().Get("h"))
					_ = websocket.Message.Send(ws, "invalid window height")
					return
				}

				sshConn, ok := svc.GetSessionConn(sessionID)
				if !ok || sshConn == nil {
					log.WarnContextf(ctx, "[SSH WebSocket] SSH 会话不存在: session=%s", sessionID)
					_ = websocket.Message.Send(ws, "session not found")
					return
				}

				sshConn.RefreshActiveTime()
				if err := sshConn.RunTerminal(ws, ws, ws, wv, hv, ws); err != nil {
					log.ErrorContextf(ctx, "[SSH WebSocket] RunTerminal 失败: %v", err)
					_ = websocket.Message.Send(ws, "terminal error: "+err.Error())
				}
			},
		}
		wsServer.ServeHTTP(w, r)
	})
}

// SftpDownloadHandler 返回 SFTP 文件下载处理器（流式）。
// query: session_id, path
func SftpDownloadHandler(svc ssh.Service) http.HandlerFunc {
	return requireSessionOwner(svc, func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		sessionID := r.URL.Query().Get("session_id")
		// Query().Get 已经完成一次解码；再解码会把 + 变成空格、让含 % 的文件名报错。
		filePath := r.URL.Query().Get("path")
		if sessionID == "" || filePath == "" {
			writeRawError(w, http.StatusBadRequest, "session_id/path 不能为空")
			return
		}

		file, size, name, err := svc.SftpDownload(ctx, sessionID, filePath)
		if err != nil {
			log.ErrorContextf(ctx, "[SSH SFTP] 下载文件失败: %v", err)
			writeRawError(w, http.StatusInternalServerError, "下载文件失败")
			return
		}
		defer file.Close()

		disposition := mime.FormatMediaType("attachment", map[string]string{"filename": name})
		if disposition == "" {
			disposition = "attachment"
		}
		w.Header().Set("Content-Disposition", disposition)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", size))
		w.WriteHeader(http.StatusOK)
		if _, err := file.WriteTo(w); err != nil {
			log.ErrorContextf(ctx, "[SSH SFTP] 下载文件写入失败: %v", err)
		}
	})
}

// SftpUploadHandler 返回 SFTP 文件上传处理器（multipart）。
// query: session_id；form: path, file[]（multipart 文件）。
// 会话 ID 只认地址栏参数，表单里的同名字段一概不看。
func SftpUploadHandler(svc ssh.Service) http.HandlerFunc {
	return requireSessionOwner(svc, func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			writeRawError(w, http.StatusBadRequest, "获取上传文件失败")
			return
		}
		sessionID := r.URL.Query().Get("session_id")
		dstPath := r.PostFormValue("path")
		if sessionID == "" || dstPath == "" {
			writeRawError(w, http.StatusBadRequest, "session_id/path 不能为空")
			return
		}

		files := r.MultipartForm.File["file"]
		if len(files) == 0 {
			writeRawError(w, http.StatusBadRequest, "没有上传文件")
			return
		}

		uploaded, err := svc.SftpUpload(ctx, sessionID, dstPath, files)
		if err != nil {
			log.ErrorContextf(ctx, "[SSH SFTP] 上传失败: %v", err)
			writeRawError(w, http.StatusInternalServerError, "上传失败")
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		body, _ := json.Marshal(map[string]any{
			"code":    0,
			"msg":     fmt.Sprintf("%d 个文件上传成功", len(uploaded)),
			"files":   uploaded,
			"success": true,
		})
		w.Write(body)
	})
}

func writeRawError(w http.ResponseWriter, statusCode int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	body, _ := json.Marshal(map[string]any{
		"code":    statusCode,
		"msg":     message,
		"success": false,
	})
	w.Write(body)
}
