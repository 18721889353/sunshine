# pkg/metrics — 统一指标采集 / 差分 / 诊断 / 企业微信推送

sunshine 框架的指标中枢。业务侧只做**注册**，框架负责采集、窗口差分、异常诊断、报告渲染与推送，全链路单一口径。

```
业务包定义即注册 ──▶ 统一 Registry（Default + Fast）
                          │
        ┌─────────────────┼──────────────────┐
        ▼                 ▼                  ▼
   /metrics 端点      5s 快速巡检        60s 周期报告
  （含 go_* 运行时）  （仅自定义指标，      （完整报告）
                      不触发 runtime STW）
                          │
                    诊断（阈值可配）
                          │
                    企业微信 webhook 推送
```

---

## 1. 快速开始（业务侧接入）

### 方式一：定义即注册（推荐）

在组件包新建 `metrics.go`，用 `pkgmetrics` 便捷 API 创建——**创建即注册**，无需调用任何 init/register：

```go
package mycomponent

import (
    "time"

    pkgmetrics "github.com/18721889353/sunshine/pkg/metrics"
)

// 指标在 var 定义时自动完成双注册（Default + Fast）
var opDuration = pkgmetrics.HistogramDefault(
    "my_operation_duration_seconds",
    "My operation latency by result.",
    "result", // label 名列表
)

// 埋点：统一 result 口径（见 §3）
func observeOp(err error, cost time.Duration) {
    result := "ok"
    if err != nil {
        result = "error"
    }
    opDuration.WithLabelValues(result).Observe(cost.Seconds())
}
```

可用的便捷 API（均创建即注册到统一中心）：

| API | 指标类型 | 适用场景 |
|-----|---------|---------|
| `HistogramDefault(name, help, labels...)` | Histogram（默认桶） | 耗时（秒），最常用 |
| `Histogram(name, help, buckets, labels...)` | Histogram（自定义桶） | 需要自定义分位数精度 |
| `Counter(name, help, labels...)` | Counter | 次数、累计量 |
| `Gauge(name, help, labels...)` | Gauge | 当前值（连接数、活跃数） |
| `Summary(name, help, labels...)` | Summary | 无需分位数桶的分布 |

### 方式二：手动注册（自定义 Collector）

```go
pkgmetrics.MustRegister(myCollector)                 // 双注册（Default + Fast）
pkgmetrics.MustRegisterDefaultOnly(goStyleCollector) // 仅 Default（见 §7 为何 runtime 指标要隔离）
```

> **幂等**：重复注册同一 collector 或同名指标静默忽略，不 panic。
> **但同名不同定义会 panic**（help/labels 不一致）——这是真实配置错误，故意不吞。

### 接入集成测试守护

新增组件包的指标后，在 `pkg/metrics/integration_registration_test.go` 补两行（import + 测试条目），否则漏注册无人报警：

```go
_ "github.com/18721889353/sunshine/pkg/mycomponent"
// ...
{"mycomponent", "my_operation_duration_seconds"},
```

---

## 2. 启动指标报告器

### 框架应用（自动接入）

框架自带的示例模板（`cmd/serverNameExample_*`）**已自动接入**：`initApp` 调 `config.StartMetricsReporter()`、`close` 调 `config.StopMetricsReporter()`。只需在 yml 配置：

```yaml
metrics:
  enabled: true                # 指标体系总开关（原 app.enableMetrics 已合并到此）
                               # false = 入口埋点/路由不装配 + 报告器不启动（零外发）
  # 推送路由：按顺序先命中先生效；types=periodic/alert，levels=ok/warn/critical
  # urls 可多个（同时推）；mentions 为企微 userid 或 "@all"（仅命中路由生效）
  webhookRoutes:
    - types: ["periodic"]
      urls: ["https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=体检群"]
    - types: ["alert"]
      levels: ["warn", "critical"]
      urls: ["https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=值班群"]
      mentions: ["zhangsan", "@all"]
  intervalSec: 60
  # SLO 目标（服务等级目标，与 SLI 可用性口径一致）
  availabilityWarn: 0.95       # 低于此可用性告警；0.95 = 原错误率 5%
  availabilityCritical: 0.80   # 低于此可用性严重；0.80 = 原错误率 20%
  latencyP99Warn: 1.0          # P99 延迟警告（秒）
  latencyP99Critical: 5.0      # P99 延迟严重（秒）
  minSamples: 10
  # Gauge 阈值告警（key=指标名，value=above 阈值）：值超过阈值即告警。
  # 不填=用 componentSpecs 内置默认值；改完跑 make update-config 重新生成 struct
  gaugeAbove:
    db_pool_in_use_connections: 100
```

- **开关语义**：`enabled` 是唯一总开关，启动时装配、**无热更新**——false 时 gin 中间件/gRPC 拦截器/`/metrics` 路由都不装配，报告器也不启动
- **定制诊断扩展点**：`metrics.WithDiagnosisHook(func(s *MetricSnapshot, th DiagnosisThresholds) *Diagnosis)` 注入业务诊断
  （如网关的 502 下游异常、三段耗时归因）；返回 nil 回落框架通用诊断，hook panic 自动保护回落。
  `Diagnosis.Evidence` 字段承载支撑信号（如 `"502=180, 摘除=2"`），只展示不参与判定。
  平台给能力（报告链/推送/防抖/巡检），业务给规则——业务定制诊断无需自建报告器
- 配置结构由 `make update-config` 从 yml 生成（**改配置先改 yml 再跑生成**，不要手写结构体字段）

### 直接调用（非框架应用）

