package config

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/18721889353/sunshine/pkg/logger"

	pkgmetrics "github.com/18721889353/sunshine/pkg/metrics"
)

// StartMetricsReporter 按配置启动指标报告器（必须在 logger.Init 之后调用，
// 未配置/配置非法时报告器内部会留 WARN/ERROR 日志）。
//
// 配置关系（原 app.enableMetrics 已物理合并进 metrics 段）：
//   - metrics.enabled 是指标体系【总开关】：false 时入口埋点/路由不装配，
//     报告器也一并不启动（否则推送缺 HTTP/gRPC 维度的残缺报告，且违背"关闭即无外发"）
//   - webhookRoutes/intervalSec/阈值 是总开关打开时的【报告参数】
//
// 行为：
//   - metrics.enabled=false → 不启动，留 WARN
//   - metrics.webhookRoutes 无有效路由 → 不启动（no-op），留 WARN，不产生外发流量
//   - 阈值字段全为 0 → 用框架默认基线；任一非 0 → 覆盖默认（零值回落）
//   - 幂等：重复调用只生效一次
//
// 用法（initApp，logger 初始化之后）：
//
//	config.StartMetricsReporter()
//
// opts 可追加业务扩展（如 WithDiagnosisHook 注入定制诊断），
// 会与 yml 阈值转换出的 options 合并（业务 opts 在后，可覆盖）。
func StartMetricsReporter(opts ...pkgmetrics.ReporterOption) {
	cfg := Get()

	// 总开关关闭：不启动报告器（与采集端装配行为一致，避免残缺报告外发）
	if !cfg.Metrics.Enabled {
		logReportDisabled("metrics.enabled=false（指标体系总开关关闭，报告器不启动；" +
			"若生产使用配置中心，请确认 Nacos 已下发 metrics 段）")
		return
	}

	// 配置防御：gaugeAbove key 必须匹配已知指标，否则阈值静默失效
	// （曾实测 heap_alloc_bytes vs alloc_bytes 不匹配，1GB 阈值完全不生效）
	validateGaugeKeys(cfg.Metrics.GaugeAbove)
	// 配置发布链路检测：只发版不同步配置中心时，改造会静默零效果（见函数注释）。
	warnIfMetricsConfigStale(cfg.Metrics)

	all := buildReporterOptions(cfg.Metrics)
	// 标题用应用名（app.name）而非框架名——值班人一眼识别"哪个服务"
	all = append(all, pkgmetrics.WithAppName(cfg.App.Name))
	// 按 yml 启用的配置段过滤报告指标（配置了的组件都展示，含零值）
	if comps := detectEnabledComponents(cfg); len(comps) > 0 {
		all = append(all, pkgmetrics.WithEnabledComponents(comps...))
	}
	all = append(all, opts...)
	pkgmetrics.StartReporter(cfg.Metrics.IntervalSec, all...)
}

// detectEnabledComponents 反射扫描 Config，返回"已配置(非零值)"的配置段名（yaml tag）。
// 周期报告按这些段展示对应组件指标——配置了的组件都打印（含零值），
// 让运维看到全貌（零值折叠会把"配置了但当前无流量"的组件藏掉）。
func detectEnabledComponents(cfg any) []string {
	v := reflect.ValueOf(cfg)
	if v.Kind() == reflect.Ptr {
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return nil
	}
	var enabled []string
	for i := 0; i < v.NumField(); i++ {
		tag := v.Type().Field(i).Tag.Get("yaml")
		if tag == "" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name == "" || name == "-" {
			continue
		}
		if !v.Field(i).IsZero() {
			enabled = append(enabled, name)
		}
	}
	return enabled
}

// logReportDisabled 记录报告器未启动原因（logger 可能未就绪，直接用标准 log 留痕）。
func logReportDisabled(reason string) {
	logger.WarnWithCtx(context.Background(), "[metrics-report] 指标报告未启动", logger.String("reason", reason))
}

// warnIfMetricsConfigStale 检测"代码已升级、配置中心仍是旧版配置"。
//
// 【为什么必须有】生产容器以 -enable-cc -c configs/fuliApiGo_cc.yml 启动，
// 完整业务配置由 Nacos 下发；本地 configs/fuliApiGo.yml 被 .gitignore 忽略，
// 既不入库也不参与生产启动。若运维只发版、没同步 Nacos 的 metrics 段，
// 治理改造（速率阈值 / 收敛 / 夜间时区 / BurnRate / 告警群拆分）会静默
// 回落默认值甚至完全不启用——群里看似正常，实际改造零效果。
// 只留 WARN 不阻断：零值是"用框架默认"的合法语义，不能据此判定故障。
func warnIfMetricsConfigStale(cfg Metrics) {
	for _, hint := range staleConfigHints(cfg) {
		logger.WarnWithCtx(context.Background(), "[metrics-report] "+hint,
			logger.String("hint", "同步配置中心的 metrics 段后重启"))
	}
}

