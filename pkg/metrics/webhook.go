package metrics

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// ============================================================================
// 企业微信机器人推送。
//
// 关键口径（从网关移植，线上验证）：
//   - 只有 HTTP 200 且 errcode=0 才算送达——企微在限频/机器人被移除/key 失效时
//     仍返回 HTTP 200 + errcode!=0，只看状态码会把失败当成功，告警静默丢。
//   - 错误信息必须脱敏：URL 含 key，进日志会泄露。
//   - content 超长时按行/UTF-8 边界拆成多条（每片 ≤ 1800 字节，企微 text 上限 2048），
//     不再静默截断——截断会丢末尾的 goroutine/堆内存等排障上下文。
// ============================================================================

const (
	// webhookTimeout 单次推送 HTTP 超时（非主链路，短超时即可）。
	webhookTimeout = 5 * time.Second
	// maxContentLen 企业微信 text content 字节上限 2048，留余量。
	maxContentLen = 1800
)

// webhookClient 报告器专属 HTTP client（大厂标准）：
//   - 独立 Transport：不与业务共享 http.DefaultClient 的连接池，
//     避免报告推送占用/污染业务连接，也避免业务侧改全局 Transport 影响报告；
//   - 开启 keep-alive 复用：周期推送走同一 host，复用 TCP 连接降低延迟与 TIME_WAIT；
//   - 限制空闲连接：报告器低频（60s），少量空闲连接即可。
var webhookClient = &http.Client{
	Timeout: webhookTimeout,
	Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          4,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   3 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	},
}

// webhookKeyPattern 匹配 webhook URL 中的 key 参数（脱敏用）。
var webhookKeyPattern = regexp.MustCompile(`(?i)([?&]key=)[^&\s"']+`)

// PushToWebhook 把报告文本 POST 到企业微信机器人。
// 返回 error 供调用方决定是否提交窗口状态。
// 保持原有签名（无 @ 人）——需要 @ 时用 PushToWebhookWithMentions。
func PushToWebhook(ctx context.Context, webhookURL, content string) error {
	return PushToWebhookWithMentions(ctx, webhookURL, content, nil)
}

// webhookPayload 企微 text 消息体。
// mentioned_list 用 omitempty：无 @ 人时不输出该字段，企微按纯文本消息处理。
type webhookPayload struct {
	MsgType string `json:"msgtype"`
	Text    struct {
		Content       string   `json:"content"`
		MentionedList []string `json:"mentioned_list,omitempty"`
	} `json:"text"`
}

// ErrPartialPush 标记"多条/多目标中部分已送达"。
// 调用方应视为告警已触达（推进状态），否则上层会保留现场并在下轮重试，
// 把已成功送达的条目重复推送一遍——拆多条 + 企微限频 20 条/分钟下极易触发。
var ErrPartialPush = errors.New("partial push")

// PushToWebhookWithMentions 推送文本并 @ 指定成员（企微 userid 列表，如 ["zhangsan", "@all"]）。
// mentions 为空时行为与 PushToWebhook 完全一致。
// 部分条目失败不中断后续条目，尽量把其余条目送达：
// 全部失败返回原 error；部分成功返回 ErrPartialPush 包装。
// 【注意】ErrPartialPush 由调用方视为"告警已触达"（推进状态、不重试）——
// 下轮重试会把已成功送达的条目重复推送一遍（见 ErrPartialPush 注释与 report.go 的 push）。
func PushToWebhookWithMentions(ctx context.Context, webhookURL, content string, mentions []string) error {
	// 报告完整送达：超长时按行边界拆成多条（每条带 i/N 标识），
	// 不再静默截断——截断会丢失末尾关键上下文（如 goroutine/堆内存），
	// 值班人看到半截报告无法排障。@ 只挂第一条（不是最后一条）：
	// 企微 20 条/分钟限频下尾部条目更容易失败，@ 挂最后一条会让尾部失败时
	// @all 完全失效（消息进了群但没人被提醒）；第一条带标题+(1/N)，
	// 值班人一眼识别告警。仍只 @ 一次，不刷屏。
	parts := splitReport(content, maxContentLen)
	var errs []string
	for i, part := range parts {
		var partMentions []string
		if i == 0 {
			partMentions = mentions
		}
		if err := pushSingle(ctx, webhookURL, part, partMentions); err != nil {
			errs = append(errs, fmt.Sprintf("第%d/%d条: %s", i+1, len(parts), err))
			continue
		}
	}
	if len(errs) == 0 {
		return nil
	}
	joined := strings.Join(errs, "; ")
	if len(errs) == len(parts) {
		return fmt.Errorf("全部 %d 条推送失败: %s", len(parts), joined)
	}
	return fmt.Errorf("%w（%d/%d 条已送达）: %s", ErrPartialPush, len(parts)-len(errs), len(parts), joined)
}

