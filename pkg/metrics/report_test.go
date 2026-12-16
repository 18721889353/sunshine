package metrics

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/collectors"
)

// resetReporterForTest 测试隔离：StopReporter 清理全局实例，避免测试间相互污染。
// 必须在操作 reportInstance 的测试首尾调用。
func resetReporterForTest() {
	StopReporter()
}

// TestStartReporter_NoWebhook webhook 留空 no-op（不 panic，不启动）
func TestStartReporter_NoWebhook(t *testing.T) {
	resetReporterForTest()
	defer resetReporterForTest()

	StartReporter(60)
	reportMu.Lock()
	inst := reportInstance
	reportMu.Unlock()
	if inst != nil {
		t.Error("webhook 空不应启动")
	}
}

// TestStartReporter_Idempotent 幂等：重复启动只生效一次。
//
// 必须用本地 httptest webhook——之前用真实企微 URL，run() 启动后立即
// pushReportOnce() 会向 qyapi.weixin.qq.com 发真实请求（CI 断网即失败、
// 污染生产系统、留下 errcode 报错）。本地 server 完全隔离外网依赖。
func TestStartReporter_Idempotent(t *testing.T) {
	resetReporterForTest()
	defer resetReporterForTest()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()

	StartReporter(60, WithWebhookRoutes([]WebhookRoute{{Urls: []string{srv.URL}}}))
	reportMu.Lock()
	first := reportInstance
	reportMu.Unlock()
	if first == nil {
		t.Fatal("应启动")
	}
	StartReporter(60, WithWebhookRoutes([]WebhookRoute{{Urls: []string{srv.URL + "/different"}}}))
	reportMu.Lock()
	second := reportInstance
	reportMu.Unlock()
	if second != first {
		t.Error("重复启动应幂等（同一实例）")
	}
}

// TestReporter_WindowDelta 采集→差分流程
func TestReporter_WindowDelta(t *testing.T) {
	r := &Reporter{interval: time.Second}
	call := 0
	r.gatherFn = func() (*MetricSnapshot, error) {
		call++
		s := NewMetricSnapshot()
		// 每次采集累计 +100
		s.Durations["redis_operation_duration_seconds"] = &DurationAgg{
			Count: uint64(call * 100), Result: map[string]uint64{"ok": uint64(call * 100)},
		}
		return s, nil
	}
	// 首采
	cur1, _ := r.gatherFast()
	// 窗口差分（prev=nil → 全量）
	d1 := WindowDeltaMetric(nil, cur1)
	if d1.Durations["redis_operation_duration_seconds"].Count != 100 {
		t.Errorf("首窗应 100, got %d", d1.Durations["redis_operation_duration_seconds"].Count)
	}
	// 第二次采集，差分
	r.prev = cur1
	cur2, _ := r.gatherFast()
	d2 := WindowDeltaMetric(r.prev, cur2)
	if d2.Durations["redis_operation_duration_seconds"].Count != 100 {
		t.Errorf("窗口增量应 100, got %d", d2.Durations["redis_operation_duration_seconds"].Count)
	}
}

// TestReporter_PushFailureKeepsState 推送失败不推进 prev（现场保留）。
// 用本地 httptest 返回 errcode!=0 模拟企微拒绝——不依赖外网（CI 断网照样跑）。
func TestReporter_PushFailureKeepsState(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errcode":93000,"errmsg":"invalid webhook"}`))
	}))
	defer srv.Close()

	r := &Reporter{
		interval: time.Second,
		routes:   []WebhookRoute{{Urls: []string{srv.URL}}},
		done:     make(chan struct{}),
	}
	// 注入采集
	r.gatherFn = func() (*MetricSnapshot, error) {
		s := NewMetricSnapshot()
		s.Durations["x_duration_seconds"] = &DurationAgg{Count: 100}
		return s, nil
	}
	// 推送到返回 errcode!=0 的本地 server → 失败
	r.pushReportOnce()
	// 周期报告基准不应推进（仍零值）——失败必须保留现场供下轮重试
	if r.prevPeriodic != nil {
		t.Error("推送失败 prevPeriodic 不应推进")
	}
	if !r.lastPeriodicAt.IsZero() {
		t.Error("推送失败 lastPeriodicAt 不应更新")
	}
}

// TestExtractWebhookHost host 提取
func TestExtractWebhookHost(t *testing.T) {
	cases := []struct {
		in   string
		want string
		err  bool
	}{
		{"https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=x", "qyapi.weixin.qq.com", false},
		{"https://evil.com/x", "evil.com", false},
		{"https://QYAPI.Weixin.QQ.COM:443/x", "qyapi.weixin.qq.com", false},       // 大写+端口归一
		{"https://user:pass@qyapi.weixin.qq.com/x", "qyapi.weixin.qq.com", false}, // userinfo
		{"no-scheme", "", true},
		{"ftp://qyapi.weixin.qq.com/x", "", true}, // 非法 scheme
		{"https:///no-host", "", true},            // 缺 host
	}
	for _, c := range cases {
		got, err := extractWebhookHost(c.in)
		if (err != nil) != c.err {
			t.Errorf("extractWebhookHost(%q) err=%v, want err=%v", c.in, err, c.err)
			continue
		}
		if got != c.want {
			t.Errorf("extractWebhookHost(%q)=%q, want %q", c.in, got, c.want)
		}
	}
}

// TestIsWeComWebhookHost_PortAndCase 端口/大写归一后仍识别为企微域名
func TestIsWeComWebhookHost_PortAndCase(t *testing.T) {
	host, err := extractWebhookHost("https://QYAPI.Weixin.QQ.COM:8443/x")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !IsWeComWebhookHost(host) {
		t.Errorf("归一后的 host 应识别为企微: %q", host)
	}
}

// errFake 复用（webhook_test 已定义 errFakeWebhook，此处独立）
var errGatherFake = errors.New("gather failed")

// TestLogGatherError_NoPanic 日志限流 helper 幂等安全（并发下不 panic）
func TestLogGatherError_NoPanic(t *testing.T) {
	// 重置状态隔离测试
	gatherLogMu.Lock()
	gatherLogLastAt = time.Time{}
	gatherLogSkipped = 0
	gatherLogMu.Unlock()
	for i := 0; i < 5; i++ {
		logGatherError("test", errors.New("fake"))
	}
	gatherLogMu.Lock()
	skipped := gatherLogSkipped
	gatherLogMu.Unlock()
	if skipped != 4 {
		t.Errorf("5 次调用应抑制 4 次, got %d", skipped)
	}
}

// TestReporterSelfMetrics 自监控指标必须进 Fast Registry 且埋点正确。
// 大厂标准：监控系统自身故障（webhook 持续失败）必须能被 Prometheus 告警，
// 否则运维分不清"群里没消息"是业务正常还是报告器挂了。
func TestReporterSelfMetrics(t *testing.T) {
	// 埋点：一次失败 + 一次成功
	observeReporterPush(errors.New("fake"))
	observeReporterPush(nil)

	fams, err := Default().GatherFast()
	if err != nil {
		t.Fatalf("gather fast: %v", err)
	}
	got := map[string]bool{}
	for _, f := range fams {
		got[f.GetName()] = true
	}
	for _, n := range []string{"metrics_reporter_push_total", "metrics_reporter_last_push_timestamp_seconds"} {
		if !got[n] {
			t.Errorf("%s 应进 Fast Registry（自监控必须可巡检）", n)
		}
	}

	// 校验 push_total 的 result label 有 ok 与 error 两类样本
	for _, f := range fams {
		if f.GetName() != "metrics_reporter_push_total" {
			continue
		}
		results := map[string]bool{}
		for _, m := range f.Metric {
			for _, l := range m.Label {
				if l.GetName() == "result" {
					results[l.GetValue()] = true
				}
			}
		}
		if !results["ok"] || !results["error"] {
			t.Errorf("push_total 应有 ok/error 两类, got %v", results)
		}
	}
}

// TestReporter_Diagnose_Hook Hook 三态：生效、nil 回落、panic 保护。
func TestReporter_Diagnose_Hook(t *testing.T) {
	s := NewMetricSnapshot()

	// 1. hook 生效：返回定制诊断
	r := &Reporter{thresholds: DiagnosisThresholds{}, hook: func(*MetricSnapshot, DiagnosisThresholds) *Diagnosis {
		return &Diagnosis{Level: DiagnosisCritical, Code: "biz:502", Desc: "下游异常", Evidence: []string{"502=9"}}
	}}
	d := r.diagnose(s)
	if d.Code != "biz:502" || len(d.Evidence) != 1 {
		t.Errorf("hook 应生效, got %+v", d)
	}

	// 2. nil 回落：走框架通用诊断（无样本 → OK）
	r2 := &Reporter{thresholds: DiagnosisThresholds{}, hook: func(*MetricSnapshot, DiagnosisThresholds) *Diagnosis {
		return nil
	}}
	if d := r2.diagnose(s); d.Level != DiagnosisOK {
		t.Errorf("nil hook 应回落通用诊断, got %+v", d)
	}

	// 3. panic 保护：hook panic 不打挂报告链，回落通用诊断
	r3 := &Reporter{thresholds: DiagnosisThresholds{}, hook: func(*MetricSnapshot, DiagnosisThresholds) *Diagnosis {
		panic("hook bug")
	}}
	if d := r3.diagnose(s); d.Level != DiagnosisOK {
		t.Errorf("panic 应保护并回落, got %+v", d)
	}

	// 4. 无 hook：直接通用诊断
	r4 := &Reporter{thresholds: DiagnosisThresholds{}}
	if d := r4.diagnose(s); d.Level != DiagnosisOK {
		t.Errorf("无 hook 应走通用诊断, got %+v", d)
	}
}