// staleConfigHints 返回"配置疑似未同步"的提示列表（纯函数，便于回归测试）。
// 只提示不判故障：字段零值是"用框架默认"的合法语义。
func staleConfigHints(cfg Metrics) []string {
	var hints []string
	if cfg.CounterRateWarn == 0 && cfg.AlertConvergeSec == 0 &&
		!cfg.BurnRateAlerting && strings.TrimSpace(cfg.NightTimezone) == "" {
		hints = append(hints, "metrics 治理字段均未配置（counterRateWarn=框架基线3次/分·仅周期链/"+
			"alertConvergeSec=不收敛/burnRateAlerting=false/nightTimezone=本地时区）：若需调整速率阈值、"+
			"启用指纹收敛或夜间时区，请同步新版 metrics 段到配置中心(Nacos)")
	}

	// 分级路由失效检测：显式区分 periodic/alert 却指向同一 URL（历史缺陷，
	// 配置中心可能仍保留旧值）。URL 含 key 凭据，绝不打印原值。
	periodic := make(map[string]bool)
	alert := make(map[string]bool)
	for _, r := range cfg.WebhookRoutes {
		// types 留空 = 不限制维度，运行时同时命中 periodic 与 alert（与
		// WebhookRoute.matches 的空值语义一致）。检测必须按运行语义归类：
		// 否则「单一兜底路由混跑」这一最常见形态会漏检，造成「显式混跑
		// types:[periodic,alert] 被告警、语义等价的 types 留空却不告警」的
		// 检测不一致。
		isPeriodic := len(r.Types) == 0
		isAlert := len(r.Types) == 0
		for _, t := range r.Types {
			if t == pkgmetrics.ReportTypePeriodic {
				isPeriodic = true
			}
			if t == pkgmetrics.ReportTypeAlert {
				isAlert = true
			}
		}
		for _, u := range r.Urls {
			if isPeriodic {
				periodic[u] = true
			}
			if isAlert {
				alert[u] = true
			}
		}
	}
	for u := range alert {
		if periodic[u] {
			hints = append(hints, "周期报告与异常告警指向同一 webhook，分级路由失效；"+
				"请为 alert 路由配置独立机器人 key（URL 含凭据，不打印原值）")
			break
		}
	}
	return hints
}

// StopMetricsReporter 停止指标报告器并等待在途推送结束（幂等）。
// 优雅关闭时调用：不中断正在推送的报告，避免半截消息。
func StopMetricsReporter() {
	pkgmetrics.StopReporter()
}

// validateGaugeKeys 校验 gaugeAbove 配置 key 是否匹配已知指标——
// 不匹配的 key 阈值永远不会生效（配置了却静默失效是最危险的）。
// 只 WARN 不阻断：可能用户配置了新增指标，等指标接入后自然生效。
func validateGaugeKeys(g GaugeAbove) {
	v := reflect.ValueOf(g)
	if v.Kind() != reflect.Struct {
		return
	}
	validateGaugeFields(v)
}

// validateGaugeFields 校验数值字段 key 是否匹配已知指标（抽出便于测试 float 分支）。
// 字段可能是 int（生成器整数推断）或 float64（yml 写小数时的推断），
// 打印值必须统一转 float64——reflect.Value.Int() 对 float64 会 panic，
// 而启动期 panic 会让整个服务起不来（buildGaugeAbove 同样用 Convert 处理两类 kind）。
func validateGaugeFields(v reflect.Value) {
	t := v.Type()
	floatType := reflect.TypeOf(float64(0))
	for i := 0; i < v.NumField(); i++ {
		f := v.Field(i)
		if (f.Kind() != reflect.Float64 && f.Kind() != reflect.Int && f.Kind() != reflect.Int64) || f.IsZero() {
			continue
		}
		key := strings.SplitN(t.Field(i).Tag.Get("yaml"), ",", 2)[0]
		if key == "" {
			continue
		}
		if !pkgmetrics.IsKnownGaugeKey(key) {
			logger.WarnWithCtx(context.Background(), "[metrics-report] gaugeAbove key 与已知指标不匹配，阈值将不生效",
				logger.String("key", key), logger.Any("value", f.Convert(floatType).Float()))
		}
	}
}