业务模块**无法 import 框架 `internal/config`**（Go internal 限制），用
`StartWithSettings` 传配置，避免复制"总开关 + webhook 校验 + 阈值回落"逻辑：

```go
pkgmetrics.StartWithSettings(pkgmetrics.ReporterSettings{
    Enabled:     cfg.Metrics.Enabled,
    Routes:      []pkgmetrics.WebhookRoute{{Types: []string{"periodic", "alert"}, Urls: []string{webhookURL}}},
    IntervalSec: cfg.Metrics.IntervalSec,
    Thresholds:  pkgmetrics.DiagnosisThresholds{ /* 零值字段回落默认 */ },
}, pkgmetrics.WithDiagnosisHook(myDiagnosisHook))

// 更底层：直接调 StartReporter（框架模板/已自行校验配置的场景）
// 推送目标由 WithWebhookRoutes 注入；无有效路由则不启动并留 WARN
pkgmetrics.StartReporter(cfg.Metrics.IntervalSec,
    pkgmetrics.WithWebhookRoutes([]pkgmetrics.WebhookRoute{{Urls: []string{webhookURL}}}))

// 需要按业务调阈值时（如支付接口 P99 1s 即严重）：
pkgmetrics.StartReporter(60,
    pkgmetrics.WithWebhookRoutes([]pkgmetrics.WebhookRoute{{Urls: []string{webhookURL}}}),
    pkgmetrics.WithDiagnosisThresholds(pkgmetrics.DiagnosisThresholds{
        P99Warn:     0.5,
        P99Critical: 1.0,
        // 未设置的字段回落默认值
    }),
)
```

- **webhookRoutes 无有效路由** → 不启动，打印 WARN 留痕（yml 不入库，静默返回会让运维误以为在跑）
- **interval ≤ 0** → 默认 60s；**< 10s** → 钳到 10s（企微限频 20 条/分钟）
- **幂等**：重复调用只生效一次
- 停止：`pkgmetrics.StopReporter()`（等待在途推送结束）

### 双节奏

| 节奏 | 间隔 | 行为 |
|------|------|------|
| 周期报告 | 配置值（默认 60s） | 完整报告，含运行时指标 |
| 快速巡检 | 5s | 诊断结论**变化**且进入异常时即时补推（防抖 30s），异常秒级发现 |

关键不变量：`prev`/`prevPeriodic`/`lastCode`/`lastFastAt`/`lastPeriodicAt` **只在推送成功后推进**（例外：fastCheck 结论未变、恢复、被指纹收敛抑制时会按**样本数**推进快照基准——累积约 `MinSamples` 个样本才重置，既让低流量接口能累积到样本门槛，又避免差分跨几小时被历史正常流量稀释；详见「双节奏快照隔离」）。推送失败、防抖中、失败退避中保留现场，下个巡检点按同一窗口重试，否则一次推送失败会吞掉异常告警。

**采集源分离**：周期报告读 **Default**（含 `go_goroutines`/`go_memstats` 运行时，60s 一次 STW 可接受）；5s 快巡读 **Fast**（只含自定义指标，避免 `ReadMemStats` 触发 STW）。

### 报告渲染能力

| 能力 | 说明 |
|------|------|
| 组件分组 | `componentSpecs` 按 HTTP/数据层/消息/基础设施/运行时分组，未识别指标进【其他】兜底（不静默丢失） |
| 多 label counter | 除 `result` 外的末位维度分布（如 `status`）按值降序 top3：`117 次 · 200=100 · 502=17` |
| 多 label gauge | 逐 key 渲染（首维度压缩）：`a:80=1, b:80=0`，不再只取第一个值 |
| 分链下钻 | `DurationsByLabel` 按首个业务维度合并次要维度（result/status）后算 P99，2~6 链按 P99 降序 top3：`P99 7.30s · 分链 notify=9.10s, api=977.5ms`——聚合口径会稀释慢链 |
| 单位 | `componentSpec.unit`：如 `uptime` 显示"8 分钟"而非"8 次"；耗时分级 μs/ms/s |

---

## 3. 指标口径约定（全仓统一）

**这是本包最重要的约定，所有埋点必须遵守：**

### result label：只有 `ok` / `error`

```go
result := "ok"
if err != nil {
    result = "error"
}
```

例外归一化（采集层自动处理，埋点方无需关心）：

| 来源 | 原始 label | 归一化后 |
|------|-----------|---------|
| 全仓业务指标 | `result=ok/error` | 原样 |
| gRPC provider | `grpc_code=OK` | `result=ok` |
| gRPC provider | `grpc_code=Internal` 等 | `result=error` |

### 语义边界（什么算 error）

| 场景 | 记法 | 理由 |
|------|------|------|
| Redis GET miss（`redis.Nil`） | `ok` | 正常结果，生产 miss 率高，计 error 会打满错误率 |
| 分布式锁竞争失败（TryLock） | `ok` | 正常竞争结果 |
| 分布式锁阻塞获取失败（Lock） | `error` | 阻塞锁拿不到 = 故障，必须可见 |
| 定时任务 panic | `error` | 静默故障 |
| 配置回调 panic | `error` | 配置已变但业务没生效 |
| HTTP 4xx/5xx / transport 失败 | `error` | status 是协议事实，另存 `status` label |

### 单位

- 耗时指标：**秒**（`*_duration_seconds`），后缀必须是 `_duration_seconds`
- 累计计数：**`_total`** 后缀的 Counter
- 字节数：`*_bytes`，绝不混入耗时集合（否则会被渲染成毫秒、按错误率误诊）