// TestReporter_GatherPeriodic_HasRuntime 周期报告读 Default（含 go_* 运行时），
// 快速巡检读 Fast（无 go_*，避免 STW）——两节奏采集源必须分离，
// 否则周期报告丢 goroutine/内存（能力退化，对齐旧版报告器的守护）。
func TestReporter_GatherPeriodic_HasRuntime(t *testing.T) {
	// 注册 GoCollector 到 Default only（与框架 gRPC server 同款）
	// GoCollector 无状态、重复注册幂等（AlreadyRegistered 被忽略），无需清理
	MustRegisterDefaultOnly(collectors.NewGoCollector())

	r := &Reporter{}
	periodic, err := r.gatherPeriodic()
	if err != nil {
		t.Fatalf("gatherPeriodic: %v", err)
	}
	if _, ok := periodic.Gauges["go_goroutines"]; !ok {
		t.Errorf("周期报告应含 go_goroutines（运维依赖）, got gauges keys: %v", keysOf(periodic.Gauges))
	}

	fast, err := r.gatherFast()
	if err != nil {
		t.Fatalf("gatherFast: %v", err)
	}
	if _, ok := fast.Gauges["go_goroutines"]; ok {
		t.Errorf("快速巡检不应含 go_goroutines（避免 STW）")
	}
}

func keysOf(m map[string]map[string]float64) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// TestValidateThresholds_Reversed 部分覆盖导致 warn >= critical 时必须留 WARN。
// 场景：只设 P99Warn=10s，critical 回落默认 5s → 级别静默反转。
func TestValidateThresholds_Reversed(t *testing.T) {
	th := DiagnosisThresholds{P99Warn: 10}.normalize()
	if th.P99Warn <= th.P99Critical {
		t.Fatalf("前置条件：部分覆盖应造成反转, warn=%v critical=%v", th.P99Warn, th.P99Critical)
	}
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)
	validateThresholds(th)
	if !strings.Contains(buf.String(), "P99 阈值 warn") || !strings.Contains(buf.String(), "WARN") {
		t.Errorf("反转阈值应留 WARN, got %q", buf.String())
	}
	// 正常阈值不应告警
	buf.Reset()
	validateThresholds(DefaultDiagnosisThresholds())
	if buf.Len() != 0 {
		t.Errorf("正常阈值不应告警, got %q", buf.String())
	}
}

// TestStartReporter_IntervalClamp intervalSec 超大（误填毫秒等）必须钳到上限，
// 不能让 time.Duration 溢出导致 ticker 静默或兜底成 60s。
func TestStartReporter_IntervalClamp(t *testing.T) {
	// 先注册 srv.Close 再注册 resetReporter：LIFO 下先停 reporter 再关 server，
	// 避免 run() 的首推打到已关闭的 server 产生 WARN 噪声。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()
	resetReporterForTest()
	defer resetReporterForTest()

	// 超大值：fmt 中 int 上限（9223372036854775807）会导致 time.Duration*Second 溢出
	StartReporter(int(^uint(0)>>1), WithWebhookRoutes([]WebhookRoute{{Urls: []string{srv.URL}}}))
	reportMu.Lock()
	inst := reportInstance
	reportMu.Unlock()
	if inst == nil {
		t.Fatal("应启动")
	}
	if inst.interval != maxReportInterval {
		t.Errorf("超大 intervalSec 应钳到 %v, got %v", maxReportInterval, inst.interval)
	}
}

// TestValidateThresholds_Range 绝对值越界必须留 WARN：
// 错误率 >1 或 P99 非有限数会让告警永不触发（静默失效）。
func TestValidateThresholds_Range(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	validateThresholds(DiagnosisThresholds{ErrRateWarn: 2}.normalize())
	if !strings.Contains(buf.String(), "错误率阈值应 0~1") {
		t.Errorf("错误率 >1 应告警, got %q", buf.String())
	}
	buf.Reset()

	validateThresholds(DiagnosisThresholds{P99Warn: math.Inf(1)}.normalize())
	if !strings.Contains(buf.String(), "P99 阈值非有限数") {
		t.Errorf("P99=Inf 应告警, got %q", buf.String())
	}
	buf.Reset()

	validateThresholds(DiagnosisThresholds{P99Warn: 1}.normalize())
	if buf.Len() != 0 {
		t.Errorf("正常阈值不应告警, got %q", buf.String())
	}
}

// TestStopReporter_CancelsInflightPush Stop 应 cancel 在途 webhook 请求，
// 不必等满 5s webhookTimeout——用慢 server（sleep 10s）验证 Stop 快速返回。
func TestStopReporter_CancelsInflightPush(t *testing.T) {
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case started <- struct{}{}:
		default:
		}
		// 模拟 webhook 挂起，但客户端断开（Stop cancel）时立即退出——
		// 否则 httptest 的 Close 会等 handler 挂起窗口（2s，窗口留够 Stop<3s 断言的区分度）
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	resetReporterForTest()
	StartReporter(60, WithWebhookRoutes([]WebhookRoute{{Urls: []string{srv.URL}}}))

	// 等 push 到达 server（在途）
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("push 未到达 webhook server")
	}

	// Stop 应因 ctx cancel 快速返回，而非等满 10s sleep / 5s timeout
	done := make(chan struct{})
	go func() {
		StopReporter()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("StopReporter 应取消在途 push 快速返回（>3s 说明未感知 ctx cancel）")
	}
	// 强制断开服务端连接，让 handler 立即退出——
	// 否则 httptest.Close 会等 handler 的 10s 挂起窗口（客户端 cancel 后
	// r.Context() 在 Windows 下可能未及时感知）
	srv.CloseClientConnections()
}

// TestWebhookRoute_Matches 路由匹配：types/levels 空=不限，顺序先命中先生效。
func TestWebhookRoute_Matches(t *testing.T) {
	tests := []struct {
		name    string
		route   WebhookRoute
		repType string
		level   DiagnosisLevel
		want    bool
	}{
		{"types 命中", WebhookRoute{Types: []string{"alert"}, Urls: []string{"u"}}, "alert", DiagnosisWarn, true},
		{"types 不命中", WebhookRoute{Types: []string{"periodic"}, Urls: []string{"u"}}, "alert", DiagnosisWarn, false},
		{"levels 命中", WebhookRoute{Levels: []string{"critical"}, Urls: []string{"u"}}, "alert", DiagnosisCritical, true},
		{"levels 不命中", WebhookRoute{Levels: []string{"critical"}, Urls: []string{"u"}}, "alert", DiagnosisWarn, false},
		{"空条件不限", WebhookRoute{Urls: []string{"u"}}, "periodic", DiagnosisOK, true},
		{"无 urls 不命中", WebhookRoute{Types: []string{"alert"}}, "alert", DiagnosisWarn, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.route.matches(tt.repType, tt.level); got != tt.want {
				t.Errorf("matches(%s, %s) = %v, want %v", tt.repType, tt.level, got, tt.want)
			}
		})
	}
}

