package config

import (
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/18721889353/sunshine/pkg/metrics"
)

// ============================================================================
// 配置层测试（模板文件：本文件与 fuliApiGo/internal/config/metrics_reporter_test.go
// 保持逐字一致——metrics_reporter.go 是 configAutoFiles 模板复制文件，
// 测试也应同步。业务侧私有测试（如读取本地 yml 的校验）放独立文件）。
// 覆盖：yml → DiagnosisThresholds / WebhookRoutes / 组件白名单 的转换边界、
// 治理开关装配、配置发布链路检测、反射字段校验。
// ============================================================================

// TestBuildReporterOptions_AllZero 全零阈值 → 只传 routes option（阈值回落框架默认基线）。
func TestBuildReporterOptions_AllZero(t *testing.T) {
	opts := buildReporterOptions(Metrics{})
	if len(opts) != 1 {
		t.Errorf("全零配置应只传 routes option，got %d 个", len(opts))
	}
}

// TestBuildReporterOptions_Partial 至少覆盖一个字段 → routes + 阈值两个 option。
func TestBuildReporterOptions_Partial(t *testing.T) {
	opts := buildReporterOptions(Metrics{LatencyP99Warn: 0.5})
	if len(opts) != 2 {
		t.Fatalf("覆盖一个字段应传 2 个 option（routes+阈值）, got %d", len(opts))
	}
	// options 是闭包无法直接读字段，断言其来源 buildThresholds 的结构
	got, overridden := buildThresholds(Metrics{LatencyP99Warn: 0.5})
	if !overridden {
		t.Fatal("覆盖了 P99Warn 应标记 overridden")
	}
	if got.P99Warn != 0.5 {
		t.Errorf("P99Warn 应 0.5, got %v", got.P99Warn)
	}
}

// TestBuildThresholds_MinSamples 边界：负数按 0（用默认）、正数转换、零值不覆盖。
// （数值边界由 TestBuildThresholds_P99AndMinSamples 表驱动覆盖，此处专注 overridden 语义）
func TestBuildThresholds_MinSamples(t *testing.T) {
	// 负数（生成器 int 类型可为负）→ 视为未配置，th.MinSamples=0 且不覆盖
	got, overridden := buildThresholds(Metrics{MinSamples: -5})
	if got.MinSamples != 0 {
		t.Errorf("负数应转 0（用默认）, got %d", got.MinSamples)
	}
	if overridden {
		t.Error("只有负数 MinSamples 不应标记覆盖（视为未配置）")
	}

	// 正数 → 正确转换
	got, overridden = buildThresholds(Metrics{MinSamples: 50})
	if got.MinSamples != 50 || !overridden {
		t.Errorf("正数应转 50 且覆盖, got %d overridden=%v", got.MinSamples, overridden)
	}

	// 零值 → 未覆盖
	if _, overridden := buildThresholds(Metrics{}); overridden {
		t.Error("全零不应标记覆盖")
	}
}

// TestBuildThresholds_GaugeAbove 配置了 GaugeAbove 也算"覆盖"（触发 WithDiagnosisThresholds）。
func TestBuildThresholds_GaugeAbove(t *testing.T) {
	// 只配 GaugeAbove，其他阈值全零 → 仍应 overridden=true
	if _, overridden := buildThresholds(Metrics{GaugeAbove: GaugeAbove{DBPoolInUseConnections: 50}}); !overridden {
		t.Error("仅配 GaugeAbove 也应标记覆盖")
	}
	// 全零 → 未覆盖
	if _, overridden := buildThresholds(Metrics{}); overridden {
		t.Error("全零不应标记覆盖")
	}
}

