package client

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	pb "github.com/mooyang-code/moox/modules/admin/proto/admingen"
	"github.com/mooyang-code/moox/packages/tracecontext"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

type LoginResult struct {
	LoginAPI string `json:"login_api"`
}

func VerifyPublicLoginWithCAFile(ctx context.Context, baseURL, username, password, caPath string) (LoginResult, error) {
	info, err := os.Lstat(caPath)
	if err != nil {
		return LoginResult{}, fmt.Errorf("login_verification_failed: stat CA %s: %w", caPath, err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return LoginResult{}, fmt.Errorf("login_verification_failed: CA %s must be a regular file", caPath)
	}
	pem, err := os.ReadFile(caPath)
	if err != nil {
		return LoginResult{}, fmt.Errorf("login_verification_failed: read CA %s: %w", caPath, err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return LoginResult{}, fmt.Errorf("login_verification_failed: invalid CA PEM in %s", caPath)
	}
	httpClient := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}}
	return verifyPublicLogin(ctx, baseURL, username, password, httpClient)
}

// verifyPublicLogin 像浏览器一样走一遍登录：用户名和密码登录拿到会话 Cookie，带着 Cookie 取一次用户信息，再退出。
// 保留上游接口与传输错误原文以便排障，同时不回显密码或会话 Cookie。
func verifyPublicLogin(ctx context.Context, baseURL, username, password string, httpClient *http.Client) (LoginResult, error) {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" || strings.TrimSpace(username) == "" || password == "" {
		return LoginResult{}, fmt.Errorf("login_verification_failed: baseURL, username and password are required")
	}
	console := publicConsole{base: baseURL, http: httpClient}
	loginResponse := &pb.LoginRsp{}
	if err := console.post(ctx, "auth/Login", &pb.LoginReq{Username: username, Password: password}, loginResponse); err != nil {
		return LoginResult{}, err
	}
	if err := checkLoginRetInfo("auth/Login", loginResponse.GetRetInfo()); err != nil {
		return LoginResult{}, err
	}
	if console.session == nil {
		return LoginResult{}, fmt.Errorf("login_verification_failed: auth/Login did not issue %s cookie", sessionCookie)
	}
	userResponse := &pb.GetUserInfoRsp{}
	if err := console.post(ctx, "auth/GetUserInfo", &pb.GetUserInfoReq{}, userResponse); err != nil {
		return LoginResult{}, err
	}
	if err := checkLoginRetInfo("auth/GetUserInfo", userResponse.GetRetInfo()); err != nil {
		return LoginResult{}, err
	}
	if got := userResponse.GetUserInfo().GetUsername(); got != username {
		return LoginResult{}, fmt.Errorf("login_verification_failed: auth/GetUserInfo returned username %q, want %q", got, username)
	}
	// 校验用的会话立即退出，不在管理台留下多余会话。
	_ = console.post(ctx, "auth/Logout", &pb.LogoutReq{}, &pb.LogoutRsp{})
	return LoginResult{LoginAPI: "valid"}, nil
}

// sessionCookie 是管理台的会话 Cookie 名（与 Admin 的 session.CookieName 一致）。
const sessionCookie = "__Host-moox_session"

// publicConsole 是带会话 Cookie 的管理台客户端：登录响应里的 Cookie 记下来，之后的请求带上；每个请求带本站 Origin。
type publicConsole struct {
	base    string
	http    *http.Client
	session *http.Cookie
}

func (c *publicConsole) post(ctx context.Context, route string, request, response proto.Message) error {
	raw, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(request)
	if err != nil {
		return fmt.Errorf("login_verification_failed: encode %s request: %w", route, err)
	}
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/api/admin/"+route, bytes.NewReader(raw))
	if err != nil {
		return fmt.Errorf("login_verification_failed: build %s request: %w", route, err)
	}
	httpRequest.Header.Set("Content-Type", "application/json")
	httpRequest.Header.Set("Origin", c.base)
	// 带上这条命令的链路号：校验登录失败时 CLI 打印的号能在 Admin 的日志里查到
	if id := tracecontext.FromContext(ctx); id != "" {
		httpRequest.Header.Set(tracecontext.Header, id)
	}
	if c.session != nil {
		httpRequest.AddCookie(c.session)
	}
	httpResponse, err := c.http.Do(httpRequest)
	if err != nil {
		return fmt.Errorf("login_verification_failed: %s: %w", route, err)
	}
	defer httpResponse.Body.Close()
	for _, cookie := range httpResponse.Cookies() {
		if cookie.Name == sessionCookie && cookie.Value != "" {
			c.session = &http.Cookie{Name: cookie.Name, Value: cookie.Value}
		}
	}
	if httpResponse.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(httpResponse.Body, 512))
		detail := strings.TrimSpace(string(body))
		if detail == "" {
			return fmt.Errorf("login_verification_failed: %s returned HTTP %d", route, httpResponse.StatusCode)
		}
		return fmt.Errorf("login_verification_failed: %s returned HTTP %d: %s", route, httpResponse.StatusCode, detail)
	}
	body, err := io.ReadAll(io.LimitReader(httpResponse.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("login_verification_failed: read %s response: %w", route, err)
	}
	if len(body) > maxResponseBytes {
		return fmt.Errorf("login_verification_failed: %s response exceeds %d bytes", route, maxResponseBytes)
	}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: false}).Unmarshal(body, response); err != nil {
		return fmt.Errorf("login_verification_failed: decode %s response: %w", route, err)
	}
	return nil
}

func checkLoginRetInfo(route string, retInfo *pb.RetInfo) error {
	if retInfo == nil {
		return fmt.Errorf("login_verification_failed: %s: 响应缺少 ret_info", route)
	}
	if retInfo.GetCode() == pb.ErrorCode_SUCCESS {
		return nil
	}
	msg := strings.TrimSpace(retInfo.GetMsg())
	if msg == "" {
		msg = retInfo.GetCode().String()
	}
	return fmt.Errorf("login_verification_failed: %s: %s (code %d)", route, msg, retInfo.GetCode())
}
