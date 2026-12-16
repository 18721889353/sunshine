package metrics

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// TestMaskWebhookURL 遮蔽 key
func TestMaskWebhookURL(t *testing.T) {
	u := "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=abc123def456"
	got := MaskWebhookURL(u)
	if got == u {
		t.Error("key 应被遮蔽")
	}
	if !contains(got, "key=***") {
		t.Errorf("应含 key=***, got %s", got)
	}
	if contains(got, "abc123def456") {
		t.Error("原始 key 不应出现")
	}
}

// TestRedactWebhookError 错误脱敏
func TestRedactWebhookError(t *testing.T) {
	u := "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=SECRET"
	err := errFakeWebhook("post to " + u + " failed")
	got := RedactWebhookError(err, u)
	if contains(got, "SECRET") {
		t.Errorf("错误信息不应含 key: %s", got)
	}
}

// TestPushPartial_NotBlockingRest 部分条目失败不中断其余条目（避免重试重复推送）。
func TestPushPartial_NotBlockingRest(t *testing.T) {
	var got int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			Text struct {
				Content string `json:"content"`
			} `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&p)
		if p.Text.Content == "" {
			t.Error("content 不应为空")
		}
		got++
		if got == 1 {
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
			return
		}
		// 第2条被企微限频
		_, _ = w.Write([]byte(`{"errcode":45009,"errmsg":"api freq out of limit"}`))
	}))
	defer srv.Close()

	// 足够长触发拆分（>1800 字节）
	long := strings.Repeat("指标行内容较长一些以触发拆分\n", 200)
	err := PushToWebhookWithMentions(context.Background(), srv.URL, long, nil)
	if err == nil {
		t.Fatal("部分失败应返回错误")
	}
	if !errors.Is(err, ErrPartialPush) {
		t.Errorf("部分失败应标记 ErrPartialPush, got %v", err)
	}
	if got < 2 {
		t.Errorf("第1条失败后不应中断，应继续推后续条目, got %d 次请求", got)
	}
}

// TestPushPartial_AllFail 全部失败返回原 error（不标记 ErrPartialPush）。
func TestPushPartial_AllFail(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"errcode":45009,"errmsg":"api freq out of limit"}`))
	}))
	defer srv.Close()
	long := strings.Repeat("指标行内容较长一些以触发拆分\n", 200)
	err := PushToWebhookWithMentions(context.Background(), srv.URL, long, nil)
	if err == nil {
		t.Fatal("全部失败应返回错误")
	}
	if errors.Is(err, ErrPartialPush) {
		t.Error("全部失败不应标记 ErrPartialPush")
	}
}

// TestPushPartial_MentionsSurviveTailFailure 拆条推送时 @ 必须挂在第一条：
// 企微限频（20 条/分钟）下尾部条目更容易失败，若 @ 只挂最后一条，
// 尾部失败会让 @all 完全失效——消息进了群但值班人收不到提醒。
// 修复前：@ 挂最后一条且该条失败 → 第一条请求无 mentioned_list → 本测试 FAIL。
func TestPushPartial_MentionsSurviveTailFailure(t *testing.T) {
	var mu sync.Mutex
	var mentionCounts []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p struct {
			Text struct {
				MentionedList []string `json:"mentioned_list"`
			} `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&p)
		mu.Lock()
		mentionCounts = append(mentionCounts, len(p.Text.MentionedList))
		n := len(mentionCounts)
		mu.Unlock()
		if n == 1 {
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
			return
		}
		// 后续条目被企微限频
		_, _ = w.Write([]byte(`{"errcode":45009,"errmsg":"api freq out of limit"}`))
	}))
	defer srv.Close()

	long := strings.Repeat("指标行内容较长一些以触发拆分\n", 200)
	err := PushToWebhookWithMentions(context.Background(), srv.URL, long, []string{"@all"})
	if err == nil || !errors.Is(err, ErrPartialPush) {
		t.Fatalf("应部分送达, got %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(mentionCounts) < 2 {
		t.Fatalf("应触发拆条, got %d 条", len(mentionCounts))
	}
	if mentionCounts[0] == 0 {
		t.Error("第一条应带 mentioned_list，否则尾部失败时 @ 完全失效")
	}
	// 只 @ 一次，不能每条都 @（刷屏）
	total := 0
	for _, c := range mentionCounts {
		total += c
	}
	if total != 1 {
		t.Errorf("全程只能 @ 一次, got %d", total)
	}
}

// TestTruncateUTF8 字节截断保留完整字符
func TestTruncateUTF8(t *testing.T) {
	// 3 字节中文
	s := "中文中文中文"
	got := truncateUTF8(s, 4) // 4 字节 = 1 个中文字 + 1 字节（不完整）
	// 应退到字符边界
	for _, r := range got {
		_ = r
	}
	if len(got) > 6 { // 1 字符(3B) + 省略号(3B)
		t.Errorf("截断过长: %q (%d bytes)", got, len(got))
	}
	// 不超长不截断
	if truncateUTF8("abc", 10) != "abc" {
		t.Error("不超长应原样")
	}
}

// TestIsWeComWebhookHost 域名判断（精确匹配，防后缀伪装绕过）
func TestIsWeComWebhookHost(t *testing.T) {
	for _, host := range []string{
		"qyapi.weixin.qq.com",
		"QYAPI.WEIXIN.QQ.COM",     // 大小写不敏感
		"qyapi.weixin.qq.com.",    // FQDN 尾点
		"sub.qyapi.weixin.qq.com", // 标准子域
	} {
		if !IsWeComWebhookHost(host) {
			t.Errorf("企微域名应识别: %s", host)
		}
	}
	// 变异守护：这些 host 都含 "qyapi.weixin.qq.com" 子串，但都不是企微域名。
	// 如果实现退化回 strings.Contains，本测试立即失败。
	for _, host := range []string{
		"evil.com",
		"qyapi.weixin.qq.com.evil.com", // 后缀伪装
		"evil-qyapi.weixin.qq.com",     // 前缀伪装
		"qyapi.weixin.qq.com@evil.com", // userinfo 伪装
		"notqyapi.weixin.qq.com",       // 前缀粘连
	} {
		if IsWeComWebhookHost(host) {
			t.Errorf("外部域名不应识别（含子串不等于企微域名）: %s", host)
		}
	}
}

type fakeErr string

func (e fakeErr) Error() string     { return string(e) }
func errFakeWebhook(s string) error { return fakeErr(s) }

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	})()
}

// TestTruncateUTF8_Budget 截断后总字节数不得超过 maxBytes（省略号预留）
func TestTruncateUTF8_Budget(t *testing.T) {
	s := strings.Repeat("中", 1000) // 3000 字节
	for _, max := range []int{1800, 100, 10, 4} {
		got := truncateUTF8(s, max)
		if len(got) > max {
			t.Errorf("max=%d, 截断后 %d 字节超限: %q", max, len(got), got)
		}
	}
}