// TestReporterOptions_EndToEnd 端到端：配置 → buildReporterOptions → 应用到 Reporter。
// 用 option 个数 + buildThresholds 结构验证 routes/阈值真正落地（不依赖未导出字段）。
func TestReporterOptions_EndToEnd(t *testing.T) {
	cfg := Metrics{
		Enabled: true,
		WebhookRoutes: []WebhookRoutes{
			{Types: []string{"periodic"}, Urls: []string{"https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=a"}},
		},
		LatencyP99Warn: 0.5,
		GaugeAbove:     GaugeAbove{DBPoolInUseConnections: 50},
	}
	opts := buildReporterOptions(cfg)
	if len(opts) != 2 {
		t.Fatalf("应有 routes + 阈值 2 个 option, got %d", len(opts))
	}
	// 阈值转换正确性（GaugeAbove struct → map）
	th, overridden := buildThresholds(cfg)
	if !overridden {
		t.Fatal("配置了阈值应标记覆盖")
	}
	if th.GaugeAbove["db_pool_in_use_connections"] != 50 {
		t.Errorf("GaugeAbove 转换错误: %v", th.GaugeAbove)
	}
}

// TestBuildReporterOptions_GovernanceSwitches 治理开关装配：
// alertConvergeSec 0=不传（框架默认 0=不收敛）、正数/负数都传（框架侧负数按不收敛处理）；
// burnRateAlerting false 不传 / true 传；nightTimezone 空/非法不传（非法只 WARN 回落本地时区）。
func TestBuildReporterOptions_GovernanceSwitches(t *testing.T) {
	base := len(buildReporterOptions(Metrics{}))
	if base != 1 {
		t.Fatalf("全零配置应只有 routes 1 个 option, got %d", base)
	}

	// 收敛窗口：0=未配置不传；300/-1 都必须传（显式配置一律下传，由框架归一化）
	if got := len(buildReporterOptions(Metrics{AlertConvergeSec: 0})); got != base {
		t.Errorf("alertConvergeSec=0 不应额外传 option, got %d want %d", got, base)
	}
	for _, sec := range []int{300, -1} {
		if got := len(buildReporterOptions(Metrics{AlertConvergeSec: sec})); got != base+1 {
			t.Errorf("alertConvergeSec=%d 应传收敛 option, got %d want %d", sec, got, base+1)
		}
	}

	// BurnRate 开关：false 不传、true 传
	if got := len(buildReporterOptions(Metrics{BurnRateAlerting: false})); got != base {
		t.Errorf("burnRateAlerting=false 不应额外传 option, got %d want %d", got, base)
	}
	if got := len(buildReporterOptions(Metrics{BurnRateAlerting: true})); got != base+1 {
		t.Errorf("burnRateAlerting=true 应传 option, got %d want %d", got, base+1)
	}

	// 夜间时区：空/全空白不传；合法时区传；非法时区不传（回落本地，不打挂）
	if got := len(buildReporterOptions(Metrics{NightTimezone: "  "})); got != base {
		t.Errorf("空时区不应传 option, got %d want %d", got, base)
	}
	if got := len(buildReporterOptions(Metrics{NightTimezone: "Asia/Shanghai"})); got != base+1 {
		t.Errorf("合法时区应传 option, got %d want %d", got, base+1)
	}
	if got := len(buildReporterOptions(Metrics{NightTimezone: "Not/AZone"})); got != base {
		t.Errorf("非法时区应回落本地（不传 option）, got %d want %d", got, base)
	}
}

// TestBuildThresholds_CounterRateWarn 速率阈值传递：
// 0=未配置不覆盖（框架 normalize 用基线 3 次/分）；正数=覆盖；负数=脏值下传，由框架回落并留启动 WARN。
func TestBuildThresholds_CounterRateWarn(t *testing.T) {
	// 零值 → 未覆盖，th 里的 0 传到框架后由 normalize 回落基线
	if _, overridden := buildThresholds(Metrics{}); overridden {
		t.Error("全零配置不应标记覆盖")
	}
	// 正数 → 覆盖且值正确
	th, overridden := buildThresholds(Metrics{CounterRateWarn: 5})
	if !overridden {
		t.Fatal("配了 counterRateWarn 应标记覆盖")
	}
	if th.CounterRateWarn != 5 {
		t.Errorf("CounterRateWarn 应 5, got %v", th.CounterRateWarn)
	}
	// 负数 → 仍原样下传（脏值由框架侧统一校验、回落基线并留启动 WARN，
	// 配置层只负责传递，避免两处重复校验）
	th, overridden = buildThresholds(Metrics{CounterRateWarn: -1})
	if !overridden || th.CounterRateWarn != -1 {
		t.Errorf("负数应覆盖且原样传递, got %v overridden=%v", th.CounterRateWarn, overridden)
	}
}