// buildReporterOptions 把配置映射为 ReporterOption。
// 仅当至少覆盖一个阈值时才返回 options——全零时返回空切片，
// 让框架走 DefaultDiagnosisThresholds（与传零值结构经 normalize 回落等效，
// 但显式区分，便于测试断言"是否覆盖"）。
func buildReporterOptions(cfg Metrics) []pkgmetrics.ReporterOption {
	opts := []pkgmetrics.ReporterOption{pkgmetrics.WithWebhookRoutes(buildWebhookRoutes(cfg.WebhookRoutes))}
	// 告警治理：收敛窗口与 BurnRate 告警开关（0=不收敛；正数=收敛窗口秒数；负数按不收敛处理）
	if cfg.AlertConvergeSec != 0 {
		opts = append(opts, pkgmetrics.WithAlertConvergeWindow(time.Duration(cfg.AlertConvergeSec)*time.Second))
	}
	if cfg.BurnRateAlerting {
		opts = append(opts, pkgmetrics.WithBurnRateAlerting(true))
	}
	if tz := strings.TrimSpace(cfg.NightTimezone); tz != "" {
		if loc, err := time.LoadLocation(tz); err != nil {
			logger.WarnWithCtx(context.Background(), "[metrics-report] nightTimezone 无法加载，夜间判定回落服务器本地时区",
				logger.String("timezone", tz), logger.Any("error", err))
		} else {
			opts = append(opts, pkgmetrics.WithNightTimezone(loc))
		}
	}
	th, overridden := buildThresholds(cfg)
	if overridden {
		opts = append(opts, pkgmetrics.WithDiagnosisThresholds(th))
	}
	return opts
}

// buildWebhookRoutes 把生成的 []WebhookRoutes 转为框架 []pkgmetrics.WebhookRoute。
func buildWebhookRoutes(cfgRoutes []WebhookRoutes) []pkgmetrics.WebhookRoute {
	routes := make([]pkgmetrics.WebhookRoute, 0, len(cfgRoutes))
	for _, r := range cfgRoutes {
		routes = append(routes, pkgmetrics.WebhookRoute{
			Types:  r.Types,
			Levels: r.Levels,
			Urls:   r.Urls,
			// 生成器对 mentions 的产出类型随 yml 内容变化（[]interface{} 或 []string），
			// 统一经 toStringSlice 转换，保证模板对两种生成类型都能编译。
			Mentions: toStringSlice(r.Mentions),
		})
	}
	return routes
}

// buildThresholds 把配置阈值转为 DiagnosisThresholds，并返回是否至少覆盖一个字段。
//
// MinSamples 由 yml 生成器产出为 int（生成器统一用有符号类型），
// 这里转 uint64：负数按 0 处理（0 = 用框架默认，见 DiagnosisThresholds.normalize）。
func buildThresholds(cfg Metrics) (pkgmetrics.DiagnosisThresholds, bool) {
	// yml 用 SLO 语言（availability/latency），转成配置 DTO 的 errRate/P99 口径——
	// 关系：errRate = 1 - availability（0.95 可用性 = 5% 错误率）。
	// 关键：未配置（0 值）时必须保持 0，不能 1-0=1（那会变成 100% 错误率容忍！）。
	th := pkgmetrics.DiagnosisThresholds{}
	// 1.0（100% 可用性目标）→ errRate=0，但 DTO 的 0 值会被 normalize 回落默认——
	// 用户"零错误容忍"配置会被静默忽略。转成极小值 1e-9 保住语义。
	const eps = 1e-9
	// 超范围（>1）配置静默回落会让运维误以为生效——启动时留 WARN。
	if cfg.AvailabilityWarn > 1 || cfg.AvailabilityCritical > 1 {
		logger.WarnWithCtx(context.Background(),
			"[metrics-report] availability 目标应 0~1，超范围值会被忽略",
			logger.Any("availabilityWarn", cfg.AvailabilityWarn),
			logger.Any("availabilityCritical", cfg.AvailabilityCritical))
	}
	if cfg.AvailabilityWarn > 0 && cfg.AvailabilityWarn <= 1 {
		err := 1 - cfg.AvailabilityWarn
		if err == 0 {
			err = eps
		}
		th.ErrRateWarn = err
	}
	if cfg.AvailabilityCritical > 0 && cfg.AvailabilityCritical <= 1 {
		err := 1 - cfg.AvailabilityCritical
		if err == 0 {
			err = eps
		}
		th.ErrRateCritical = err
	}
	th.P99Warn = cfg.LatencyP99Warn
	th.P99Critical = cfg.LatencyP99Critical
	// 配置侧由 make update-config 从 YAML 生成：YAML 整数值（如 3）会被
	// jy2struct 推断为 int，小数（如 0.5）才是 float64。框架侧阈值必须是 float64
	// （需表达 0.5 次/分这类小数阈值，且 normalize 要处理 NaN/Inf），故此处显式
	// 转换——int 与 float64 均可编译，避免生成器类型推断变化再次打断构建。
	th.CounterRateWarn = float64(cfg.CounterRateWarn)
	if cfg.MinSamples > 0 {
		th.MinSamples = uint64(cfg.MinSamples)
	}
	// GaugeAbove 是 map（DiagnosisThresholds 因此不可比较，不能用 != 判断零值），
	// 改为显式判断"是否有任何字段被覆盖"——语义与原 != 等价。
	th.GaugeAbove = buildGaugeAbove(cfg.GaugeAbove)
	overridden := cfg.AvailabilityWarn != 0 || cfg.AvailabilityCritical != 0 ||
		cfg.LatencyP99Warn != 0 || cfg.LatencyP99Critical != 0 || cfg.MinSamples > 0 ||
		cfg.CounterRateWarn != 0 || len(th.GaugeAbove) > 0
	return th, overridden
}