// groupLines 按预算把行分组成多个片段；单行超预算时按 UTF-8 边界硬切。
// 从 splitReport 抽出（认知复杂度收口），逻辑保持原样。
func groupLines(lines []string, budget int) [][]string {
	var parts [][]string
	var cur []string
	curLen := 0
	for _, line := range lines {
		lineLen := len(line) + 1 // +1 for \n
		// 单行超限（极端长 label）：按 UTF-8 边界硬切成多片。
		// 【旧 bug】原来只 append(truncateUTF8(line, budget)) 一次就 line=""，
		// 后半段整行静默丢弃——极端长 label 报告会缺内容且无人察觉。
		if lineLen > budget {
			if len(cur) > 0 {
				parts = append(parts, cur)
				cur, curLen = nil, 0
			}
			for len(line) > budget {
				cut := budget
				for cut > 0 && !isUTF8Start(line[cut]) {
					cut--
				}
				if cut <= 0 {
					cut = budget // 极端防御：全行是非法 UTF-8 时按字节切
				}
				parts = append(parts, []string{line[:cut]})
				line = line[cut:]
			}
			if line != "" {
				cur = []string{line}
				curLen = len(line) + 1
			}
			continue
		}
		if curLen+lineLen > budget && len(cur) > 0 {
			parts = append(parts, cur)
			cur, curLen = nil, 0
		}
		cur = append(cur, line)
		curLen += lineLen
	}
	if len(cur) > 0 {
		parts = append(parts, cur)
	}
	return parts
}

// splitReport 按行边界把报告拆成多条，每片 ≤ maxBytes（含 i/N 标识前缀）。
// 【大厂标准】不切断 UTF-8 字符、不切断行——半行内容比没有更糟。
func splitReport(content string, maxBytes int) []string {
	if len(content) <= maxBytes {
		return []string{content}
	}
	lines := strings.Split(content, "\n")
	// 预留标识前缀空间：实际标题含应用名+窗口+hostname+ (i/N)，
	// 实测 "📊 fuliApiGo 指标报告 · 近299秒 · VM-240-7-centos (1/2)\n" ≈ 67 字节。
	// 旧值64预留不足 → 拆后第1条超1800 → pushSingle二次截断 → 末尾丢 "…"（踩坑）。
	// 用256覆盖长hostname/应用名，宁可多拆一条也不截字。
	const headerReserve = 256
	budget := maxBytes - headerReserve
	// 极端小 maxBytes 防御：budget<=0 会让下面 line[budget] 越界 panic，
	// 或 line="" 前陷入死循环。至少留 64 字节正文，超出部分由 splitOversized 兜底。
	if budget < 64 {
		budget = 64
	}
	parts := groupLines(lines, budget)
	if len(parts) <= 1 {
		return []string{content}
	}
	total := len(parts)
	out := make([]string, 0, total)
	for i, p := range parts {
		body := strings.Join(p, "\n")
		// 【格式统一】第1条正文已含完整标题（📊 xxx 指标报告 · 窗口 · host），
		// 只在标题行内插入 (i/N)，不另起一行——否则双标题（实测踩坑）。
		// 第2+条无标题（按行切分后落在中间），补一个同格式标题行带"续"。
		if i == 0 {
			if idx := strings.IndexByte(body, '\n'); idx > 0 {
				body = fmt.Sprintf("%s (%d/%d)%s", body[:idx], i+1, total, body[idx:])
			}
		} else {
			// 从第1片提取标题模板（应用名/host），保持三条标题一致
			title := reportTitle(parts[0])
			if title == "" {
				title = "📊 指标报告"
			}
			body = fmt.Sprintf("%s (%d/%d) 续%s%s", title, i+1, total, "\n", body)
		}
		out = append(out, body)
	}
	// 硬校验：标识加完后仍超限则说明 headerReserve 不够，按行边界二次切分，
	// 保证每条严格 ≤ maxBytes —— pushSingle 的 truncateUTF8 只作最后防线，不应触发。
	final := make([]string, 0, len(out))
	for _, part := range out {
		if len(part) <= maxBytes {
			final = append(final, part)
			continue
		}
		final = append(final, splitOversized(part, maxBytes)...)
	}
	return final
}