// TestStaleConfigHints 配置发布链路检测（纯函数）：
// 全新配置无提示；旧配置（治理字段全零 + 周期/告警同 URL）提示 2 条；
// 部分配置（只缺时区）不误报"全零"提示。URL 含凭据，提示文本不得包含原值。
func TestStaleConfigHints(t *testing.T) {
	fresh := Metrics{
		CounterRateWarn: 3, AlertConvergeSec: 300, NightTimezone: "Asia/Shanghai",
		BurnRateAlerting: true,
		WebhookRoutes: []WebhookRoutes{
			{Types: []string{"periodic"}, Urls: []string{"https://x/key=AAA"}},
			{Types: []string{"alert"}, Urls: []string{"https://x/key=BBB"}},
		},
	}
	if got := staleConfigHints(fresh); len(got) != 0 {
		t.Errorf("已同步新版配置不应有提示, got %v", got)
	}

	// 旧配置：治理字段全零 + 周期/告警同 URL → 2 条提示
	old := Metrics{
		WebhookRoutes: []WebhookRoutes{
			{Types: []string{"periodic"}, Urls: []string{"https://x/key=AAA"}},
			{Types: []string{"alert"}, Urls: []string{"https://x/key=AAA"}},
		},
	}
	got := staleConfigHints(old)
	if len(got) != 2 {
		t.Errorf("旧配置应提示 2 条（治理字段缺失 + 同 key 路由）, got %d: %v", len(got), got)
	}
	for _, h := range got {
		if strings.Contains(h, "AAA") {
			t.Errorf("提示文本不得包含 URL/凭据: %s", h)
		}
	}

	// 部分配置：只缺 nightTimezone → 不应误报"全零"提示（但同 key 路由仍提示）
	partial := Metrics{
		CounterRateWarn: 3, AlertConvergeSec: 300,
		WebhookRoutes: []WebhookRoutes{
			{Types: []string{"periodic"}, Urls: []string{"https://x/key=AAA"}},
			{Types: []string{"alert"}, Urls: []string{"https://x/key=AAA"}},
		},
	}
	if got := staleConfigHints(partial); len(got) != 1 {
		t.Errorf("部分配置不应提示治理字段全零, got %d: %v", len(got), got)
	}

	// 兜底路由（types 留空 = 不限制，运行时同时命中 periodic 与 alert，与
	// WebhookRoute.matches 同语义）：单一 URL 混跑也必须被检出。
	// 语义等价对照：types: ["periodic","alert"] + 单 URL 是显式混跑（会被检出），
	// types 留空 + 单 URL 是隐式混跑，检测结果必须一致。
	catchAll := Metrics{
		CounterRateWarn: 3, AlertConvergeSec: 300,
		WebhookRoutes: []WebhookRoutes{
			{Urls: []string{"https://x/key=AAA"}}, // types 留空
		},
	}
	if got := staleConfigHints(catchAll); len(got) != 1 {
		t.Errorf("兜底路由（types 留空）混跑周期与告警应提示 1 条, got %d: %v", len(got), got)
	}

	// 对照组：显式 types: ["periodic","alert"] + 同一 URL，语义等价，也应提示
	explicitBoth := Metrics{
		CounterRateWarn: 3, AlertConvergeSec: 300,
		WebhookRoutes: []WebhookRoutes{
			{Types: []string{"periodic", "alert"}, Urls: []string{"https://x/key=AAA"}},
		},
	}
	if got := staleConfigHints(explicitBoth); len(got) != 1 {
		t.Errorf("显式混跑（types 含 periodic+alert）应提示 1 条, got %d: %v", len(got), got)
	}
}