// TestReporter_PushRoutes 分群推送：周期报告走体检群、告警走值班群+@人。
func TestReporter_PushRoutes(t *testing.T) {
	var periodicHits, alertHits int
	var alertMentions []string
	periodicSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		periodicHits++
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer periodicSrv.Close()
	alertSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		alertHits++
		var payload struct {
			Text struct {
				MentionedList []string `json:"mentioned_list"`
			} `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		alertMentions = payload.Text.MentionedList
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer alertSrv.Close()

	r := &Reporter{
		routes: []WebhookRoute{
			{Types: []string{"periodic"}, Urls: []string{periodicSrv.URL}},
			{Types: []string{"alert"}, Levels: []string{"warn", "critical"},
				Urls: []string{alertSrv.URL}, Mentions: []string{"zhangsan", "@all"}},
		},
	}

	if err := r.push("体检", "periodic", DiagnosisOK); err != nil {
		t.Fatalf("周期推送失败: %v", err)
	}
	if err := r.push("告警", "alert", DiagnosisCritical); err != nil {
		t.Fatalf("告警推送失败: %v", err)
	}
	if periodicHits != 1 || alertHits != 1 {
		t.Errorf("路由错误: periodic=%d alert=%d, want 1/1", periodicHits, alertHits)
	}
	if len(alertMentions) != 2 || alertMentions[0] != "zhangsan" || alertMentions[1] != "@all" {
		t.Errorf("告警 @ 人错误: %v", alertMentions)
	}
}

// TestReporter_PushNoMatch 周期报告无匹配路由属配置选择，跳过且不报错。
// 告警(alert)无路由不能静默吞掉，见 TestReporter_AlertNoRouteNotSwallowed。
func TestReporter_PushNoMatch(t *testing.T) {
	r := &Reporter{routes: []WebhookRoute{{Types: []string{"alert"}, Urls: []string{"http://x"}}}}
	if err := r.push("体检", ReportTypePeriodic, DiagnosisOK); err != nil {
		t.Errorf("周期报告无匹配路由应跳过（nil），got %v", err)
	}
}

// TestPushToWebhookWithMentions_nil 无 @ 人时 payload 与旧版一致（无 mentioned_list 字段）。
func TestPushToWebhookWithMentions_nil(t *testing.T) {
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()

	if err := PushToWebhookWithMentions(context.Background(), srv.URL, "hello", nil); err != nil {
		t.Fatalf("push: %v", err)
	}
	if strings.Contains(string(body), "mentioned_list") {
		t.Errorf("无 @ 人时不应有 mentioned_list 字段: %s", body)
	}
}

// TestValidateThresholds_NegativeAndNaN 负值/NaN 必须留 WARN（防刷屏与静默失效）。
func TestValidateThresholds_NegativeAndNaN(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	validateRawThresholds(DiagnosisThresholds{ErrRateWarn: -0.1})
	if !strings.Contains(buf.String(), "非有限数或负数") {
		t.Errorf("负错误率阈值应告警, got %q", buf.String())
	}
	buf.Reset()

	validateRawThresholds(DiagnosisThresholds{P99Warn: math.NaN()})
	if !strings.Contains(buf.String(), "非有限数或负数") {
		t.Errorf("NaN P99 阈值应告警, got %q", buf.String())
	}
	buf.Reset()

	// 零值（未配置）合法，不应告警
	validateRawThresholds(DiagnosisThresholds{})
	if buf.Len() != 0 {
		t.Errorf("零值配置不应告警, got %q", buf.String())
	}
}

// TestIsPlaceholderWebhookKey 生产就绪守卫：占位 key / 缺 key 必须被识别，真实 key 不误判。
func TestIsPlaceholderWebhookKey(t *testing.T) {
	cases := []struct {
		url  string
		want bool
	}{
		{"https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=REPLACE_WITH_YOUR_WEBHOOK_KEY", true},
		{"https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=YOUR_KEY", true},
		{"https://qyapi.weixin.qq.com/cgi-bin/webhook/send", true}, // 缺 key
		{"https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=693a91f6-7abc-4bd4-b7d1-1234567890ab", false},
		{"http://127.0.0.1:8080/hook?key=local-test-key", false},
	}
	for _, c := range cases {
		if got := isPlaceholderWebhookKey(c.url); got != c.want {
			t.Errorf("%q: got %v, want %v", c.url, got, c.want)
		}
	}
}

// TestExtractWebhookHost_NoKeyLeak URL 解析错误不能把原始 URL（含 key）带进日志。
func TestExtractWebhookHost_NoKeyLeak(t *testing.T) {
	const secret = "SUPER_SECRET_WEBHOOK_KEY_12345"
	badURL := "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=" + secret + "\x00invalid"

	_, err := extractWebhookHost(badURL)
	if err == nil {
		t.Fatal("非法 URL 应返回错误")
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "key=") {
		t.Errorf("错误信息不能含 webhook key（会泄露进日志）, got %q", err.Error())
	}
}

// TestReporter_FastCheckAlertHasRuntime 即时告警必须带 goroutine/堆内存上下文——
// GatherFast 不含 runtime，曾实测告警报告缺这两行，值班人失去关键上下文。
func TestReporter_FastCheckAlertHasRuntime(t *testing.T) {
	r := &Reporter{}
	// 模拟周期采集缓存了 runtime
	periodic := NewMetricSnapshot()
	periodic.Gauges["go_goroutines"] = map[string]float64{"": 1681}
	periodic.Gauges["go_memstats_alloc_bytes"] = map[string]float64{"": 64 * 1024 * 1024}
	r.cacheRuntime(periodic)

	// fastCheck 采集（无 runtime）
	fast := NewMetricSnapshot()
	fast.Gauges["redis_pool_total_conns"] = map[string]float64{"pool=default": 21}
	r.mergeRuntime(fast)

	if _, ok := fast.Gauges["go_goroutines"]; !ok {
		t.Error("fastCheck 应补上 go_goroutines")
	}
	if _, ok := fast.Gauges["go_memstats_alloc_bytes"]; !ok {
		t.Error("fastCheck 应补上 go_memstats_alloc_bytes")
	}
	// 已有指标不被覆盖
	if v := fast.Gauges["redis_pool_total_conns"]["pool=default"]; v != 21 {
		t.Errorf("已有指标被覆盖: %v", v)
	}
}

// TestReporter_FirstPushInitializesLastCode 首推必须初始化 lastCode，
// 否则 fastCheck 首次跑 lastCode="" != code 会重复推送与首推相同内容
// （实测 9:49:06 首推 + 9:49:11 重复告警）。
//
// 【必须走生产代码】旧版把 pushReportOnce 的初始化逻辑在测试里重写一遍再断言，
// 属于永远 PASS 的假测试——把首推的 lastCode 初始化删掉它照样绿。
func TestReporter_FirstPushInitializesLastCode(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hits++
		_, _ = io.ReadAll(req.Body)
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()

	rep := &Reporter{
		interval:   time.Minute,
		instance:   "test-host",
		routes:     []WebhookRoute{{Urls: []string{srv.URL}}},
		thresholds: DiagnosisThresholds{GaugeAbove: map[string]float64{"go_goroutines": 100}},
	}
	rep.gatherFn = func() (*MetricSnapshot, error) {
		s := NewMetricSnapshot()
		s.Gauges["go_goroutines"] = map[string]float64{"": 500}
		return s, nil
	}
	rep.pushReportOnce()
	if rep.lastCode == "" {
		t.Fatal("首推应初始化 lastCode，否则 fastCheck 会重复推送")
	}
	if hits != 1 {
		t.Fatalf("首推应只推 1 条周期报告, got %d", hits)
	}
	// fastCheck 首次跑：结论与首推相同 → 不重复推送
	rep.fastCheck()
	if hits != 1 {
		t.Errorf("fastCheck 不应重复推送首推内容, got %d pushes", hits)
	}
}

// TestFastCheckAlertTitleDistinct 即时告警标题必须与周期报告区分——
// 混用"指标报告·近0秒"会让值班人困惑"为何0秒"（真实群消息踩坑）。
//
// 【必须走生产代码】旧版手动 strings.Replace 再断言替换结果，只验证了标准库；
// 现在由 fastCheck 真实推送，捕获 webhook 请求体中的 content 来断言。
func TestFastCheckAlertTitleDistinct(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var p struct {
			Text struct {
				Content string `json:"content"`
			} `json:"text"`
		}
		_ = json.NewDecoder(req.Body).Decode(&p)
		got = p.Text.Content
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()

	rep := &Reporter{
		interval:   time.Minute,
		instance:   "test-host",
		routes:     []WebhookRoute{{Urls: []string{srv.URL}}},
		thresholds: DiagnosisThresholds{GaugeAbove: map[string]float64{"go_goroutines": 100}},
		lastCode:   "ok", // 让本次诊断构成"结论变化"从而触发即时告警
	}
	rep.gatherFn = func() (*MetricSnapshot, error) {
		s := NewMetricSnapshot()
		s.Gauges["go_goroutines"] = map[string]float64{"": 1681}
		return s, nil
	}
	rep.fastCheck()
	if got == "" {
		t.Fatal("fastCheck 应真正推送一条即时告警")
	}
	if !strings.Contains(got, "⚡ sunshine 即时告警") {
		t.Errorf("即时告警标题应为 ⚡ 即时告警, got %q", strings.Split(got, "\n")[0])
	}
	if strings.Contains(got, "📊 sunshine 指标报告") {
		t.Error("即时告警不应保留周期报告标题")
	}
}

// TestReporter_AlertFingerprintConverge 守护 P2：同一异常恢复后短时间内再次出现，
// 不重复推送；收敛窗口过期后异常仍在则正常推送。
func TestReporter_AlertFingerprintConverge(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()

	mk := func(count, errs uint64) *MetricSnapshot {
		return &MetricSnapshot{Durations: map[string]*DurationAgg{
			"http_request_duration_seconds": {
				Count:  count,
				Result: map[string]uint64{"ok": count - errs, "error": errs},
				Bounds: []float64{0.01, 1e300}, Counts: []uint64{count / 2, count},
			},
		}}
	}
	// warn 场景（错误率 10%，介于 5%~20%）：验证收敛只作用于 warn 级抖动
	seq := []*MetricSnapshot{mk(100, 0), mk(200, 10), mk(300, 10), mk(400, 20), mk(500, 30)}
	i := 0
	r := &Reporter{
		routes:         []WebhookRoute{{Types: []string{"alert"}, Levels: []string{"warn", "critical"}, Urls: []string{srv.URL}}},
		convergeWindow: 5 * time.Minute,
		gatherFn: func() (*MetricSnapshot, error) {
			s := seq[i]
			i++
			return s, nil
		},
	}

	r.fastCheck() // 正常 → 只初始化 lastCode
	if hits != 0 {
		t.Fatalf("正常态不应推送, got %d", hits)
	}
	r.fastCheck() // 首次异常 → 推送
	if hits != 1 {
		t.Fatalf("首次异常应推送 1 次, got %d", hits)
	}
	if len(r.alertFingerprints) != 1 {
		t.Fatalf("应记录告警指纹, got %v", r.alertFingerprints)
	}
	r.fastCheck() // 恢复 → 不推送
	if hits != 1 {
		t.Fatalf("恢复不应推送, got %d", hits)
	}

	// 绕过防抖，模拟恢复后立即再异常：应被指纹收敛抑制
	r.lastImmediatePushAt = time.Now().Add(-time.Hour)
	r.fastCheck()
	if hits != 1 {
		t.Errorf("收敛窗口内重复异常不应推送, got %d", hits)
	}

	// 收敛窗口过期后异常仍在 → 正常推送
	for code := range r.alertFingerprints {
		r.alertFingerprints[code] = time.Now().Add(-time.Hour)
	}
	r.lastImmediatePushAt = time.Now().Add(-time.Hour)
	r.fastCheck()
	if hits != 2 {
		t.Errorf("收敛窗口过期后应重新推送, got %d", hits)
	}
	if r.gov.AlertsPushed != 2 || r.gov.AlertsSuppressed != 1 {
		t.Errorf("治理计数错误: pushed=%d suppressed=%d, want 2/1",
			r.gov.AlertsPushed, r.gov.AlertsSuppressed)
	}
}

// TestReporter_CriticalNotConverged 守护 P0：critical 告警不参与指纹收敛。
// P0/P1 故障恢复后复发必须立刻触达，不能被收敛窗口静默。
func TestReporter_CriticalNotConverged(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()

	mk := func(count, errs uint64) *MetricSnapshot {
		return &MetricSnapshot{Durations: map[string]*DurationAgg{
			"http_request_duration_seconds": {
				Count:  count,
				Result: map[string]uint64{"ok": count - errs, "error": errs},
				Bounds: []float64{0.01, 1e300}, Counts: []uint64{count / 2, count},
			},
		}}
	}
	// critical 场景（错误率 50% > 20%）
	seq := []*MetricSnapshot{mk(100, 0), mk(200, 50), mk(300, 50), mk(400, 100)}
	i := 0
	r := &Reporter{
		routes:         []WebhookRoute{{Types: []string{"alert"}, Levels: []string{"warn", "critical"}, Urls: []string{srv.URL}}},
		convergeWindow: 5 * time.Minute,
		gatherFn: func() (*MetricSnapshot, error) {
			s := seq[i]
			i++
			return s, nil
		},
	}

	r.fastCheck() // 正常
	r.fastCheck() // 首次 critical → 推送
	if hits != 1 {
		t.Fatalf("首次 critical 应推送, got %d", hits)
	}
	r.fastCheck() // 恢复
	r.lastImmediatePushAt = time.Now().Add(-time.Hour)
	r.fastCheck() // critical 复发 → 不收敛，必须再推送
	if hits != 2 {
		t.Errorf("critical 复发不应被收敛抑制, got %d", hits)
	}
	if r.gov.AlertsSuppressed != 0 {
		t.Errorf("critical 不应计入收敛抑制, suppressed=%d", r.gov.AlertsSuppressed)
	}
}

// TestReporter_AlertNoRouteNotSwallowed 分级路由漏配级别时，告警不能被当成"推送成功"吞掉。
// 回归：push 无路由返回 nil 会让 fastCheck 推进 lastCode/prev，异常恢复前永不再告警。
func TestReporter_AlertNoRouteNotSwallowed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()
	r := &Reporter{routes: []WebhookRoute{{
		Types: []string{"alert"}, Levels: []string{"critical"}, Urls: []string{srv.URL},
	}}}
	// warn 告警无路由 → 必须返回 error，让 fastCheck 保留现场并重试
	if err := r.push("告警", ReportTypeAlert, DiagnosisWarn); err == nil {
		t.Error("alert+warn 无路由应返回 error（否则告警被静默吞掉）")
	}
	// periodic 无路由属配置选择，不应报错
	if err := r.push("体检", ReportTypePeriodic, DiagnosisOK); err != nil {
		t.Errorf("periodic 无路由应视为配置选择, got %v", err)
	}
	// 命中级别的路由正常推送
	if err := r.push("告警", ReportTypeAlert, DiagnosisCritical); err != nil {
		t.Errorf("命中路由不应报错, got %v", err)
	}
}

// TestEffectiveConvergeWindow 0=默认，正数=自定义，负数=显式关闭。
func TestEffectiveConvergeWindow(t *testing.T) {
	cases := []struct {
		in   time.Duration
		want time.Duration
	}{
		{0, 0}, // 默认不收敛：保证"复发即告警"的原始语义
		{time.Minute, time.Minute},
		{-1, 0},
	}
	for _, c := range cases {
		r := &Reporter{}
		WithAlertConvergeWindow(c.in)(r)
		if got := r.effectiveConvergeWindow(); got != c.want {
			t.Errorf("convergeWindow=%v got %v want %v", c.in, got, c.want)
		}
	}
}

// TestReporter_ConvergeDisabled 负数=关闭收敛：warn 抖动复发时逐条推送。
func TestReporter_ConvergeDisabled(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()
	mk := func(count, errs uint64) *MetricSnapshot {
		return &MetricSnapshot{Durations: map[string]*DurationAgg{
			"http_request_duration_seconds": {
				Count:  count,
				Result: map[string]uint64{"ok": count - errs, "error": errs},
				Bounds: []float64{0.01, 1e300}, Counts: []uint64{count / 2, count},
			},
		}}
	}
	seq := []*MetricSnapshot{mk(100, 0), mk(200, 15), mk(300, 15), mk(400, 25)}
	i := 0
	r := &Reporter{
		routes:         []WebhookRoute{{Types: []string{"alert"}, Levels: []string{"warn", "critical"}, Urls: []string{srv.URL}}},
		convergeWindow: -1,
		gatherFn: func() (*MetricSnapshot, error) {
			s := seq[i]
			i++
			return s, nil
		},
	}
	r.fastCheck() // 正常
	r.fastCheck() // 首次 warn → 推送
	if hits != 1 {
		t.Fatalf("首次 warn 应推送, got %d", hits)
	}
	r.fastCheck() // 恢复（本窗口无 error）
	r.lastImmediatePushAt = time.Now().Add(-time.Hour)
	r.fastCheck() // warn 复发 → 关闭收敛，应再推送
	if hits != 2 {
		t.Errorf("关闭收敛后 warn 复发应再推送, got %d", hits)
	}
}

// TestMergeBurnRateDiagnosis_KeepsBusinessDetails BurnRate 确认时不能丢业务故障明细。
func TestMergeBurnRateDiagnosis_KeepsBusinessDetails(t *testing.T) {
	policy := SLO{Availability: 0.99, BurnRateCritical: 1}
	tr := NewBurnRateTrackerWithPolicy(BurnRateWindow{}, BurnRateWindow{}, policy)
	now := time.Now()
	tr.Observe(now.Add(-30*time.Minute), SLI{GoodEvents: 0, BadEvents: 10}) // 长窗样本
	tr.Observe(now, SLI{GoodEvents: 0, BadEvents: 10})                      // 短窗样本
	if !tr.EvaluateAt(now).Alerting {
		t.Fatal("前置条件：BurnRate 应处于多窗口确认状态")
	}
	r := &Reporter{burnRateAlerting: true, burnTracker: tr}
	d := Diagnosis{
		Level: DiagnosisWarn, Code: "redis:err-rate>5%",
		Desc: "Redis 错误率 8%", Details: []string{"Redis 错误率 8%"},
	}
	r.mergeBurnRateDiagnosis(&d)
	if d.Level != DiagnosisCritical ||
		!strings.Contains(d.Code, "burn-rate:multi-window") ||
		!strings.Contains(d.Code, "redis:err-rate>5%") {
		t.Fatalf("应升级为 BurnRate 严重诊断且保留业务指纹（组合 Code）, got %+v", d)
	}
	if !strings.Contains(d.Desc, "Redis 错误率 8%") {
		t.Errorf("业务故障明细不能丢, got %q", d.Desc)
	}
	if !strings.Contains(d.Desc, "BurnRate") {
		t.Errorf("应含 BurnRate 结论, got %q", d.Desc)
	}
	found := false
	for _, x := range d.Details {
		if strings.Contains(x, "Redis 错误率 8%") {
			found = true
		}
	}
	if !found {
		t.Errorf("Details 应保留业务明细, got %v", d.Details)
	}
}

// TestReporter_PushPartialIsDelivered 部分目标送达视为告警已触达，不保留现场
// （否则下轮重试会把已成功送达的目标再推一遍）。
func TestReporter_PushPartialIsDelivered(t *testing.T) {
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer okSrv.Close()
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"errcode":45009,"errmsg":"api freq out of limit"}`))
	}))
	defer badSrv.Close()

	// 两个目标：一个成功一个失败 → 视为送达（不返回 error）
	r := &Reporter{routes: []WebhookRoute{{
		Types: []string{"alert"}, Levels: []string{"warn"}, Urls: []string{okSrv.URL, badSrv.URL},
	}}}
	if err := r.push("告警", ReportTypeAlert, DiagnosisWarn); err != nil {
		t.Errorf("部分目标送达应视为告警已触达（否则重试会重复推送）, got %v", err)
	}
	// 全部失败 → 返回 error，保留现场待重试
	r2 := &Reporter{routes: []WebhookRoute{{
		Types: []string{"alert"}, Levels: []string{"warn"}, Urls: []string{badSrv.URL},
	}}}
	if err := r2.push("告警", ReportTypeAlert, DiagnosisWarn); err == nil {
		t.Error("全部目标失败应返回 error（保留现场待重试）")
	}
}