// toStringSlice 把生成器产出的 mentions 切片统一转 []string。
// 参数用 any 而非具体类型：生成器对 mentions 的产出类型随 yml 内容变化
// （空数组 [] → []interface{}、字符串数组 ["@all"] → []string），
// 模板文件必须对两种生成类型都能编译，否则某侧重新 update-config 后即断构建。
func toStringSlice(v any) []string {
	switch t := v.(type) {
	case nil:
		return nil
	case []string:
		return t
	case []interface{}:
		if len(t) == 0 {
			return nil
		}
		out := make([]string, 0, len(t))
		for _, item := range t {
			if s, ok := item.(string); ok {
				out = append(out, s)
			} else {
				// 非字符串元素（如误填数字）静默丢弃会让 @人 失效且无感知
				logger.WarnWithCtx(context.Background(), "[metrics-report] mentions 含非字符串元素，已忽略",
					logger.Any("item", item), logger.Any("type", fmt.Sprintf("%T", item)))
			}
		}
		return out
	default:
		// 其他生成类型（如 yml 误填数字 → []float64）：不能静默转出错误 @人 列表
		logger.WarnWithCtx(context.Background(), "[metrics-report] mentions 类型不支持，已忽略",
			logger.Any("type", fmt.Sprintf("%T", v)))
		return nil
	}
}

// buildGaugeAbove 把生成的强类型 GaugeAbove struct 转为 map[key]阈值。
// 用反射遍历 yaml tag：生成器新增指标字段后无需改本函数（零值自动跳过）。
// gaugeBytesKeys 配置里以 MB 为单位、需转成字节的 Gauge 指标。
// 配置文件写 MB（如 1024）更易读；框架层用字节（Prometheus 原始单位）。
var gaugeBytesKeys = map[string]bool{
	"go_memstats_alloc_bytes": true,
}

// bytesPerMB 配置 MB → 框架字节的换算系数。
const bytesPerMB = 1024 * 1024

func buildGaugeAbove(cfg GaugeAbove) map[string]float64 {
	v := reflect.ValueOf(cfg)
	if v.Kind() != reflect.Struct || v.NumField() == 0 {
		return nil
	}
	var out map[string]float64
	t := reflect.TypeOf(cfg)
	floatType := reflect.TypeOf(float64(0))
	for i := 0; i < v.NumField(); i++ {
		f := v.Field(i)
		// 生成器统一用有符号类型（int/float64），两种都接受
		if (f.Kind() != reflect.Float64 && f.Kind() != reflect.Int && f.Kind() != reflect.Int64) || f.IsZero() {
			continue // 零值 = 未配置
		}
		val := f.Convert(floatType).Float()
		if val < 0 {
			// 负阈值无意义（above 规则会永远命中）——视为未配置，留 WARN
			logger.WarnWithCtx(context.Background(), "[metrics-report] gaugeAbove 阈值为负数，已忽略",
				logger.String("field", t.Field(i).Name), logger.Any("value", val))
			continue
		}
		// yaml tag 可能带选项（如 ",omitempty"），取逗号前的名字做 key
		key := strings.SplitN(t.Field(i).Tag.Get("yaml"), ",", 2)[0]
		if key == "" {
			continue
		}
		if out == nil {
			out = make(map[string]float64)
		}
		// bytes 类指标：配置用 MB，转成框架层的字节单位
		if gaugeBytesKeys[key] {
			val *= bytesPerMB
		}
		out[key] = val
	}
	return out
}