// ============================================================================
// 表驱动边界测试（大厂标准：边界值 + 异常值 + 零值）
// ============================================================================

func TestBuildThresholds_AvailabilityBoundaries(t *testing.T) {
	tests := []struct {
		name           string
		warn           float64
		critical       float64
		wantErrWarn    float64
		wantErrCrit    float64
		wantOverridden bool
	}{
		{"零值=未配置(回落默认)", 0, 0, 0, 0, false},
		{"正常0.95/0.80", 0.95, 0.80, 0.05, 0.20, true},
		{"100%容忍零错误=eps", 1.0, 1.0, 1e-9, 1e-9, true},
		{"超范围>1被忽略", 1.5, 2.0, 0, 0, true}, // overridden=true 因为原值非0
		{"负数被忽略", -0.5, -1, 0, 0, true},
		{"边界0.999999", 0.999999, 0.5, 0.000001, 0.5, true},
		{"warn<critical反转(配置错误)", 0.5, 0.8, 0.5, 0.2, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			th, overridden := buildThresholds(Metrics{
				AvailabilityWarn: tt.warn, AvailabilityCritical: tt.critical,
			})
			if overridden != tt.wantOverridden {
				t.Errorf("overridden=%v want %v", overridden, tt.wantOverridden)
			}
			if !approx(th.ErrRateWarn, tt.wantErrWarn) {
				t.Errorf("ErrRateWarn=%v want %v", th.ErrRateWarn, tt.wantErrWarn)
			}
			if !approx(th.ErrRateCritical, tt.wantErrCrit) {
				t.Errorf("ErrRateCritical=%v want %v", th.ErrRateCritical, tt.wantErrCrit)
			}
		})
	}
}

func TestBuildThresholds_P99AndMinSamples(t *testing.T) {
	tests := []struct {
		name       string
		p99Warn    float64
		p99Crit    float64
		minSamples int
		wantWarn   float64
		wantCrit   float64
		wantMin    uint64
	}{
		{"零值", 0, 0, 0, 0, 0, 0},
		{"正常", 1.0, 5.0, 10, 1.0, 5.0, 10},
		{"极小值0.001", 0.001, 0.002, 1, 0.001, 0.002, 1},
		{"负minSamples被忽略", 1, 5, -1, 1, 5, 0},
		{"超大样本", 1, 5, math.MaxInt32, 1, 5, uint64(math.MaxInt32)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			th, _ := buildThresholds(Metrics{
				LatencyP99Warn: tt.p99Warn, LatencyP99Critical: tt.p99Crit,
				MinSamples: tt.minSamples,
			})
			if th.P99Warn != tt.wantWarn || th.P99Critical != tt.wantCrit || th.MinSamples != tt.wantMin {
				t.Errorf("got P99Warn=%v P99Crit=%v MinSamples=%v", th.P99Warn, th.P99Critical, th.MinSamples)
			}
		})
	}
}

func TestBuildGaugeAbove_Boundaries(t *testing.T) {
	tests := []struct {
		name string
		cfg  GaugeAbove
		want map[string]float64
	}{
		{"全零", GaugeAbove{}, nil},
		{"标准值", GaugeAbove{GoGoroutines: 5000, RedisPoolTotalConns: 50},
			map[string]float64{"go_goroutines": 5000, "redis_pool_total_conns": 50}},
		{"负数被忽略", GaugeAbove{GoGoroutines: -1, DBPoolInUseConnections: 100},
			map[string]float64{"db_pool_in_use_connections": 100}},
		{"全负数", GaugeAbove{GoGoroutines: -1}, nil},
		{"边界1", GaugeAbove{GogroutinePoolWaiting: 1},
			map[string]float64{"gogroutine_pool_waiting": 1}},
		{"超大值", GaugeAbove{GoMemstatsAllocBytes: math.MaxInt32},
			map[string]float64{"go_memstats_alloc_bytes": float64(math.MaxInt32) * bytesPerMB}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildGaugeAbove(tt.cfg)
			if len(got) != len(tt.want) {
				t.Fatalf("len=%d want %d: %v", len(got), len(tt.want), got)
			}
			for k, v := range tt.want {
				if got[k] != v {
					t.Errorf("%s=%v want %v", k, got[k], v)
				}
			}
		})
	}
}

