package notification

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 三种状态在各渠道的渲染金样：只给级别标签和状态词着色，其余文字不变。
var toneCases = []struct {
	name    string
	message Message
	weCom   string
	ding    string
	// feishuTemplate 是飞书卡片标题栏的模板色，feishuTitle 是标题栏文字。
	feishuTemplate string
	feishuTitle    string
}{
	{
		name:           "已恢复",
		message:        Message{Key: "s/c", Severity: SeverityInfo, Resolved: true, Title: "存储不可用", Body: "状态：已恢复（持续了 5 分钟）\n当前：正常"},
		weCom:          "**<font color=\"info\">[提示]</font> 存储不可用**\n状态：<font color=\"info\">已恢复</font>（持续了 5 分钟）\n当前：正常\n<font color=\"comment\">告警标识：s/c</font>",
		ding:           "**MooX <font color=#52C41A>[提示]</font> 存储不可用**\n\n状态：<font color=#52C41A>已恢复</font>（持续了 5 分钟）\n\n当前：正常\n\n告警标识：s/c",
		feishuTemplate: "green",
		feishuTitle:    "[提示] 存储不可用",
	},
	{
		name:           "严重",
		message:        Message{Key: "s/c", Severity: SeverityCritical, Title: "存储不可用", Body: "状态：新告警\n问题：连接失败"},
		weCom:          "**<font color=\"#F5222D\">[严重]</font> 存储不可用**\n状态：<font color=\"#F5222D\">新告警</font>\n问题：连接失败\n<font color=\"comment\">告警标识：s/c</font>",
		ding:           "**MooX <font color=#F5222D>[严重]</font> 存储不可用**\n\n状态：<font color=#F5222D>新告警</font>\n\n问题：连接失败\n\n告警标识：s/c",
		feishuTemplate: "red",
		feishuTitle:    "[严重] 存储不可用",
	},
	{
		name:           "警告",
		message:        Message{Key: "s/c", Severity: SeverityWarning, Title: "磁盘偏满", Body: "状态：仍未恢复（已持续 1 小时）\n问题：使用率 85%"},
		weCom:          "**<font color=\"warning\">[警告]</font> 磁盘偏满**\n状态：<font color=\"warning\">仍未恢复</font>（已持续 1 小时）\n问题：使用率 85%\n<font color=\"comment\">告警标识：s/c</font>",
		ding:           "**MooX <font color=#FAAD14>[警告]</font> 磁盘偏满**\n\n状态：<font color=#FAAD14>仍未恢复</font>（已持续 1 小时）\n\n问题：使用率 85%\n\n告警标识：s/c",
		feishuTemplate: "yellow",
		feishuTitle:    "[警告] 磁盘偏满",
	},
	{
		// 日报：不显示级别、没有状态行，各渠道都不着色。
		name:        "日报",
		message:     Message{Severity: SeverityInfo, HideSeverity: true, Title: "资产日报", Body: "总资产 100"},
		weCom:       "**资产日报**\n总资产 100",
		ding:        "**MooX 资产日报**\n\n总资产 100",
		feishuTitle: "资产日报",
	},
}

func TestRenderColorsByTone(t *testing.T) {
	for _, tc := range toneCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := renderMarkdown(tc.message); got != tc.weCom {
				t.Errorf("企业微信\n got: %q\nwant: %q", got, tc.weCom)
			}
			if got := renderDingTalkMarkdown(tc.message); got != tc.ding {
				t.Errorf("钉钉\n got: %q\nwant: %q", got, tc.ding)
			}
			card := renderFeishuCard(tc.message)
			if card.Header.Template != tc.feishuTemplate || card.Header.Title.Content != tc.feishuTitle {
				t.Errorf("飞书标题栏 = %+v, want template %q title %q", card.Header, tc.feishuTemplate, tc.feishuTitle)
			}
			if len(card.Elements) != 1 || card.Elements[0].Text.Tag != "plain_text" {
				t.Fatalf("飞书正文应为一段 plain_text：%+v", card.Elements)
			}
			// 飞书正文是纯文本，状态词保持原样（颜色只在标题栏）。
			if want := tc.message.Body; !strings.HasPrefix(card.Elements[0].Text.Content, want) {
				t.Errorf("飞书正文 = %q, 应以原正文开头", card.Elements[0].Text.Content)
			}
		})
	}
}

// 钉钉 markdown.title 是通知预览用的纯文本，不能带颜色标签。
func TestDingTalkTitleStaysPlain(t *testing.T) {
	if got := dingTalkTitle(toneCases[1].message); got != "MooX [严重] 存储不可用" {
		t.Fatalf("dingTalkTitle() = %q", got)
	}
}

// 正文不以“状态：”开头时原样返回；状态词到“（”或行尾为止。
func TestColorStatus(t *testing.T) {
	wrap := func(s string) string { return "<" + s + ">" }
	for body, want := range map[string]string{
		"状态：已恢复":           "状态：<已恢复>",
		"状态：已恢复（持续了 1 分钟）": "状态：<已恢复>（持续了 1 分钟）",
		"状态：新告警\n问题：x":     "状态：<新告警>\n问题：x",
		"状态：\n问题：x":        "状态：\n问题：x",
		"静默期间仍未恢复：":        "静默期间仍未恢复：",
	} {
		if got := colorStatus(body, wrap); got != want {
			t.Errorf("colorStatus(%q) = %q, want %q", body, got, want)
		}
	}
}

// 通用 Webhook 不支持颜色：body 原样发出，不带任何着色标签，也不多出字段。
func TestWebhookBodyHasNoColor(t *testing.T) {
	var raw []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	sender, err := newWebhookSender(server.URL, "", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	message := toneCases[0].message
	if err := sender.Send(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got["body"] != message.Body || strings.Contains(string(raw), "<font") || got["resolved"] != nil {
		t.Fatalf("webhook payload = %s", raw)
	}
}