### 高基数防护

- gin 的 `path` label 必须用路由模板（`/users/:id`），不能用原始路径——否则每个 ID 一条 series 撑爆 Prometheus
- label 值不含逗号/等号（`labelsKey` 用 `k=v,k=v` 拼接做差分）

---

## 4. 组件指标清单

### 接入层（HTTP/gRPC）

| 指标 | 类型 | labels | 来源 |
|------|------|--------|------|
| `http_request_duration_seconds` | Histogram | status, path, method, result | gin 中间件 |
| `http_request_count_total` | Counter | 同上 | gin 中间件 |
| `http_request_size_bytes` / `http_response_size_bytes` | Summary | 同上 | gin 中间件 |
| `uptime_total` | Counter | — | gin 中间件（每分钟 +1） |
| `http_client_duration_seconds` | Histogram | method, status, result | gohttp 出站 |
| `grpc_server_handling_seconds` | Histogram | grpc_type, grpc_service, grpc_method | gRPC server |
| `grpc_server_handled_total` | Counter | 同上 + grpc_code | gRPC server |
| `grpc_client_handling_seconds` | Histogram | grpc_type, grpc_service, grpc_method | gRPC client（WithClientHandlingTimeHistogram，与 server 对称） |
| `grpc_client_handled_total` | Counter | 同上 + grpc_code | gRPC client |
| `grpc_server_active_connections` | Gauge | — | gRPC server（CustomListener 计数） |
| `grpc_client_active_connections` | Gauge | — | gRPC client（stats.ConnBegin/End 计数，与 server 对称） |

### 数据层

| 指标 | 类型 | labels |
|------|------|--------|
| `redis_operation_duration_seconds` | Histogram | op, result |
| `cache_operation_duration_seconds` | Histogram | op, result |
| `cache_hit_total` / `cache_miss_total` | Counter | op（命中率独立计数，不进 result） |
| `db_query_duration_seconds` | Histogram | op, result |
| `es_operation_duration_seconds` | Histogram | op, result |
| `es_connected` | Gauge | cluster：连通性（1=可达，0=不可达，每30s Ping探活，掉0告警） |
| `query_build_duration_seconds` | Histogram | result |

### 消息 / 任务

| 指标 | 类型 | labels |
|------|------|--------|
| `rabbitmq_connected` | Gauge | url：连接状态（1=已连接，0=断开，掉0告警） |
| `rabbitmq_reconnect_count_total` | Counter | url, result：重连次数（网络故障信号） |
| `rabbitmq_queue_messages` | Gauge | queue：队列积压深度（每 30s 采集，下游跟不上信号） |
| `rabbitmq_publish_duration_seconds` | Histogram | exchange, result |
| `rabbitmq_consume_duration_seconds` | Histogram | queue, result |
| `kafka_publish_duration_seconds` | Histogram | topic, result |
| `kafka_consume_duration_seconds` | Histogram | topic, result |
| `gows_local_connections` / `gows_remote_uids` | Gauge | —：WebSocket 连接数与远端 UID 数 |
| `cron_task_duration_seconds` | Histogram | task, result |

### 基础设施

| 指标 | 类型 | labels |
|------|------|--------|
| `lock_acquire_duration_seconds` | Histogram | backend, result |
| `etcd_token_refresh_total` | Counter | result |
| `etcd_connected` | Gauge | endpoint：grpc 连接状态（1=Ready，30s 本地探活，掉0告警） |
| `nacos_config_fetch_duration_seconds` | Histogram | result |
| `nacos_config_callback_total` | Counter | result |

### 运行时

| 指标 | 类型 | 说明 |
|------|------|------|
| `logger_dropped_entries_total` | Counter | 异步缓冲区满丢弃条数（自定义 Collector） |
| `logger_router_active_loggers` | Gauge | 活跃 logger 数 |
| `sms_send_duration_seconds` | Histogram | provider, result：短信外呼耗时（验证码/通知通道故障信号） |
| `email_send_duration_seconds` | Histogram | provider, result：邮件外呼耗时 |
| `sentinel_block_total` | Counter | type, result：限流(flow)/熔断(circuit_breaking)拦截次数（P0 容量信号） |
| `panic_recovered_total` | Counter | component, result：gRPC/gin panic 恢复（P0 盲区补齐） |
| `request_timeout_total` | Counter | component, result：gRPC/gin 超时（P1 早期劣化信号） |
| `request_retry_total` | Counter | component, result：gRPC 重试次数（P1，result=error 进诊断） |
| `db_pool_open_connections` / `db_pool_in_use_connections` | Gauge | db：连接池当前状态（P1，InitDB 后自动登记） |
| `db_pool_wait_count_total` / `db_pool_wait_duration_seconds_total` | Counter | db, result：等待连接累计（result=error 进诊断，连接池耗尽预警） |
| `redis_pool_total_conns` / `redis_pool_idle_conns` | Gauge | pool：Redis 连接池水位 |
| `redis_pool_wait_count_total` / `redis_pool_wait_duration_seconds_total` / `redis_pool_timeouts_total` | Counter | pool, result：Redis 等待/超时（连接池耗尽预警） |
| `gogroutine_pool_running` / `gogroutine_pool_capacity` / `gogroutine_pool_waiting` | Gauge | name：协程池水位（waiting>0 = 池饱和信号） |
| `go_*` | — | GoCollector，仅进 Default（见 §7） |
| `metrics_reporter_push_total` | Counter | 报告器自监控，**纯 URL 粒度**（result=ok/error/partial，见 §8） |
| `metrics_reporter_push_skipped_total` | Counter | 报告器自监控，**按次**（reason=unrouted，无路由跳过） |
| `metrics_reporter_last_push_timestamp_seconds` | Gauge | 报告器自监控 |