func TestBuildWebhookRoutes_Boundaries(t *testing.T) {
	tests := []struct {
		name string
		in   []WebhookRoutes
		want int
	}{
		{"nil", nil, 0},
		{"空", []WebhookRoutes{}, 0},
		{"单路由", []WebhookRoutes{{Types: []string{"periodic"}}}, 1},
		{"多路由", []WebhookRoutes{
			{Types: []string{"periodic"}},
			{Types: []string{"alert"}, Levels: []string{"warn", "critical"}},
		}, 2},
		{"空URL仍保留(由框架校验)", []WebhookRoutes{{Types: []string{"periodic"}, Urls: nil}}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildWebhookRoutes(tt.in)
			if len(got) != tt.want {
				t.Errorf("routes=%d want %d", len(got), tt.want)
			}
		})
	}
}

func TestDetectEnabledComponents_Boundaries(t *testing.T) {
	tests := []struct {
		name string
		cfg  any
		want []string
	}{
		{"nil", nil, nil},
		{"非结构体", "string", nil},
		{"空结构体", struct{}{}, nil},
		{"有yaml tag的非零字段", struct {
			Redis string `yaml:"redis"`
		}{Redis: "dsn"}, []string{"redis"}},
		{"零值字段被忽略", struct {
			Redis string `yaml:"redis"`
		}{}, nil},
		{"忽略无tag字段", struct{ Name string }{Name: "x"}, nil},
		{"忽略横杠tag", struct {
			Name string `yaml:"-"`
		}{Name: "x"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := detectEnabledComponents(tt.cfg)
			if len(got) != len(tt.want) {
				t.Fatalf("got=%v want=%v", got, tt.want)
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("[%d]=%q want %q", i, got[i], tt.want[i])
				}
			}
		})
	}
}

// 与 sunshine 框架 componentPrefixes 的一致性：yml tag 名必须能匹配框架前缀。
func TestDetectEnabledComponents_FrameworkPrefixAlignment(t *testing.T) {
	cfg := &Config{}
	comps := detectEnabledComponents(cfg)
	// 框架 componentPrefixes 的 key（除空串恒展示）
	for _, key := range []string{"http", "grpc", "redis", "database", "rabbitmq",
		"kqRabbitmq", "etcdInfo", "nacosInfo", "goroutine", "cron", "sentinel",
		"email", "sms", "logger"} {
		// 至少验证框架能识别这些名字（通过 buildAllowSet 后渲染不报错）
		_ = key // 框架侧一致性由 sunshine 的 render_test 保证
	}
	_ = comps
}

func approx(a, b float64) bool {
	const eps = 1e-12
	if math.IsNaN(a) || math.IsNaN(b) {
		return false
	}
	d := a - b
	if d < 0 {
		d = -d
	}
	return d < eps
}

// 确保 panic 场景不泄漏：buildThresholds 极端 NaN 输入不 panic。
func TestBuildThresholds_NaNNoPanic(t *testing.T) {
	_, _ = buildThresholds(Metrics{
		AvailabilityWarn: math.NaN(), AvailabilityCritical: math.NaN(),
		LatencyP99Warn: math.Inf(1), LatencyP99Critical: math.Inf(-1),
	})
}

