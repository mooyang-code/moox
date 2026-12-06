package rpc

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

type uploadCapture struct {
	fakeSSHService
	sessionID, path string
}

func (u *uploadCapture) SftpUpload(_ context.Context, sessionID, dstPath string, files []*multipart.FileHeader) ([]string, error) {
	u.sessionID, u.path = sessionID, dstPath
	return []string{files[0].Filename}, nil
}

func uploadRequest(t *testing.T, query, formSession string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if formSession != "" {
		require.NoError(t, writer.WriteField("session_id", formSession))
	}
	require.NoError(t, writer.WriteField("path", "/tmp"))
	part, err := writer.CreateFormFile("file", "a.txt")
	require.NoError(t, err)
	_, _ = part.Write([]byte("hello"))
	require.NoError(t, writer.Close())
	request := httptest.NewRequest(http.MethodPost, "/api/admin/ssh/SftpUpload"+query, &body)
	request.Header.Set("Content-Type", writer.FormDataContentType())
	return request
}

// 上传只认地址栏 session_id：表单里的同名字段一概不看，地址栏没有或会话已经不在时返回 403。
func TestSftpUploadUsesQuerySessionOnly(t *testing.T) {
	svc := &uploadCapture{}
	recorder := httptest.NewRecorder()
	SftpUploadHandler(svc)(recorder, uploadRequest(t, "?session_id=mine", "other"))
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	require.Equal(t, "mine", svc.sessionID)
	require.Equal(t, "/tmp", svc.path)

	svc = &uploadCapture{}
	recorder = httptest.NewRecorder()
	SftpUploadHandler(svc)(recorder, uploadRequest(t, "", "other"))
	require.Equal(t, http.StatusForbidden, recorder.Code, "地址栏没有 session_id 就拒绝，不退到表单字段")
	require.Empty(t, svc.sessionID)

	svc = &uploadCapture{}
	recorder = httptest.NewRecorder()
	SftpUploadHandler(svc)(recorder, uploadRequest(t, "?session_id=gone", ""))
	require.Equal(t, http.StatusForbidden, recorder.Code, "会话已经不在时返回 403")
	require.Empty(t, svc.sessionID)
}