---

## 5. 诊断引擎（SLI/RED 统一数据层 + SLO 独立能力）

窗口增量自动诊断，**无需指标名白名单**——遍历所有组件指标：

```go
diag := pkgmetrics.Diagnose(snapshot)                    // 默认阈值
diag := pkgmetrics.DiagnoseWithThresholds(snapshot, th)  // 配置 DTO（warn/critical 双档）
```

### 核心抽象（大厂 SRE 标准）

| 类型 | 文件 | 职责 |
|------|------|------|
| `SLI` | `sli_compute.go` | 服务等级指标：`ComputeSLI(s, scope, windowSec)` 从直方图算可用性/P99/QPS |
| `RED` | `red_metrics.go` | RED 三元组：`ComputeRED(s, scope, windowSec)`，报告渲染与诊断共用口径 |
| `SLO` | `slo_evaluate.go` | 服务等级目标：`EvaluateSLO(sli, slo)` 评估达标、错误预算、**BurnRate** |
| `SLOResult` | `slo_evaluate.go` | 评估结果：达标状态、剩余预算、燃烧速率、告警原因 |

**设计要点（诚实边界）**：
- 诊断引擎以 **SLI 为统一数据层**（`sliFromAgg` 与 `ComputeSLI` 共用口径），
  告警判定仍用 `DiagnosisThresholds` 的 **warn/critical 双档**——因为 SLO 是单目标模型，
  而 webhook 路由需要分级。
- `DiagnosisThresholds.ToSLO()` 提供 DTO→SLO 转换（errRate 5% → Availability 0.95），
  供业务方调用 `EvaluateSLO` 时复用，无需自己写映射。
- **单窗口 BurnRate 不参与告警**：单窗口快照下 BurnRate = 错误率/允许错误率，
  只是错误率的线性变换，无独立信息量；`EvaluateSLO` 输出的 `SLOResult.BurnRate`
  供业务方按自身 SLO 目标自行判定。**框架告警用的是多窗口 BurnRate**
  （`BurnRateTracker`，5m + 1h 联合判定，见 §告警治理与 `WithBurnRateAlerting`），
  两者不是同一实现，不要因为单窗口线性变换就以为框架仍不支持 BurnRate 告警。

### 默认 SLO 基线（`DiagnosisThresholds.ToSLO()` 的等价表达）

| 配置字段（yml SLO 语义） | 默认 | 等价旧口径 |
|------|------|------|
| `AvailabilityWarn` | 0.95 | `ErrRateWarn` 0.05 |
| `AvailabilityCritical` | 0.80 | `ErrRateCritical` 0.20 |
| `LatencyP99Warn` | 1.0s | `P99Warn` 1.0s |
| `LatencyP99Critical` | 5.0s | `P99Critical` 5.0s |
| `MinSamples` | 10 | 样本 < 10 不诊断（防偶发单次失败刷告警） |

零值字段自动回落默认值（`normalize`），只覆盖需要的字段即可。

### Gauge 类阈值

Gauge 不差分（是当前值），错误率/P99 口径不适用——按 `above` 规则判定（值超过阈值即告警）。
阈值两层来源，**yml 配置优先**：

| 来源 | 说明 |
|------|------|
| `metrics.gaugeAbove`（yml） | key=指标名（base），value=阈值；覆盖内置默认值；改完跑 `make update-config` |
| `componentSpecs.gaugeRule` | 框架内置默认值（如 `db_pool_in_use_connections` 默认 100） |

- `eqZero` 规则框架支持但默认未启用——启动初期连接数=0 是正常状态，直接启用会误报
- 未知 `gaugeRule.kind` 在启动时打 ERROR（配置错误不静默运行）
- 业务也可用 `DiagnosisHook` 完全接管 Gauge 判定

### Counter 类错误

`etcd_token_refresh` / `nacos_config_callback` 等低频静默故障指标是 Counter，不走 P99：

> **速率判定按链路显式授权**：诊断输入有两条独立元数据——`WindowSec`（窗口秒数）与 `RateEligible`（是否被授权按速率降噪）。链路身份**不由窗口时长猜测**：
> - `RateEligible=false`（秒级快巡链 / 首推全量累计 / 直接调用 `Diagnose`）：**任何窗口都不做速率抑制，出现即告警**。快巡窗口因样本累积超过 30s 也不改变身份——用窗口时长猜链路身份，正是上一版让 12 次/分持续故障被静默的根因。
> - `RateEligible=true`（周期报告链的真实窗口增量）+ `WindowSec >= counterRateMinWindowSec`（30s）：错误速率 ≥ `counterRateWarn`（次/分钟）才 warn。
> - `WindowSec < 30s` 即使被授权也不折算：单次错误换算速率会虚高（1 次/5s = 12 次/分）。这是**数据有效性保护**，不是链路开关。
>
> 旧版在 5s 快巡把「次/分钟」阈值当「次/5s」绝对次数用（阈值放大约 12 倍），又指望"周期报告长窗兜底、不漏报"，而周期链诊断**只经 `periodic` 路由外发**——按 §8.1 关闭 `periodic` 后两条链同时静默（实测 5s/1 次判 OK、30s/6 次判 Warn）。现在秒级链路只负责不漏报，降噪统一交给 `alertConvergeSec` 指纹收敛 + 30s 防抖；未授权时描述不打印"速率"字样，避免伪装成已降噪。**`counterRateWarn` 配正数与「只留 `alert` 路由」不冲突，无需设 `-1`**。
>
> **单一正数阈值**：`counterRateWarn` 不配置（0）用框架基线 **3 次/分**；正数覆盖；负数 / NaN / ±Inf 一律是配置错误，回落基线并留启动 WARN（`+Inf` 会让 `ratePerMin < 阈值` 恒真 → Counter 静默故障永不告警）。没有"关闭速率判定"这个开关——不想降噪由未授权链路（快巡）天然保证，不需要额外配置态。
>
> **首推不判速率是技术必需**（不是兼容）：`prev=nil` 时 delta 是全量累计值而非窗口增量，用名义窗口折算会把历史累计错误当成 30 秒内的爆发，速率严重高估 → 误告警。