// TestReporter_GatherFailureAlertsOnCall 采集链断裂时没有快照可诊断，
// 必须主动通过 alert 路由告知值班人——否则监控静默失效却被误读为"业务正常"。
func TestReporter_GatherFailureAlertsOnCall(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hits++
		_, _ = io.ReadAll(req.Body)
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()

	rep := &Reporter{
		interval: time.Minute,
		instance: "test-host",
		routes:   []WebhookRoute{{Types: []string{ReportTypeAlert}, Urls: []string{srv.URL}}},
	}
	rep.gatherFn = func() (*MetricSnapshot, error) {
		return nil, errors.New("registry broken")
	}
	// 硬编码轮数，不引用 collectorFailThreshold：测试若引用被测常量，
	// 变异该常量时测试会同步变化，永远无法区分（变异等价，守护失效）。
	const failRounds = 3
	for i := 0; i < failRounds; i++ {
		rep.fastCheck()
	}
	if hits != 1 {
		t.Errorf("连续采集失败 %d 次应推 1 条告警, got %d", failRounds, hits)
	}
	if rep.consecutiveGatherFails != failRounds {
		t.Errorf("失败计数应累加, got %d", rep.consecutiveGatherFails)
	}
	// 恢复后清零，且不再重复推告警
	rep.gatherFn = func() (*MetricSnapshot, error) { return NewMetricSnapshot(), nil }
	rep.fastCheck()
	if rep.consecutiveGatherFails != 0 {
		t.Errorf("采集恢复后计数应清零, got %d", rep.consecutiveGatherFails)
	}
	if hits != 1 {
		t.Errorf("恢复后不应新增告警, got %d", hits)
	}
}