// splitOversized 按行边界把单条超限文本再切（防御性兜底）。
func splitOversized(text string, maxBytes int) []string {
	lines := strings.Split(text, "\n")
	var out []string
	var cur []string
	curLen := 0
	for _, line := range lines {
		need := len(line) + 1
		if curLen+need > maxBytes && len(cur) > 0 {
			out = append(out, strings.Join(cur, "\n"))
			cur, curLen = nil, 0
		}
		cur = append(cur, line)
		curLen += need
	}
	if len(cur) > 0 {
		out = append(out, strings.Join(cur, "\n"))
	}
	return out
}

// reportTitle 从报告首行提取标题（如 "📊 fuliApiGo 指标报告 · 近5分钟 · VM-240-7-centos"）
// 用于拆分后第2+条的标题行，保持三条格式一致。
func reportTitle(firstPart []string) string {
	if len(firstPart) == 0 {
		return ""
	}
	line := firstPart[0]
	// 去掉可能已有的 (i/N) 标识
	if i := strings.Index(line, " ("); i > 0 {
		return line[:i]
	}
	return line
}

// pushSingle 推送单条文本（原始逻辑，含 errcode 校验）。
func pushSingle(ctx context.Context, webhookURL, content string, mentions []string) error {
	var text struct {
		Content       string   `json:"content"`
		MentionedList []string `json:"mentioned_list,omitempty"`
	}
	text.Content = truncateUTF8(content, maxContentLen)
	if len(mentions) > 0 {
		text.MentionedList = mentions
	}
	payload, err := json.Marshal(webhookPayload{MsgType: "text", Text: text})
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, webhookTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhookURL, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := webhookClient.Do(req)
	if err != nil {
		// 保留 %w 的错误细节（timeout/连接拒绝等排障必需）；
		// 出口统一经 RedactWebhookError 脱敏，key 不会进日志。
		return fmt.Errorf("post webhook: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck // 关闭响应体的错误不影响结果

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return fmt.Errorf("read webhook response: %w", err)
	}

	// 关键：HTTP 200 还不够，必须 errcode=0（企微限频/失效仍返 200）
	var result struct {
		ErrCode int    `json:"errcode"`
		ErrMsg  string `json:"errmsg"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return fmt.Errorf("webhook 响应非 JSON (http %d): %s", resp.StatusCode, truncateUTF8(string(body), 200))
	}
	if result.ErrCode != 0 {
		return fmt.Errorf("webhook errcode=%d: %s", result.ErrCode, result.ErrMsg)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("webhook http %d", resp.StatusCode)
	}
	return nil
}

// RedactWebhookError 对错误信息脱敏（URL 含 key），供日志使用。
func RedactWebhookError(err error, webhookURL string) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	// 优先用正则脱敏（覆盖错误链中嵌入的 URL）
	redacted := webhookKeyPattern.ReplaceAllString(msg, "${1}***")
	// 兜底：直接替换完整 URL
	if webhookURL != "" {
		redacted = strings.ReplaceAll(redacted, webhookURL, MaskWebhookURL(webhookURL))
	}
	return redacted
}

// MaskWebhookURL 遮蔽 webhook URL 的 key 部分（日志/报告展示用）。
func MaskWebhookURL(raw string) string {
	if raw == "" {
		return ""
	}
	return webhookKeyPattern.ReplaceAllString(raw, "${1}***")
}

// truncateUTF8 按字节截断字符串（保留完整 UTF-8 字符），超长加省略号。
func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	// 为省略号（"…" = 3 字节）预留空间，确保结果不超 maxBytes。
	// 否则 s[:maxBytes] + "…" 会达到 maxBytes+2，超出企微 content 上限。
	limit := maxBytes - len("…")
	if limit < 0 {
		limit = 0
	}
	// 从 limit 往前退到字符边界
	cut := limit
	for cut > 0 && !isUTF8Start(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}

// isUTF8Start 判断字节是否为 UTF-8 字符起始字节（非 continuation byte）。
func isUTF8Start(b byte) bool {
	return b&0xC0 != 0x80
}

// IsWeComWebhookHost 判断 host 是否企业微信机器人域名（防误配推到外部）。
// 必须精确匹配（或标准子域后缀），不能用 Contains：
// "qyapi.weixin.qq.com.evil.com" / "evil-qyapi.weixin.qq.com" 含子串但属外部域名，
// 用 Contains 会把推送到攻击者的地址当成安全地址（仅 WARN 不阻断，等于防护失效）。
func IsWeComWebhookHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	const weComHost = "qyapi.weixin.qq.com"
	return host == weComHost || strings.HasSuffix(host, "."+weComHost)
}