### 告警治理（收敛 / KPI / 多窗口 BurnRate）

- **指纹收敛（需显式启用）**：`WithAlertConvergeWindow`（yml `alertConvergeSec`，**默认 0 = 不收敛**，每次异常复发都告警；配置正数如 `300` 才启用收敛；负数与 0 等效）——启用后同一 `diag.Code` 恢复后短时间内再次出现不重复推送；窗口过期后异常仍在则正常告警。**critical 不参与收敛**（P0/P1 必须立刻触达），只压 warn 级抖动噪声。收敛期间不更新 `lastCode`（窗口过期后仍要能推），但**照常推进 `prev`/`lastFastAt`**：否则窗口过期后的告警差分会跨整个收敛窗口，错误率被期间正常流量稀释。
- **治理 KPI**：**仅周期报告**末尾输出 `📈 告警治理：推送 N · 收敛抑制 M（抑制率 X%）· 夜间误报率 Y%`。抑制率 = 被收敛抑制 /（推送 + 抑制）；夜间误报率 = 夜间告警后短时间内（默认 5 分钟，独立于收敛开关）恢复的比例（22:00–08:00）。**收敛抑制按"复发事件"计一次**——收敛分支不更新 `lastCode`，同一复发会被 5s 巡检反复命中，若按巡检轮次累加，5 分钟窗口内会记约 60 次，抑制率虚高到完全失真。计数为进程内累计，重启清零。**刻意不进即时告警正文**——告警正文逼近企微 1800 字节截断线，追加治理统计会把真正的异常明细截掉。
- **多窗口 BurnRate**：`BurnRateTracker` 按周期差分累积入口 SLI，短窗 5m + 长窗 1h 同时 ≥ `BurnRateCritical`（**默认 14.4x，与 `DiagnosisThresholds` 解耦**——用 `ToSLO()` 推导会得到 `ErrRateCritical/ErrRateWarn = 4x`，等于"错误率到 20% 就确认"，失去多窗口过滤抖动的意义）才确认；报告末尾输出 `🔥 BurnRate：5m ... · 1h ...`。默认只在报告展示，`WithBurnRateAlerting(true)`（yml `burnRateAlerting: true`）才并入告警诊断；并入时**合并而非替换**业务诊断，保留 `Desc/Details` 里的故障定位信息，**Code 为组合指纹**（业务 Code + `burn-rate:multi-window`）——若统一改成固定指纹，BurnRate 持续告警期间业务诊断变化会被 `fastCheck` 的"Code 变化即推"机制吞掉，造成业务故障漏报。**`Availability=1`（零错误容忍）按"任何错误即告警"判定，不静默**——静默会让"配了 100% 可用性"的业务永远收不到告警且无任何提示；`Availability>1`/NaN 才不判定（避免误报）。
- **告警不允许静默吞掉**：`push` 无匹配路由时，周期报告视为配置选择跳过；**alert 类型返回 error**，让 `fastCheck` 保留 `lastCode/prev` 现场并下轮重试，同时计入 `push_skipped_total{reason="unrouted"}` 埋点（按次，与 `push_total` 的 URL 粒度分开，见 §8）。若返回 nil，`fastCheck` 会把该异常标记为"已推送"，恢复前永不再告警——分级路由 `levels` 一旦漏配某个级别，告警就无声消失。启动时另做 alert 路由的 warn/critical 级别覆盖校验并留 WARN。
- **部分送达视为已触达**：`PushToWebhookWithMentions` 拆多条时某条失败不中断后续条目，全部失败才返回原 error、部分成功返回 `ErrPartialPush`；`push` 把 `ErrPartialPush` 与"部分目标失败"都视为告警已送达（推进状态、不进退避），只留 WARN 日志。否则上层会保留现场并在下轮重试，把已成功送达的条目**重复推送**一遍（拆多条 + 企微限频 20 条/分钟下极易触发）。自监控上 `ErrPartialPush` 单列 `push_total{result="partial"}`：记成 `ok` 会把降级当完全成功（失败率低估），记成 `error` 又与"全部失败"混淆；`last_push_timestamp_seconds` 仍刷新（确有消息送达，报告器没停摆）。
- **双节奏快照隔离**：周期报告（`GatherDefault`，含 `go_*`/`process_*`）与 fastCheck（`GatherFast`）各用自己的 `prevPeriodic` / `prev` 和窗口基准（`lastPeriodicAt` / `lastFastAt`）。共用会让周期报告把 default-only 累计指标当窗口增量（报告数字失真）。fastCheck 的快照基准在"结论未变"时按**样本数**推进（累积约 `MinSamples` 个样本才重置）：每轮固定清零会让中低流量接口的错误率诊断永远被样本不足挡住（MinSamples 无法满足，低 QPS 接口永不告警）；从不推进又会让突发错误被历史正常流量稀释。推送失败路径不推进基准，"失败保留现场、下轮重试"语义不变。
- **采集失败主动告警**：`gatherFast`/`gatherPeriodic` 连续失败 3 次（约 15s）会通过 alert 路由推 `metrics-collector-down` Critical 告警。否则采集链断了根本没有快照可诊断，群里安静会被误读为"业务正常"，实际是监控已经瞎了。**两条链各自独立计数**（读的是不同 Registry，共用会让 5s 一次的 fastCheck 成功把周期链失败次数清零而漏报）；该告警用独立时间戳按**固定 5 分钟**节流，与收敛开关解耦——`alertConvergeSec` 配 0 或负数（不收敛）时若沿用收敛窗口（值为 0）会退化成每 5s 刷一条 Critical。
- **夜间时区可配置**：`WithNightTimezone`（yml `nightTimezone: "Asia/Shanghai"`）指定夜间误报率的判定时区，空=服务器本地时区。UTC 服务器 + 东八区值班人必须显式配置，否则 22:00–08:00 窗口整体偏移 8 小时，KPI 失去意义。非法时区名留 WARN 并回落本地时区，不打挂服务。
- **首推不采样 BurnRate**：首推 delta 是全量累计，"近 60s"只是名义窗口；把它当成 60s 样本灌进 `BurnRateTracker` 会污染长窗 1h 内所有样本，且进程运行越久污染越重。只有第二次及以后的真实窗口增量才 `Observe`。