// TestReporter_DualSnapshotsIsolated 周期报告与 fastCheck 采集源不同
// （GatherDefault ⊃ GatherFast），必须各自维护 prev，否则 default-only 指标
// 把累计全量当窗口增量。
func TestReporter_DualSnapshotsIsolated(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.ReadAll(req.Body)
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()

	tr := NewBurnRateTracker(BurnRateWindow{}, BurnRateWindow{})
	rep := &Reporter{
		interval:    time.Minute,
		instance:    "test-host",
		routes:      []WebhookRoute{{Urls: []string{srv.URL}}},
		burnTracker: tr,
		thresholds:  DiagnosisThresholds{GaugeAbove: map[string]float64{"go_goroutines": 100}},
	}
	// 【关键】让两条链的 prev 内容不同，才能区分"周期报告差分用了哪个 prev"。
	// 原版两个 prev 都是 nil，WindowDeltaMetric(nil, cur) 与用空 prev 结果相同，
	// 即使把差分改成误用 fast 链 prev，测试也照样绿（变异等价，守护失效）。
	base := NewMetricSnapshot()
	base.Durations["http_request_duration_seconds"] = &DurationAgg{
		Count: 1000, Result: map[string]uint64{"ok": 1000},
	}
	rep.prevPeriodic = base        // 周期链上次快照：已有 1000 样本
	rep.prev = NewMetricSnapshot() // fast 链快照：无该指标

	rep.gatherFn = func() (*MetricSnapshot, error) {
		s := NewMetricSnapshot()
		s.Durations["http_request_duration_seconds"] = &DurationAgg{
			Count: 1100, Result: map[string]uint64{"ok": 1100},
		}
		s.Counters["process_cpu_seconds_total"] = map[string]float64{"": 10}
		return s, nil
	}
	rep.pushReportOnce()
	if rep.prevPeriodic == nil {
		t.Fatal("周期报告应推进 prevPeriodic")
	}
	if len(rep.prev.Counters) != 0 {
		t.Error("周期报告不应改动 fastCheck 的 prev（两者采集口径不同）")
	}
	// 差分结果验证：必须按 prevPeriodic 得 100 增量；
	// 若误用 fast 链的空 prev，会把 1100 全量当窗口增量（default-only 失真）。
	if len(tr.samples) != 1 {
		t.Fatalf("周期报告应 Observe 1 个窗口样本, got %d", len(tr.samples))
	}
	if tr.samples[0].good != 100 {
		t.Errorf("周期报告应按 prevPeriodic 差分得 100 增量, got %d（1100 = 误用 fast prev）", tr.samples[0].good)
	}

	// fastCheck 推异常：只推进 prev，不动 prevPeriodic
	rep.lastCode = "ok" // 制造结论变化
	rep.gatherFn = func() (*MetricSnapshot, error) {
		s := NewMetricSnapshot()
		s.Gauges["go_goroutines"] = map[string]float64{"": 9999}
		s.Counters["process_cpu_seconds_total"] = map[string]float64{"": 30}
		return s, nil
	}
	rep.fastCheck()
	if rep.prev == nil {
		t.Fatal("fastCheck 成功应推进 prev")
	}
	if got := rep.prev.Counters["process_cpu_seconds_total"][""]; got != 30 {
		t.Errorf("fast 快照内容不符: got %v want 30", got)
	}
	if got := rep.prevPeriodic.Counters["process_cpu_seconds_total"][""]; got != 10 {
		t.Errorf("fastCheck 不应覆盖周期快照: got %v want 10", got)
	}
}

// TestReporter_FirstPushDoesNotPoisonBurnRate 首推 delta 是全量累计，
// 不能当成一个 60s 窗口灌进 BurnRateTracker（会污染长窗 1h 内所有样本）。
func TestReporter_FirstPushDoesNotPoisonBurnRate(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.ReadAll(req.Body)
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()

	tr := NewBurnRateTracker(BurnRateWindow{}, BurnRateWindow{})
	rep := &Reporter{
		interval:    time.Minute,
		instance:    "test-host",
		routes:      []WebhookRoute{{Urls: []string{srv.URL}}},
		burnTracker: tr,
	}
	count := uint64(10000) // 模拟进程已运行很久的累计量
	rep.gatherFn = func() (*MetricSnapshot, error) {
		s := NewMetricSnapshot()
		s.Durations["http_request_duration_seconds"] = &DurationAgg{
			Count: count, Result: map[string]uint64{"ok": count},
		}
		return s, nil
	}
	rep.pushReportOnce()
	if len(tr.samples) != 0 {
		t.Errorf("首推不应 Observe BurnRate, got %d samples", len(tr.samples))
	}
	count += 10
	rep.pushReportOnce()
	if len(tr.samples) != 1 {
		t.Fatalf("第二推应 Observe 1 个窗口样本, got %d", len(tr.samples))
	}
	if tr.samples[0].good != 10 {
		t.Errorf("BurnRate 样本应是窗口增量 10, got %d", tr.samples[0].good)
	}
}

// TestReporter_FastCheckBaselineNotStale 长时间无告警时 fastCheck 必须持续推进
// 快照基准，否则突发错误会被历史正常流量稀释而漏报。
// 场景：历史累积 1000 → 10000 全成功，随后 100 次请求全失败。
// 基准正确时 delta=100 次全错（100%→Critical）；基准陈旧时 delta=9100 次中 100 错（1.1%→正常）。
func TestReporter_FastCheckBaselineNotStale(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hits++
		_, _ = io.ReadAll(req.Body)
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()

	rep := &Reporter{
		interval: time.Minute,
		instance: "test-host",
		routes:   []WebhookRoute{{Urls: []string{srv.URL}}},
		lastCode: "ok", // 稳定正常态
	}
	seq := []struct{ total, ok uint64 }{
		{1000, 1000},
		{10000, 10000},
		{10100, 10000}, // 本窗口新增 100 次，全部失败
	}
	i := 0
	rep.gatherFn = func() (*MetricSnapshot, error) {
		cur := seq[i]
		i++
		s := NewMetricSnapshot()
		s.Durations["http_request_duration_seconds"] = &DurationAgg{
			Count:  cur.total,
			Result: map[string]uint64{"ok": cur.ok, "error": cur.total - cur.ok},
		}
		return s, nil
	}
	rep.fastCheck() // 正常：基准推进到 1000
	rep.fastCheck() // 正常：基准推进到 10000
	rep.fastCheck() // 突发：必须秒级告警
	if hits != 1 {
		t.Errorf("突发 100%% 错误应即时告警, got %d pushes", hits)
	}
}