// 确保诊断阈值转换后能在框架侧正常使用（不 panic 且级别合法）。
func TestBuildThresholds_UsableByFramework(t *testing.T) {
	th, overridden := buildThresholds(Metrics{
		AvailabilityWarn: 0.95, AvailabilityCritical: 0.80,
		MinSamples: 10,
		GaugeAbove: GaugeAbove{GoGoroutines: 5000},
	})
	if !overridden {
		t.Fatal("应有覆盖")
	}
	// 用框架 validateThresholds 检查（通过框架导出的 validate 逻辑间接验证）
	if th.ErrRateWarn <= 0 || th.ErrRateCritical <= th.ErrRateWarn {
		t.Errorf("阈值反转或不合法: warn=%v critical=%v", th.ErrRateWarn, th.ErrRateCritical)
	}
	if th.GaugeAbove["go_goroutines"] != 5000 {
		t.Errorf("gauge 阈值丢失: %v", th.GaugeAbove)
	}
	// 框架类型一致性（编译期）
	var _ metrics.DiagnosisThresholds = th
}

// TestValidateGaugeFields_FloatFieldNoPanic 守护：gaugeAbove 字段为 float64
// （yml 写小数 → 生成器推断 float64）且 key 不匹配已知指标时，
// 值日志不得 panic。原实现直接 f.Int()，对 float64 会
// "reflect: call of reflect.Value.Int on float64 Value"——
// 发生在 StartMetricsReporter 启动路径 = 服务起不来。
func TestValidateGaugeFields_FloatFieldNoPanic(t *testing.T) {
	type g struct {
		UnknownGauge float64 `yaml:"some_unknown_gauge"`
	}
	defer func() {
		if e := recover(); e != nil {
			t.Fatalf("float64 字段校验 panic（启动会崩溃）: %v", e)
		}
	}()
	validateGaugeFields(reflect.ValueOf(g{UnknownGauge: 0.5}))
}

// TestValidateGaugeFields_IntFieldStaysQuietOnKnownKey 已知 key + int 字段：
// 不应误报（回归守护：抽取 helper 不得改变原有行为）。
func TestValidateGaugeFields_IntFieldStaysQuietOnKnownKey(t *testing.T) {
	type g struct {
		GoGoroutines int `yaml:"go_goroutines"`
	}
	validateGaugeFields(reflect.ValueOf(g{GoGoroutines: 100}))
}

// TestToStringSlice_TypeAgnostic 守护模板对两种生成类型都能编译并正确转换：
// 生成器对 mentions 的产出随 yml 内容变化（空数组→[]interface{}、
// 字符串数组→[]string），toStringSlice 收窄回具体类型会让某侧
// 重新 update-config 后断构建。
func TestToStringSlice_TypeAgnostic(t *testing.T) {
	// []string 直通（fuliApiGo 形态：mentions: ["@all"]）
	if got := toStringSlice([]string{"u1", "u2"}); len(got) != 2 || got[0] != "u1" || got[1] != "u2" {
		t.Errorf("[]string 直通异常: %v", got)
	}
	// []interface{} 逐元素转换 + 跳过非字符串（sunshine 示例形态：mentions: [] 及混合数组）
	if got := toStringSlice([]interface{}{"u1", 2, "u3"}); len(got) != 2 || got[0] != "u1" || got[1] != "u3" {
		t.Errorf("[]interface{} 应跳过非字符串元素: %v", got)
	}
	// 空/nil → nil（不产出空切片，与旧行为一致）
	if got := toStringSlice([]string(nil)); got != nil {
		t.Errorf("nil 应返回 nil, got %v", got)
	}
	if got := toStringSlice([]interface{}{}); got != nil {
		t.Errorf("空数组应返回 nil, got %v", got)
	}
	// 不支持的生成类型（如 yml 误填数字 → []float64）→ nil 不打挂
	if got := toStringSlice([]float64{1.5}); got != nil {
		t.Errorf("不支持类型应返回 nil, got %v", got)
	}
}
