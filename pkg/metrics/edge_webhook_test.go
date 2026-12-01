package metrics

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// ============ Webhook 路由边界 ============

func TestWebhookRoute_MatchesAllBoundaries(t *testing.T) {
	tests := []struct {
		name       string
		route      WebhookRoute
		reportType string
		level      DiagnosisLevel
		want       bool
	}{
		{"完全匹配", WebhookRoute{Types: []string{"alert"}, Levels: []string{"critical"}, Urls: []string{"u"}}, "alert", DiagnosisCritical, true},
		{"类型不匹配", WebhookRoute{Types: []string{"alert"}, Levels: []string{"critical"}, Urls: []string{"u"}}, "periodic", DiagnosisCritical, false},
		{"级别不匹配", WebhookRoute{Types: []string{"alert"}, Levels: []string{"critical"}, Urls: []string{"u"}}, "alert", DiagnosisWarn, false},
		{"空URL不命中", WebhookRoute{Types: []string{"alert"}, Levels: []string{"critical"}, Urls: nil}, "alert", DiagnosisCritical, false},
		{"空Types=不限类型", WebhookRoute{Levels: []string{"warn"}, Urls: []string{"u"}}, "periodic", DiagnosisWarn, true},
		{"空Levels=不限级别", WebhookRoute{Types: []string{"periodic"}, Urls: []string{"u"}}, "periodic", DiagnosisOK, true},
		{"OK级别能匹配", WebhookRoute{Types: []string{"periodic"}, Levels: []string{"ok"}, Urls: []string{"u"}}, "periodic", DiagnosisOK, true},
		{"大小写敏感级别", WebhookRoute{Types: []string{"alert"}, Levels: []string{"CRITICAL"}, Urls: []string{"u"}}, "alert", DiagnosisCritical, false},
		{"空路由", WebhookRoute{}, "alert", DiagnosisCritical, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.route.matches(tt.reportType, tt.level); got != tt.want {
				t.Errorf("matches=%v want %v", got, tt.want)
			}
		})
	}
}

func TestLevelKey_AllLevels(t *testing.T) {
	tests := []struct {
		level DiagnosisLevel
		want  string
	}{
		{DiagnosisOK, "ok"},
		{DiagnosisWarn, "warn"},
		{DiagnosisCritical, "critical"},
	}
	for _, tt := range tests {
		if got := levelKey(tt.level); got != tt.want {
			t.Errorf("levelKey(%v)=%q want %q", tt.level, got, tt.want)
		}
	}
}

// ============ 真实 HTTP 推送边界 ============

func TestPushToWebhook_AllBoundaries(t *testing.T) {
	var received atomic.Int32
	var lastBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		buf := make([]byte, 4096)
		n, _ := r.Body.Read(buf)
		lastBody = string(buf[:n])
		w.WriteHeader(http.StatusOK)
		w.Write([]byte(`{"errcode":0}`))
	}))
	defer srv.Close()

	tests := []struct {
		name   string
		url    string
		text   string
		level  DiagnosisLevel
		wantOK bool
	}{
		{"正常推送", srv.URL, "测试消息", DiagnosisWarn, true},
		{"空URL", "", "测试消息", DiagnosisWarn, false},
		{"非法URL", "://bad", "测试消息", DiagnosisWarn, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := received.Load()
			err := PushToWebhook(context.Background(), tt.url, tt.text)
			if (err == nil) != tt.wantOK {
				t.Errorf("err=%v wantOK=%v", err, tt.wantOK)
			}
			if tt.wantOK && received.Load() != before+1 {
				t.Errorf("收到 %d 次推送, want %d", received.Load()-before, 1)
			}
		})
	}
	if !strings.Contains(lastBody, "测试消息") {
		t.Errorf("推送内容缺失: %q", lastBody)
	}
}

func TestPushToWebhook_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		w.Write([]byte(`{"errcode":1,"errmsg":"server error"}`))
	}))
	defer srv.Close()
	err := PushToWebhook(context.Background(), srv.URL, "test")
	if err == nil {
		t.Error("服务端500应返回error（触发重试）")
	}
}

func TestPushToWebhook_Timeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(10 * time.Second) // 超过 webhookTimeout
	}))
	defer srv.Close()
	start := time.Now()
	err := PushToWebhook(context.Background(), srv.URL, "test")
	if err == nil {
		t.Error("超时应返回error")
	}
	if time.Since(start) > 8*time.Second {
		t.Error("超时未及时返回（会阻塞关停）")
	}
}

// ============ 占位 key 边界 ============

func TestPlaceholderKey_AllBoundaries(t *testing.T) {
	tests := []struct {
		name string
		url  string
		want bool
	}{
		{"非占位key(假UUID)", "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=00000000-0000-4000-8000-000000000000", false},
		{"缺key", "https://qyapi.weixin.qq.com/cgi-bin/webhook/send", true},
		{"REPLACE占位", "https://x/hook?key=REPLACE_ME", true},
		{"YOUR占位", "https://x/hook?key=YOUR_KEY", true},
		{"EXAMPLE占位", "https://x/hook?key=example-key", true},
		{"PLACEHOLDER", "https://x/hook?key=PLACEHOLDER", true},
		{"CHANGE_ME", "https://x/hook?key=CHANGE_ME", true},
		{"小写replace", "https://x/hook?key=replace-me", true},
		{"空URL", "", true},
		{"非法URL(由extractWebhookHost拦截)", "://bad", false},
		{"key含replace子串真实key", "https://x/hook?key=abc_replace_def", true}, // 保守判定
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isPlaceholderWebhookKey(tt.url); got != tt.want {
				t.Errorf("isPlaceholder(%q)=%v want %v", tt.url, got, tt.want)
			}
		})
	}
}

// ============ 首推/恢复边界 ============

func TestRouteMatch_FirstPushAndRecovery(t *testing.T) {
	r := &Reporter{routes: []WebhookRoute{
		{Types: []string{"periodic"}, Urls: []string{"u1"}},
		{Types: []string{"alert"}, Levels: []string{"warn", "critical"}, Urls: []string{"u2"}},
	}}
	tests := []struct {
		name       string
		reportType string
		level      DiagnosisLevel
		wantURL    string
		wantMatch  bool
	}{
		{"首推健康-周期路由", "periodic", DiagnosisOK, "u1", true},
		{"告警critical-alert路由", "alert", DiagnosisCritical, "u2", true},
		{"告警warn-alert路由", "alert", DiagnosisWarn, "u2", true},
		{"告警ok-无路由", "alert", DiagnosisOK, "", false},
		{"周期critical-命中周期路由", "periodic", DiagnosisCritical, "u1", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			route, ok := r.matchRoute(tt.reportType, tt.level)
			if ok != tt.wantMatch {
				t.Fatalf("match=%v want %v", ok, tt.wantMatch)
			}
			if ok && route.Urls[0] != tt.wantURL {
				t.Errorf("url=%q want %q", route.Urls[0], tt.wantURL)
			}
		})
	}
}