// TestReporter_SafeRunRecoversPanic 守护报告器存活：run goroutine 里任何
// 单次任务 panic 都不能杀死整个推送循环（否则服务健康但指标报告永久停发）。
// safeRun 此前覆盖率 0%——一个"实测踩过坑但无人守护"的关键保护。
func TestReporter_SafeRunRecoversPanic(t *testing.T) {
	SetLogWarnFn(func(string) {}) // 静音 recover 打印的 debug.Stack
	t.Cleanup(func() { SetLogWarnFn(func(msg string) { log.Print(msg) }) })

	rep := &Reporter{}
	n := 0
	rep.safeRun(func() {
		n++
		panic("boom") // 只应终止本次
	})
	rep.safeRun(func() { n++ }) // 后续 tick 必须仍能执行
	if n != 2 {
		t.Errorf("panic 应只终止本次任务、不杀死推送循环, got %d", n)
	}
}

// ============================================================================
// 架构复审回归：三个"代码读起来合理、跑起来会漏报/刷屏"的运行时缺陷。
// ============================================================================

func newAlertingBurnTrackerForRegression() *BurnRateTracker {
	policy := SLO{Availability: 0.99, BurnRateCritical: 1}
	tr := NewBurnRateTrackerWithPolicy(BurnRateWindow{}, BurnRateWindow{}, policy)
	now := time.Now()
	tr.Observe(now.Add(-30*time.Minute), SLI{GoodEvents: 0, BadEvents: 10})
	tr.Observe(now, SLI{GoodEvents: 0, BadEvents: 10})
	return tr
}

func newCountingWebhookForRegression(hits *int, content *string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		*hits += 1
		var p struct {
			Text struct {
				Content string `json:"content"`
			} `json:"text"`
		}
		_ = json.NewDecoder(req.Body).Decode(&p)
		*content = p.Text.Content
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
}

// TestBurnRateAlerting_KeepsBusinessCodeChanges 守护：BurnRate 持续告警期间，
// 业务诊断的 Code 变化不能被固定指纹吞掉（fastCheck 靠 Code 变化触发即时告警）。
func TestBurnRateAlerting_KeepsBusinessCodeChanges(t *testing.T) {
	hits, lastContent := 0, ""
	srv := newCountingWebhookForRegression(&hits, &lastContent)
	defer srv.Close()

	mk := func(count, errs uint64) *MetricSnapshot {
		return &MetricSnapshot{Durations: map[string]*DurationAgg{
			"http_request_duration_seconds": {
				Count:  count,
				Result: map[string]uint64{"ok": count - errs, "error": errs},
				Bounds: []float64{0.01, 1e300}, Counts: []uint64{count / 2, count},
			},
		}}
	}
	// 业务：正常 → warn 级错误率（Code 必然变化）；BurnRate 全程处于确认状态。
	seq := []*MetricSnapshot{mk(100, 0), mk(200, 10)}
	i := 0
	r := &Reporter{
		interval:         time.Minute,
		instance:         "test-host",
		routes:           []WebhookRoute{{Types: []string{ReportTypeAlert}, Urls: []string{srv.URL}}},
		burnRateAlerting: true,
		burnTracker:      newAlertingBurnTrackerForRegression(),
		gatherFn: func() (*MetricSnapshot, error) {
			s := seq[i]
			i++
			return s, nil
		},
	}

	r.fastCheck() // 业务正常 + BurnRate 确认 → 推 1 条
	if hits != 1 {
		t.Fatalf("前置条件：BurnRate 确认应推 1 条告警, got %d", hits)
	}
	// 绕过 30s 防抖，模拟下一个巡检点
	r.lastImmediatePushAt = time.Now().Add(-time.Hour)
	r.fastCheck()
	if hits != 2 {
		t.Errorf("BurnRate 持续告警时业务诊断变化被吞掉：应新增 1 条业务告警, got %d（lastCode=%q）",
			hits, r.lastCode)
	}
	if !strings.Contains(lastContent, "错误率") {
		t.Errorf("新增告警应带业务故障明细, got %q", lastContent)
	}
}

// TestCollectorDownAlert_ThrottledWhenConvergeDisabled 守护：显式关闭告警收敛
// （alertConvergeSec=-1）不能让"采集失明"自监控告警失去节流而每 5s 刷屏。
func TestCollectorDownAlert_ThrottledWhenConvergeDisabled(t *testing.T) {
	hits, content := 0, ""
	srv := newCountingWebhookForRegression(&hits, &content)
	defer srv.Close()

	r := &Reporter{
		interval:       time.Minute,
		instance:       "test-host",
		routes:         []WebhookRoute{{Types: []string{ReportTypeAlert}, Urls: []string{srv.URL}}},
		convergeWindow: -1, // 显式关闭收敛
		gatherFn: func() (*MetricSnapshot, error) {
			return nil, errors.New("registry broken")
		},
	}
	for i := 0; i < 6; i++ {
		r.fastCheck()
	}
	if hits != 1 {
		t.Errorf("关闭收敛不应让 collector-down 每轮刷屏：6 轮持续失败应只推 1 条, got %d", hits)
	}
}

// TestPeriodicGatherFailure_NotClearedByFastSuccess 守护：两条采集链是不同 Registry
// （GatherDefault=全局默认含 go_*，GatherFast=自定义 Fast），周期链单独失效时，
// 其连续失败计数不能被 5s 一次的 fastCheck 成功清零——否则永远达不到告警阈值。
func TestPeriodicGatherFailure_NotClearedByFastSuccess(t *testing.T) {
	hits, content := 0, ""
	srv := newCountingWebhookForRegression(&hits, &content)
	defer srv.Close()

	calls := 0
	r := &Reporter{
		interval: time.Minute,
		instance: "test-host",
		routes:   []WebhookRoute{{Types: []string{ReportTypeAlert}, Urls: []string{srv.URL}}},
		gatherFn: func() (*MetricSnapshot, error) {
			calls++
			if calls%2 == 1 {
				return nil, errors.New("default registry broken") // 周期链
			}
			return NewMetricSnapshot(), nil // fastCheck 链始终正常
		},
	}
	for i := 0; i < 3; i++ {
		r.pushReportOnce()
		r.fastCheck()
	}
	if hits != 1 {
		t.Errorf("周期采集链单独失效被 fastCheck 成功清零掩盖：应推 1 条 collector-down, got %d", hits)
	}
}