### 配置发布链路（上线必读）

**代码改造不会自动生效，必须同步配置。** 这是"改了但线上没变化"最常见的根因：

| 载体 | 是否入库 | 作用范围 |
|------|----------|----------|
| `sunshine/configs/serverNameExample.yml` | 是 | 框架模板，随代码发布 |
| `fuliApiGo/configs/fuliApiGo.yml` | **否**（`.gitignore:31` 忽略） | **配置源**：本地编辑后复制到 Nacos 发布 |
| `fuliApiGo/configs/fuliApiGo_cc.yml` | 是 | 只含 Nacos 连接信息，不含业务配置 |
| Nacos `dataID: fuliApiGo` | 配置中心 | **生产实际配置来源** |

**发布方式**：改 `fuliApiGo/configs/fuliApiGo.yml` → 复制到 Nacos `dataID: fuliApiGo` → 重启服务（`metrics.enabled` 为启动生效，无热更新）。生产容器以 `-enable-cc -c configs/fuliApiGo_cc.yml` 启动（见 `scripts/build/Dockerfile`、`deployments/kubernetes/fuliApiGo-deployment.yml`），运行时只从 Nacos 取配置。因此**阈值 / 收敛窗口 / 夜间时区 / BurnRate 开关 / 告警群拆分**都必须随 yml 一起复制进 Nacos 才会生效；只发版不同步配置，改造等于零效果。

> **框架升级强契约（编译期，不只是运行期）**：`internal/config/metrics_reporter.go` 是随 `sunshine config --server-dir` 分发到业务项目的模板文件，直接引用 `counterRateWarn` / `alertConvergeSec` / `burnRateAlerting` / `nightTimezone` 四个生成字段。业务 yml 若未同步这 4 个键，`make update-config` 生成的 `Metrics` 结构体会缺字段，模板复制过去后**编译直接失败**（不会静默回落默认）。因此升级 sunshine 时，业务侧必须同步 yml 的 metrics 段并重新生成配置结构体再编译。另外 `mentions` 的类型由 yml 内容推断（空数组 → `[]interface{}`、字符串数组 → `[]string`），模板用 `toStringSlice(any)` 兼容两种生成结果，不要改回具体类型，否则某侧重新生成配置后即断构建。

`StartMetricsReporter` 的 `warnIfMetricsConfigStale` 会在启动时检测两类漂移并留 WARN：治理字段全为默认值、周期报告与告警路由指向同一 webhook。看到任一条即说明复制的是旧版配置。检测只 WARN 不阻断——零值是"用框架默认"的合法语义，不能据此判定故障。

> 安全：`fuliApiGo.yml` 含 webhook key 等真实凭据，已被 `.gitignore` 排除、禁止入库；对外只提交占位值。

### 诊断结论结构

```go
type Diagnosis struct {
    Level   DiagnosisLevel // OK / Warn / Critical
    Code    string         // 稳定异常标识（不含计数），如 "redis:err-rate>5%"
    Desc    string         // 最严重项描述
    Details []string       // 全部异常（多组件同时异常时不吞）
}
```

`Code` 只取**最严重的一项**，供快速巡检判断"结论是否变化"（code 变了才即时推送，防刷屏）；`Details` 展示全景，不参与变化检测。

---

## 6. HTTP 暴露端点

**全仓只从这里拿 handler，不要直接用 `promhttp`：**

```go
pkgmetrics.Handler()     // 全部指标（含 go_* 运行时）——常规 /metrics 用这个
pkgmetrics.FastHandler() // 仅自定义指标（无 go_memstats）——内部诊断/巡检端点
```

注册到路由：

```go
mux.Handle("/metrics", pkgmetrics.Handler())
```

---

## 7. 双 Registry 设计（为什么有 Default + Fast）

| Registry | 内容 | 用途 |
|----------|------|------|
| **Default** | 全部指标 + `go_*` 运行时 | `/metrics` 端点拉取 |
| **Fast** | 仅自定义指标 | 5s 快速巡检 |

