package notification

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

type FeishuSender struct {
	client     *http.Client
	timeout    time.Duration
	webhookURL string
	secret     string
	now        func() time.Time
}

// NewFeishuSender 创建飞书发送器。secret 是机器人安全设置里“签名校验”的密钥，没有启用时留空。
func NewFeishuSender(webhookURL, secret string) (*FeishuSender, error) {
	parsed, err := url.ParseRequestURI(webhookURL)
	if err != nil || parsed.Host == "" || parsed.Scheme != "https" || parsed.User != nil || parsed.Fragment != "" || !allowedWebhookHost(ChannelTypeFeishu, parsed.Hostname()) {
		return nil, errors.New("notification: invalid Feishu webhook URL")
	}
	return newFeishuSender(webhookURL, secret, &http.Client{
		Timeout: defaultTimeout,
		// Never follow a redirect for a webhook: the redirected host could
		// receive the alert payload outside the configured trust boundary.
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	})
}

func newFeishuSender(webhookURL, secret string, client *http.Client) (*FeishuSender, error) {
	if client == nil {
		client = &http.Client{}
	} else {
		copy := *client
		client = &copy
	}
	client.Timeout = defaultTimeout
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	return &FeishuSender{client: client, timeout: defaultTimeout, webhookURL: webhookURL, secret: secret, now: time.Now}, nil
}

func (s *FeishuSender) Send(ctx context.Context, message Message) error {
	if s == nil {
		return errors.New("notification: Feishu sender is nil")
	}
	if err := message.validate(); err != nil {
		return err
	}
	request := struct {
		// 启用签名校验时带上秒级时间戳与签名；飞书要求时间戳与当前时间相差不超过 1 小时。
		Timestamp string     `json:"timestamp,omitempty"`
		Sign      string     `json:"sign,omitempty"`
		MsgType   string     `json:"msg_type"`
		Card      feishuCard `json:"card"`
	}{MsgType: "interactive", Card: renderFeishuCard(message)}
	if s.secret != "" {
		request.Timestamp = strconv.FormatInt(s.now().Unix(), 10)
		request.Sign = feishuSign(request.Timestamp, s.secret)
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return errors.New("notification: failed to encode Feishu request")
	}
	reqCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, s.webhookURL, bytes.NewReader(payload))
	if err != nil {
		return errors.New("notification: failed to create Feishu request")
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		if reqCtx.Err() != nil {
			return fmt.Errorf("notification: Feishu request failed: %w", reqCtx.Err())
		}
		return errors.New("notification: Feishu request failed")
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return errors.New("notification: failed to read Feishu response")
	}
	if len(body) > maxResponseBytes {
		return fmt.Errorf("notification: Feishu response body exceeds %d byte limit", maxResponseBytes)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("notification: Feishu returned HTTP %d", resp.StatusCode)
	}
	var result struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := json.Unmarshal(body, &result); err != nil || result.Code != 0 {
		if err != nil {
			return errors.New("notification: invalid Feishu response")
		}
		// 带上飞书给的原因（例如验签失败、关键词不符），“推送失败”事件里才看得出为什么。
		return fmt.Errorf("notification: Feishu returned code %d: %s", result.Code, truncateRunes(result.Msg, 200))
	}
	return nil
}

// feishuSign 按飞书自定义机器人“签名校验”的规则计算签名：
// 以“秒级时间戳 + 换行 + 密钥”作为 HMAC-SHA256 的 key，对空内容求摘要，再 base64。
func feishuSign(timestamp, secret string) string {
	mac := hmac.New(sha256.New, []byte(timestamp+"\n"+secret))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// feishuCard 是飞书消息卡片（卡片 JSON 1.0）。纯文本消息不能着色，所以改发卡片：标题栏用模板色区分状态，
// 正文用 plain_text，不会把告警原因里的 *、_ 等字符当成 markdown 解析。
type feishuCard struct {
	Config struct {
		WideScreenMode bool `json:"wide_screen_mode"`
	} `json:"config"`
	Header   feishuCardHeader `json:"header"`
	Elements []feishuCardDiv  `json:"elements"`
}

type feishuCardHeader struct {
	Title    feishuCardText `json:"title"`
	Template string         `json:"template,omitempty"`
}

type feishuCardDiv struct {
	Tag  string         `json:"tag"`
	Text feishuCardText `json:"text"`
}

type feishuCardText struct {
	Tag     string `json:"tag"`
	Content string `json:"content"`
}

// renderFeishuCard 的标题栏是“[级别] 标题”，模板色已恢复绿、严重红、警告黄，其余用默认色；正文依次是正文、标签和告警标识。
func renderFeishuCard(message Message) feishuCard {
	title := message.Title
	if !message.HideSeverity {
		title = strings.TrimSpace("[" + localizedSeverity(message.Severity) + "] " + message.Title)
	}
	if title == "" {
		title = "MooX"
	}
	var card feishuCard
	card.Config.WideScreenMode = true
	card.Header = feishuCardHeader{Title: feishuCardText{Tag: "plain_text", Content: title}, Template: feishuTemplate(messageTone(message))}
	var lines []string
	if message.Body != "" {
		lines = append(lines, message.Body)
	}
	if len(message.Labels) > 0 {
		keys := make([]string, 0, len(message.Labels))
		for key := range message.Labels {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		labels := make([]string, 0, len(keys))
		for _, key := range keys {
			labels = append(labels, key+"="+message.Labels[key])
		}
		lines = append(lines, strings.Join(labels, ", "))
	}
	if message.Key != "" {
		lines = append(lines, "告警标识: "+message.Key)
	}
	card.Elements = []feishuCardDiv{}
	if len(lines) > 0 {
		card.Elements = append(card.Elements, feishuCardDiv{Tag: "div", Text: feishuCardText{Tag: "plain_text", Content: strings.Join(lines, "\n")}})
	}
	return card
}

func feishuTemplate(t tone) string {
	switch t {
	case toneResolved:
		return "green"
	case toneCritical:
		return "red"
	case toneWarning:
		return "yellow"
	default:
		return ""
	}
}