// TestReporter_FirstPushPanicDoesNotKillLoop 守护 run() 首推必须经 safeRun 包裹。
// 首推 r.pushReportOnce() 若裸调用，采集/诊断/渲染任一 panic 会穿透 run()，
// 让整个推送循环在启动瞬间静默死亡——后续 periodic/fast tick 永不执行，
// 服务健康但指标报告永久停发（safeRun 注释里"实测踩过坑"的场景，唯独首推漏了）。
func TestReporter_FirstPushPanicDoesNotKillLoop(t *testing.T) {
	SetLogWarnFn(func(string) {}) // 静音 recover 打印的 debug.Stack
	t.Cleanup(func() { SetLogWarnFn(func(msg string) { log.Print(msg) }) })

	var calls atomic.Int64
	rep := &Reporter{
		interval: 30 * time.Millisecond,
		ctx:      context.Background(),
		done:     make(chan struct{}),
	}
	rep.gatherFn = func() (*MetricSnapshot, error) {
		n := calls.Add(1)
		if n == 1 {
			panic("first-push-boom") // 只让首推 panic
		}
		return NewMetricSnapshot(), nil
	}
	rep.wg.Add(1)
	go rep.run()
	// 等待足够多个 tick：若首推 panic 穿透，calls 永远停在 1。
	deadline := time.Now().Add(800 * time.Millisecond)
	for time.Now().Before(deadline) {
		if calls.Load() > 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	close(rep.done)
	rep.wg.Wait()
	if got := calls.Load(); got <= 2 {
		t.Errorf("首推 panic 后推送循环应存活并继续 tick, gatherFn 调用次数=%d（期望 >2）", got)
	}
}

// TestPushUnrouted_SkippedMetricSeparation 守护埋点口径分离：
// unrouted（无路由跳过）按次计，必须进 push_skipped_total{reason}，
// 不能混进 push_total{result}（纯 URL 粒度）。混用会让失败率
// error/(ok+error+unrouted) 分子分母不同单位——做失败率告警时算错。
func TestPushUnrouted_SkippedMetricSeparation(t *testing.T) {
	// 无路由的 alert 推送 → 必然走 unrouted 分支
	r := &Reporter{}
	_ = r.push("body", ReportTypeAlert, DiagnosisWarn) // alert+warn 无路由返回 error，埋点仍应发生

	fams, err := Default().GatherFast()
	if err != nil {
		t.Fatalf("gather fast: %v", err)
	}
	skippedHasUnrouted := false
	pushTotalHasUnrouted := false
	for _, f := range fams {
		switch f.GetName() {
		case "metrics_reporter_push_skipped_total":
			for _, m := range f.Metric {
				for _, l := range m.Label {
					if l.GetName() == "reason" && l.GetValue() == "unrouted" {
						skippedHasUnrouted = true
					}
				}
			}
		case "metrics_reporter_push_total":
			for _, m := range f.Metric {
				for _, l := range m.Label {
					if l.GetName() == "result" && l.GetValue() == "unrouted" {
						pushTotalHasUnrouted = true
					}
				}
			}
		}
	}
	if !skippedHasUnrouted {
		t.Error("unrouted 应计入 push_skipped_total{reason=\"unrouted\"}")
	}
	if pushTotalHasUnrouted {
		t.Error("unrouted 不应出现在 push_total（那是 URL 粒度，混入会污染失败率口径）")
	}
}

// TestReporter_ConvergeSuppression_CountsOncePerOutbreak 守护：收敛窗口内
// 同一"异常复发事件"会被 5s 巡检反复命中，治理 KPI 必须按事件计一次，
// 且快照基准照常推进——否则 5 分钟窗口内 AlertsSuppressed 累加约 60 次
// （抑制率虚高），窗口过期后推送的 delta 还会跨 5 分钟而失去秒级语义。
func TestReporter_ConvergeSuppression_CountsOncePerOutbreak(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()

	mk := func(count, errs uint64) *MetricSnapshot {
		return &MetricSnapshot{Durations: map[string]*DurationAgg{
			"http_request_duration_seconds": {
				Count:  count,
				Result: map[string]uint64{"ok": count - errs, "error": errs},
				Bounds: []float64{0.01, 1e300}, Counts: []uint64{count / 2, count},
			},
		}}
	}
	// 正常 → 首次 warn（推送）→ 恢复 → 连续 5 轮同类异常（都应在收敛窗口内被抑制）
	seq := []*MetricSnapshot{
		mk(100, 0), mk(200, 10), mk(300, 10),
		mk(400, 20), mk(500, 30), mk(600, 40), mk(700, 50), mk(800, 60),
	}
	i := 0
	var lastCur *MetricSnapshot
	r := &Reporter{
		routes:         []WebhookRoute{{Types: []string{"alert"}, Levels: []string{"warn", "critical"}, Urls: []string{srv.URL}}},
		convergeWindow: 5 * time.Minute,
		gatherFn: func() (*MetricSnapshot, error) {
			s := seq[i]
			i++
			lastCur = s
			return s, nil
		},
	}
	r.fastCheck() // 正常：初始化 lastCode
	r.fastCheck() // 首次异常：推送 1 次
	if hits != 1 {
		t.Fatalf("首次异常应推送 1 次, got %d", hits)
	}
	r.fastCheck() // 恢复：lastCode 回到 ok
	r.lastImmediatePushAt = time.Now().Add(-time.Hour)
	for n := 0; n < 5; n++ {
		r.fastCheck() // 同一复发事件的第 n 轮巡检
	}
	if hits != 1 {
		t.Errorf("收敛窗口内不应推送, got %d", hits)
	}
	if r.gov.AlertsSuppressed != 1 {
		t.Errorf("同一复发事件的 5 轮巡检只应计 1 次抑制, got %d（按巡检轮次累加会让抑制率虚高）",
			r.gov.AlertsSuppressed)
	}
	if r.prev != lastCur {
		t.Error("收敛不是推送失败，快照基准应照常推进（否则窗口过期后 delta 跨 5 分钟）")
	}
}

// pushTotalValue 读取指定 result 的 push_total 累计值（0=该 label 尚未产生样本）。
func pushTotalValue(t *testing.T, result string) float64 {
	t.Helper()
	fams, err := Default().GatherFast()
	if err != nil {
		t.Fatalf("gather fast: %v", err)
	}
	for _, f := range fams {
		if f.GetName() != "metrics_reporter_push_total" {
			continue
		}
		for _, m := range f.Metric {
			for _, l := range m.Label {
				if l.GetName() == "result" && l.GetValue() == result {
					return m.GetCounter().GetValue()
				}
			}
		}
	}
	return 0
}

// TestPushPartialDelivery_NotCountedAsOK 守护：拆条部分送达（ErrPartialPush）
// 既不能记成 result=ok（失败率被低估），也不能记成 error（会误触发重试语义），
// 必须单列 result=partial，保持 push_total 的"每目标 URL 一次"口径。
func TestPushPartialDelivery_NotCountedAsOK(t *testing.T) {
	beforeOK := pushTotalValue(t, "ok")
	beforePartial := pushTotalValue(t, "partial")

	var got int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		got++
		if got == 1 {
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
			return
		}
		// 其余条目被企微限频 → 部分送达
		_, _ = w.Write([]byte(`{"errcode":45009,"errmsg":"api freq out of limit"}`))
	}))
	defer srv.Close()

	long := strings.Repeat("指标行内容较长一些以触发拆分\n", 200)
	r := &Reporter{routes: []WebhookRoute{{Urls: []string{srv.URL}}}}
	if err := r.push(long, ReportTypeAlert, DiagnosisWarn); err != nil {
		t.Fatalf("部分送达应视为已触达（不重试）, got %v", err)
	}
	if got < 2 {
		t.Fatalf("测试前提：文本应被拆成多条, got %d 次请求", got)
	}
	if d := pushTotalValue(t, "ok") - beforeOK; d != 0 {
		t.Errorf("部分送达不能记成 result=ok（失败率会被低估）, ok 增量=%v", d)
	}
	if d := pushTotalValue(t, "partial") - beforePartial; d != 1 {
		t.Errorf("部分送达应记 1 次 result=partial, got 增量=%v", d)
	}
}

// TestValidateRawThresholds_CounterRateNonFinite 守护 counterRateWarn 的启动脏值校验：
// +Inf 会让"速率 < 阈值"恒真（Counter 静默故障永不告警），NaN 不满足 >0，
// 负数也不是合法阈值——三者必须统一留 WARN 并回落框架基线。
func TestValidateRawThresholds_CounterRateNonFinite(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	validateRawThresholds(DiagnosisThresholds{CounterRateWarn: math.Inf(1)})
	if !strings.Contains(buf.String(), "counterRateWarn") {
		t.Errorf("counterRateWarn=+Inf 应留 WARN, got %q", buf.String())
	}
	buf.Reset()
	validateRawThresholds(DiagnosisThresholds{CounterRateWarn: math.NaN()})
	if !strings.Contains(buf.String(), "counterRateWarn") {
		t.Errorf("counterRateWarn=NaN 应留 WARN, got %q", buf.String())
	}
	buf.Reset()
	validateRawThresholds(DiagnosisThresholds{CounterRateWarn: -1})
	if !strings.Contains(buf.String(), "counterRateWarn") {
		t.Errorf("负阈值是配置错误，应留 WARN, got %q", buf.String())
	}
}

// TestReporter_FastCheckLowTrafficSamplesAccumulate 守护"异常秒级发现"的核心目标：
// 结论未变时不能每轮清零快照基准，否则中低流量接口（每次采集 < MinSamples 样本）
// 的错误率诊断永远被样本不足挡住——delta 每 5s 清零一次，MinSamples=10 永远
// 无法满足，fastCheck 对低 QPS 接口完全失效（实测 QPS=0.4 时永不告警）。
func TestReporter_FastCheckLowTrafficSamplesAccumulate(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits++
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()

	// 低流量接口：每次采集只新增 2 个样本（全 error），MinSamples=10。
	// 修复前：每次 fastCheck 的 delta 恒为 2（基准被清零）→ 永远 <10 → 永不告警。
	// 修复后：结论未变时保留累积 → 第 6 轮 delta=10 样本 → 100% 错误率 → Critical 告警。
	call := 0
	r := &Reporter{
		routes:   []WebhookRoute{{Types: []string{"alert"}, Levels: []string{"warn", "critical"}, Urls: []string{srv.URL}}},
		interval: time.Minute,
		thresholds: DiagnosisThresholds{
			ErrRateWarn: 0.05, ErrRateCritical: 0.2,
			P99Warn: 1, P99Critical: 5, MinSamples: 10,
		},
		alertFingerprints: map[string]time.Time{},
		gatherFn: func() (*MetricSnapshot, error) {
			call++
			s := NewMetricSnapshot()
			total := uint64(call * 2) // 每轮累计 +2 样本
			s.Durations["http_request_duration_seconds"] = &DurationAgg{
				Count:  total,
				Result: map[string]uint64{"error": total},
				Bounds: []float64{0.01, 1e300}, Counts: []uint64{total / 2, total},
			}
			return s, nil
		},
	}

	r.fastCheck() // 首轮：delta=2 样本（prev=nil），<10 → OK，初始化 lastCode
	if hits != 0 {
		t.Fatalf("样本不足不应告警, got %d", hits)
	}
	// 后续 4 轮：累计 2/4/6/8 样本，仍 <10
	for i := 0; i < 4; i++ {
		r.fastCheck()
	}
	if hits != 0 {
		t.Fatalf("累积不足 MinSamples 不应告警, got %d", hits)
	}
	// 第 6 轮：累计 10 样本（修复后 delta 累积；修复前恒为 2）
	r.fastCheck()
	if hits != 1 {
		t.Errorf("低流量样本累积到 MinSamples 后应告警, got hits=%d（快照基准被过早清零会让低 QPS 接口永不告警）", hits)
	}
}