**为什么隔离**：读 `go_memstats_*` 会触发 `runtime.ReadMemStats` 的 **STW 停顿**。巡检每 5s 一次，读运行时指标会周期性卡住业务。所以 Fast Registry 只收自定义指标。

推论：**runtime 类指标必须用 `MustRegisterDefaultOnly`**（只进 Default），不能进 Fast。

---

## 8. 报告器自监控

报告器是"监控的监控"——它自身故障时若无指标，运维分不清"群里没消息"是业务正常还是报告器挂了：

| 指标 | 监控表达式 | 含义 |
|------|-----------|------|
| `metrics_reporter_push_total{result}` | **失败率（按实例）**：`sum by (instance) (rate(metrics_reporter_push_total{result=~"error\|partial"}[5m])) / sum by (instance) (rate(metrics_reporter_push_total[5m])) > 0.1` | 失败/降级突增 = webhook 故障/被限频/拆条部分失败（**纯 URL 粒度**，result=ok/error/partial 三态同单位；分母自动含三态，`unrouted` 不在内）。**多实例必须 `by (instance)`**，见 §8.1 |
| `metrics_reporter_push_total{result="error"}` | `rate(..._total{result="error"}[5m]) > 0` | 全部失败（每条拆条均未送达）：最严重，单独一条告警，与 partial 区分 |
| `metrics_reporter_push_total{result="partial"}` | `rate(..._total{result="partial"}[5m]) > 0` | 部分送达（拆条里至少一条失败）：降级信号，比 error 轻但仍需关注 |
| `metrics_reporter_push_skipped_total{reason}` | `rate(..._skipped_total[5m]) > 0` | 无路由跳过 = 分级路由 `levels`/`types` 漏配（**按次**，与 push_total 口径不同，勿混入失败率分母） |
| `metrics_reporter_last_push_timestamp_seconds` | `time() - ... > 180` | 报告器停摆（或从未成功推送） |

> **失败率口径说明**：`result` 是 `ok/error/partial` 三态，`error` 与 `partial` 都是「未完全送达」。
> 分子用 `result=~"error|partial"` **一次聚合**（不要写成两个 `sum` 相加——某实例没有 `partial` 序列时
> PromQL 向量匹配会得到空结果，整条规则静默失效）；分母 `sum by (instance) (rate(..._total[5m]))`
> 自动 = ok+error+partial（`unrouted` 在 `push_skipped_total`，不在分母）。只写
> `rate(...{result="error"}[5m]) > 0` 会漏掉「拆条部分失败」这类降级，失败率被低估。
>
> **多实例必须 `by (instance)`**：全局 `sum` 会把「1 台实例持续失败」被 N−1 台正常流量稀释掉 → 漏报。
> `instance` 标签由 Prometheus scrape target 自动附加，无需框架注入。见 §8.1。

### 8.1 多实例部署约束（框架层边界）

sunshine 是**底层框架**，`StartReporter` 是**进程内单例**：每个 fuliApiGo 进程各起一个 Reporter、各自的双节奏快照、
收敛指纹、BurnRate 样本与治理 KPI，并且**各自向同一 webhook 推送**。框架不做跨实例协调或选主。

| 约束 | 多实例下的后果 |
|------|---------------|
| N 个实例 = N 份周期报告 | 60s 间隔下每分钟 N 条（长报告还会按行/UTF-8 拆成多条），全部进同一个群 |
| N 个实例 = N 份同一故障告警 | 共享依赖（Redis/DB/Nacos）故障时 N 台同时诊断异常、同时推送近乎相同的告警 |
| 20 条/分钟是**群机器人全局额度** | 代码里的 `minReportInterval`(10s)、`fastPushDebounce`(30s)、`alertFingerprints` 收敛全是**进程内**限流，跨实例不叠加生效；N × 拆条数很容易打满额度 |
| 超限后会放大 | 企微限频返回 HTTP 200 + `errcode≠0` → 代码判为失败 → 记 `result="error"`、保留现场下轮重试 → 重试继续挤占额度，真正有价值的告警被挤掉 |
| 状态不共享 | 收敛指纹、BurnRate 样本、治理 KPI、`lastCode` 均为进程内累计，进程重启即清零；`📈`/`🔥` 行是**单实例视角**，不能当全局汇总读 |

**部署现状**（二进制 nohup 部署，非 K8s）：每台机器独立目录 `~/app/fuliApiGo-binary/`，
`run.sh` 先 `SIGTERM` 优雅退出（30s 超时才 `SIGKILL`）；所有实例经 `-enable-cc` 从**同一个** Nacos
`dataID: fuliApiGo` 取配置（单 dataID，做不了按实例差异化下发）；当前没有 Prometheus 采集端配置，
§8 的表达式要生效需先补 scrape，否则 `metrics_reporter_*` 指标只存在于进程内、不会被查询到。

**报告正文已带实例标识**：标题为 `📊 <appName> 指标报告 · <窗口> · <hostname>`，`instance` 取 `os.Hostname()`
（物理机/VM 主机名稳定，重启不变，可直接当实例 ID 用）。Prometheus scrape 时还会自动附加
`instance` target label。

**小规模部署推荐（≤5 台，实测最优）**：关掉 `periodic` 路由、**只保留 `alert`**，各实例直推、不做聚合。
理由：3~5 台下同一共享依赖故障最多 N 条告警，远低于企微群机器人 20 条/分钟限额；"N 台都报了"
本身即影响面信号；单机故障各推各的、标题带 hostname 正好定位。**不值得**为省 2 条告警引入 Redis
去重键或中心聚合服务（新故障面 + 主备 + 降级路径，成本远超收益）。对应取舍：治理 KPI（📈 行）
随周期报告关闭而不再展示；如需跨实例汇总/长期趋势/服务级 SLO，再按下方方案 4 接平台层。

