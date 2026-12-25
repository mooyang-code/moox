package notification

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

const (
	defaultTimeout   = 10 * time.Second
	maxResponseBytes = 64 << 10
	// 企业微信 markdown.content 按 UTF-8 字节算的上限，超了整条拒收。
	maxWeComContentBytes = 4096
)

type WeComSender struct {
	client     *http.Client
	timeout    time.Duration
	webhookURL string
}

type weComOption func(*weComOptions) error

type weComOptions struct {
	client    *http.Client
	timeout   time.Duration
	allowHTTP bool
}

func NewWeComSender(webhookURL string) (*WeComSender, error) {
	return newWeComSender(webhookURL)
}

func NewWeComSenderWithTimeout(webhookURL string, timeout time.Duration) (*WeComSender, error) {
	if timeout <= 0 {
		return nil, errors.New("notification: WeCom timeout must be positive")
	}
	return newWeComSender(webhookURL, func(options *weComOptions) error {
		options.timeout = timeout
		return nil
	})
}

func newWeComSender(webhookURL string, options ...weComOption) (*WeComSender, error) {
	config := weComOptions{timeout: defaultTimeout}
	for _, option := range options {
		if option == nil {
			return nil, errors.New("notification: WeCom option must not be nil")
		}
		if err := option(&config); err != nil {
			return nil, err
		}
	}
	if err := validateWebhookURL(webhookURL, config.allowHTTP); err != nil {
		return nil, err
	}

	client := config.client
	if client == nil {
		client = &http.Client{}
	} else {
		cloned := *client
		client = &cloned
	}
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}

	return &WeComSender{
		client:     client,
		timeout:    config.timeout,
		webhookURL: webhookURL,
	}, nil
}

func (s *WeComSender) Send(ctx context.Context, message Message) error {
	if s == nil {
		return errors.New("notification: WeCom sender is nil")
	}
	if err := message.validate(); err != nil {
		return err
	}

	payload, err := json.Marshal(struct {
		MessageType string `json:"msgtype"`
		Markdown    struct {
			Content string `json:"content"`
		} `json:"markdown"`
	}{
		MessageType: "markdown",
		Markdown: struct {
			Content string `json:"content"`
		}{Content: fitWeComContent(message)},
	})
	if err != nil {
		return errors.New("notification: failed to encode WeCom request")
	}

	requestContext, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	request, err := http.NewRequestWithContext(
		requestContext,
		http.MethodPost,
		s.webhookURL,
		bytes.NewReader(payload),
	)
	if err != nil {
		return errors.New("notification: failed to create WeCom request")
	}
	request.Header.Set("Content-Type", "application/json")

	response, err := s.client.Do(request)
	if err != nil {
		if contextErr := requestContext.Err(); contextErr != nil {
			return fmt.Errorf("notification: WeCom request failed: %w", contextErr)
		}
		return errors.New("notification: WeCom request failed")
	}
	defer response.Body.Close()

	responseBody, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil {
		return errors.New("notification: failed to read WeCom response")
	}
	if len(responseBody) > maxResponseBytes {
		return fmt.Errorf("notification: WeCom response body exceeds %d byte limit", maxResponseBytes)
	}
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("notification: WeCom returned HTTP %d", response.StatusCode)
	}

	var result struct {
		ErrorCode    int    `json:"errcode"`
		ErrorMessage string `json:"errmsg"`
	}
	if err := json.Unmarshal(responseBody, &result); err != nil {
		return errors.New("notification: invalid WeCom response")
	}
	if result.ErrorCode != 0 {
		return fmt.Errorf("notification: WeCom returned errcode %d: %s", result.ErrorCode, truncateRunes(result.ErrorMessage, 200))
	}
	return nil
}

func validateWebhookURL(rawURL string, allowHTTP bool) error {
	parsed, err := url.ParseRequestURI(rawURL)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
		return errors.New("notification: invalid WeCom webhook URL")
	}
	if parsed.Scheme != "https" && !(allowHTTP && parsed.Scheme == "http") {
		return errors.New("notification: WeCom webhook URL must use HTTPS")
	}
	if !allowHTTP && !allowedWebhookHost(ChannelTypeWeCom, parsed.Hostname()) {
		return errors.New("notification: webhook host is not approved for WeCom")
	}
	return nil
}

// fitWeComContent 渲染消息；超过企业微信的字节上限时截短正文，标题、标签和告警标识保留。
func fitWeComContent(message Message) string {
	const omitted = "……\n正文太长，后面没有显示，到管理台查看"
	content := renderMarkdown(message)
	over := len(content) - maxWeComContentBytes
	if over <= 0 {
		return content
	}
	keep := max(0, len(message.Body)-over-len(omitted))
	message.Body = strings.ToValidUTF8(message.Body[:keep], "") + omitted
	return renderMarkdown(message)
}

func renderMarkdown(message Message) string {
	color := weComColor(messageTone(message))
	var content strings.Builder
	if message.Title != "" {
		if message.HideSeverity {
			fmt.Fprintf(&content, "**%s**", message.Title)
		} else {
			fmt.Fprintf(&content, "**%s %s**", color("["+localizedSeverity(message.Severity)+"]"), message.Title)
		}
	}
	if message.Body != "" {
		appendLine(&content, colorStatus(message.Body, color))
	}
	keys := make([]string, 0, len(message.Labels))
	for key := range message.Labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		appendLine(&content, fmt.Sprintf("> %s: %s", key, message.Labels[key]))
	}
	// The key identifies the alert for people searching events; it is not
	// what they need to read first.
	if message.Key != "" {
		appendLine(&content, `<font color="comment">告警标识：`+message.Key+`</font>`)
	}
	return content.String()
}

// weComColor 返回企业微信 markdown 的着色函数：已恢复用内置的 info（绿），警告用内置的 warning（显示为橙黄），
// 严重用十六进制红色。文档只列了 info、comment、warning，但实测十六进制颜色同样生效（2026-12-01）。
func weComColor(t tone) func(string) string {
	name := ""
	switch t {
	case toneResolved:
		name = "info"
	case toneCritical:
		name = colorCriticalHex
	case toneWarning:
		name = "warning"
	}
	return func(text string) string {
		if name == "" {
			return text
		}
		return `<font color="` + name + `">` + text + `</font>`
	}
}

func localizedSeverity(severity Severity) string {
	switch severity {
	case SeverityCritical:
		return "严重"
	case SeverityWarning:
		return "警告"
	case SeverityInfo:
		return "提示"
	default:
		return strings.ToUpper(string(severity))
	}
}

func appendLine(content *strings.Builder, line string) {
	if content.Len() > 0 {
		content.WriteByte('\n')
	}
	content.WriteString(line)
}