// TestReporter_NoPeriodicRoute_StartupAnomalyReachesAlert 守护：
// 生产配置关闭 periodic（3 台小规模部署只留 alert）时，启动即异常必须能经
// alert 路由推送——不能被"从未外发的周期报告首推"污染 lastCode。
//
// 缺陷路径：run() 启动立即 pushReportOnce；若首推快照已含异常（启动期依赖未就绪，
// Gauge 超阈值），diag.Code 为异常码。周期报告无 periodic 路由 → push 返回 nil
// （不算故障），但 pushReportOnce 仍执行 lastCode=diag.Code。此后 fastCheck 每轮
// 诊断同码 → "结论未变"分支 return → 异常永不被推送，值班人永远收不到告警。
// 首推初始化 lastCode 的前提是"周期报告确实推送过"，关闭 periodic 后前提不成立。
func TestReporter_NoPeriodicRoute_StartupAnomalyReachesAlert(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hits++
		_, _ = io.ReadAll(req.Body)
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()

	// 生产形态：只有 alert 路由，没有 periodic 路由
	rep := &Reporter{
		interval:   time.Minute,
		instance:   "test-host",
		routes:     []WebhookRoute{{Types: []string{ReportTypeAlert}, Urls: []string{srv.URL}}},
		thresholds: DiagnosisThresholds{GaugeAbove: map[string]float64{"go_goroutines": 100}},
	}
	rep.gatherFn = func() (*MetricSnapshot, error) {
		s := NewMetricSnapshot()
		s.Gauges["go_goroutines"] = map[string]float64{"": 500} // 启动即异常
		return s, nil
	}

	// 启动首推：无 periodic 路由，周期报告不会外发
	rep.pushReportOnce()
	if hits != 0 {
		t.Fatalf("无 periodic 路由时首推不应外发, got %d", hits)
	}

	// fastCheck 首轮：异常从未推送过，必须经 alert 路由推送
	rep.fastCheck()
	if hits != 1 {
		t.Errorf("启动即异常必须经 alert 路由推送（缺陷：首推周期报告未外发却初始化了 lastCode，吞掉告警）, got %d", hits)
	}
}

// TestReporter_NoPeriodicRoute_CounterRateShortWindowReachesAlert 守护 P1 组合回归：
// 「counterRateWarn: 3 + 只留 alert 路由 + 5s 快巡」下，12 次/分的持续 Counter
// 故障必须能经 alert 推送。旧版 5s 快巡按绝对次数兜底（每轮 1 次 < 3 → OK），
// 周期链诊断又只经 periodic 路由外发，两条链同时静默 → 永久漏报。
// 单元测试只验证判定，这条测试守护"判定结果真的有出口"这一组合。
func TestReporter_NoPeriodicRoute_CounterRateShortWindowReachesAlert(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hits++
		_, _ = io.ReadAll(req.Body)
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer srv.Close()

	// 5s 快巡：上次快照正常，本轮新增 1 次 Counter 错误（= 12 次/分）
	prev := NewMetricSnapshot()
	prev.Counters["sentinel_block_total"] = map[string]float64{"result=ok": 100}
	cur := NewMetricSnapshot()
	cur.Counters["sentinel_block_total"] = map[string]float64{"result=ok": 100, "result=error": 1}

	// 生产形态：只有 alert 路由，没有 periodic；速率阈值 3 次/分
	rep := &Reporter{
		interval:   time.Minute,
		instance:   "test-host",
		routes:     []WebhookRoute{{Types: []string{ReportTypeAlert}, Urls: []string{srv.URL}}},
		thresholds: DiagnosisThresholds{CounterRateWarn: 3},
		prev:       prev,
		lastFastAt: time.Now().Add(-5 * time.Second),
	}
	rep.gatherFn = func() (*MetricSnapshot, error) { return cur, nil }

	rep.fastCheck()
	if hits != 1 {
		t.Errorf("5s 快巡 1 次 Counter 错误（12 次/分）必须经 alert 推送，不得被速率阈值静默, got %d", hits)
	}
}

// TestReporter_RateEligiblePerChain 守护「降噪授权」按链路显式传递：
// 周期报告链的真实窗口增量必须打 RateEligible=true；首推全量累计与
// 秒级快巡链必须保持 false（快巡窗口累积到 45s 也不例外）。
// 用 DiagnosisHook 捕获真正交给诊断的快照，直接断言契约而非推断结果。
func TestReporter_RateEligiblePerChain(t *testing.T) {
	var seen []bool
	rep := &Reporter{
		interval:   time.Minute,
		routes:     []WebhookRoute{{Types: []string{ReportTypeAlert}, Urls: []string{"https://x/key=stub"}}},
		thresholds: DiagnosisThresholds{CounterRateWarn: 3},
	}
	rep.gatherFn = func() (*MetricSnapshot, error) {
		s := NewMetricSnapshot()
		s.Counters["sentinel_block_total"] = map[string]float64{"result=ok": 100}
		return s, nil
	}
	rep.hook = func(s *MetricSnapshot, _ DiagnosisThresholds) *Diagnosis {
		seen = append(seen, s.RateEligible)
		return nil // 回落通用诊断，继续走正常链路
	}

	// 首推：prevPeriodic=nil，全量累计，不授权
	rep.pushReportOnce()
	if len(seen) != 1 || seen[0] {
		t.Fatalf("周期链首推不应授权速率降噪, got %v", seen)
	}
	// 周期链第二个窗口：真实增量，必须授权
	rep.pushReportOnce()
	if len(seen) != 2 || !seen[1] {
		t.Fatalf("周期链真实窗口应授权速率降噪, got %v", seen)
	}
	// 快巡链：窗口累积到 45s 也不授权
	rep.prev = NewMetricSnapshot()
	rep.lastFastAt = time.Now().Add(-45 * time.Second)
	rep.fastCheck()
	if len(seen) != 3 || seen[2] {
		t.Fatalf("快巡链任何窗口都不得授权速率降噪, got %v", seen)
	}
}

// TestSanitizeWebhookRoutes_DoesNotMutateInput 守护导出 API 的入参契约：
// WithWebhookRoutes / StartWithSettings 传入的 routes 由业务侧持有，清洗不得
// 就地改写其底层数组。旧实现用 routes[:0] + route.Urls[:0] 复用底层数组，
// 过滤非法 URL 时会把后面的有效路由"搬"到前面，业务侧再次读取同一 slice
// 就会看到错位/重复的数据（实测 routes[1] 被覆写成 routes[2] 的内容）。
func TestSanitizeWebhookRoutes_DoesNotMutateInput(t *testing.T) {
	const good1 = "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=GOOD1"
	const good2 = "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=GOOD2"
	routes := []WebhookRoute{
		{Types: []string{ReportTypePeriodic}, Urls: []string{good1}},
		{Types: []string{ReportTypeAlert}, Urls: []string{"not-a-url"}}, // 非法，应丢弃
		{Types: []string{ReportTypeAlert}, Urls: []string{good2}},
	}
	before := make([]WebhookRoute, len(routes))
	for i, r := range routes {
		before[i] = WebhookRoute{
			Types:  append([]string(nil), r.Types...),
			Levels: append([]string(nil), r.Levels...),
			Urls:   append([]string(nil), r.Urls...),
		}
	}

	got := sanitizeWebhookRoutes(routes)
	if len(got) != 2 {
		t.Fatalf("应保留 2 条有效路由, got %d", len(got))
	}
	if got[0].Urls[0] != good1 || got[1].Urls[0] != good2 {
		t.Errorf("清洗后路由顺序/内容错误, got %+v", got)
	}
	// 关键：输入 slice 必须原样保留（业务侧可能复用/打印同一份配置）
	for i := range routes {
		if !reflect.DeepEqual(routes[i], before[i]) {
			t.Errorf("输入 routes[%d] 被就地改写: got %+v, want %+v", i, routes[i], before[i])
		}
	}
}