**可选缓解方案（按落地成本排序，均需业务侧决策，框架不自动启用）**：

1. **配置差异化（当前架构下需先改下发链路）**：只给其中一台（或一小批）实例的 `webhookRoutes` 配真实 URL、
   其余留空 → `StartReporter` 无路由 no-op 并留 WARN。但 **Nacos 单 dataID 下所有副本共享同一份配置，
   现在直接做不到**：需先支持按实例下发（分 dataID）或用环境变量 / 启动参数按 hostname 覆盖 webhook 配置。
   代价是**只有那一台的视角**——其他实例独有的故障会漏，机器增减时需同步维护。
2. **只保留 `alert` 类型路由、去掉 `periodic`**（小规模部署已采用，见上方推荐）：省掉 N 份周期报告刷屏，
   但共享依赖故障仍会 N 条告警；N ≤ 5 时这点重复可接受。
3. **调大 `interval`（如 300s）+ 收敛拆条**：降低总量，属缓解不治本。
4. **接入平台层（多副本正解，推荐）**：先补 Prometheus 采集，周期报告与治理 KPI 交给长期存储 + Grafana
   做多副本聚合；告警走 Alertmanager 的 group / inhibit / 去重后再推企微。跨实例去重需要共享状态，
   **无法用进程内状态干净解决**，这是架构边界不是代码缺陷。

> 配置一致性：sunshine 的 metrics 段只在**启动时**读取（热更新已移除，见 §10），改阈值/路由需重启全部实例；
> 逐台重启期间新旧行为会短暂混跑（非 K8s 滚动发布）。`staleConfigHints` 会在启动时提示配置中心是否同步了新版 metrics 段。

---

## 9. 架构边界（为什么有些东西不进本包）

| 关注点 | 归属 | 理由 |
|--------|------|------|
| promhttp 暴露入口 | **本包** `Handler()` | 通用 HTTP 暴露能力，任何指标都用，统一后加认证/限流只改一处 |
| gRPC provider（`go-grpc-middleware/providers/prometheus`） | `pkg/grpc/metrics` | 它是"指标 + interceptor 行为"复合体，属 gRPC 适配层专属依赖；搬进本包会让底层通用包反向依赖 gRPC 语义 |
| gRPC 指标口径 | **本包**采集层归一化 | `grpc_code` → `result`，让 grpc 指标接入统一诊断/渲染（见 §3） |

**注册与暴露路径已全仓统一**：所有包走 `pkgmetrics.MustRegister*` + `pkgmetrics.Handler()`，无独立 registry、无散落的 promhttp。

---

## 10. 常见问题

**Q：Vec 无样本时 Gather 采不到，测试怎么验证注册？**
A：用 `Default().HasMetric(name)` 精确查询（无副作用）。不要用 Gather（无样本不 emit，会假阳性），也不要用"同名冲突 panic"反证（有副作用）。

**Q：为什么我的指标没出现在报告里？**
A：按序排查：
1. 是否注册进 Fast？（`HasMetric` 查）
2. 是否有样本？（Vec 无样本不 emit）
3. 指标名 base 是否在 `componentSpecs`？不在会走 `renderUnrecognized` 兜底（有展示但无中文标签/分组）
4. 耗时指标后缀必须是 `_duration_seconds`，Counter 必须 `_total`，否则 `metricBase` 提取不出 base

**Q：重复注册会 panic 吗？**
A：同 collector / 同名同定义 → 静默忽略（幂等）。同名**不同** help/labels → panic（真实配置错误，两包各定义一版必须暴露）。

**Q：为什么报告里显示"近600秒"而不是"近10分钟"？**
A：窗口 = 配置间隔 + 采集/推送耗时，几乎不可能精确整除。恰为整分钟才显示分钟（见 `FormatIntervalText`），这是正常现象。

**Q：从旧版 `app.enableMetrics` 迁移要注意什么？**
A：旧字段已**物理合并**到 `metrics.enabled`，迁移清单（三处都要改，漏了会被 YAML **静默忽略**为 false）：
1. 业务项目 yml：`app.enableMetrics` → `metrics.enabled`
2. Nacos 配置中心的配置项（dataID 对应 yml）
3. K8s ConfigMap 里的配置
同时旧版的"指标热更新"能力**已移除**（`metrics.SetMetricsEnabled` 等接口已删除），开关只在启动时读取。

---

## 附：目录结构

| 文件 | 职责 |
|------|------|
| `registry.go` | 统一注册中心（双 Registry、便捷 API、HasMetric） |
| `handler.go` | promhttp 单一暴露入口 |
| `collect.go` | Gather → 结构化快照（含 grpc_code 归一化、DurationsByLabel 按 label 双写） |
| `delta.go` | 窗口差分（累计→增量，重置兜底） |
| `diagnose.go` | 诊断引擎（阈值可配、Counter 错误） |
| `render.go` | 报告渲染（组件分组、多 label 分布/分链下钻、兜底展示） |
| `report.go` | 报告器（双节奏、状态推进、自监控） |
| `webhook.go` | 企微推送（errcode 判定、脱敏、截断） |
| `format.go` | 格式化（时长/窗口/字节） |

包级设计说明与核心不变量见 `collect.go` 的 package 注释。
