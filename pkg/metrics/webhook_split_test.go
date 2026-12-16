package metrics

import (
	"fmt"
	"strings"
	"testing"
)

// TestSplitReport 超长报告按行拆分，每条不超限、UTF-8完整、带i/N标识。
func TestSplitReport(t *testing.T) {
	// 短报告不拆
	short := "📊 fuliApiGo 指标报告\n✅ 正常"
	got := splitReport(short, 1800)
	if len(got) != 1 || got[0] != short {
		t.Errorf("短报告不应拆, got %d parts", len(got))
	}

	// 超长报告：每行100字节，25行 → 必拆多条
	var longBuilder strings.Builder
	longBuilder.WriteString("📊 fuliApiGo 指标报告\n")
	for i := 0; i < 40; i++ {
		longBuilder.WriteString(fmt.Sprintf("第%d行: %s\n", i, strings.Repeat("指标数据", 20)))
	}
	long := longBuilder.String()
	parts := splitReport(long, 1800)
	if len(parts) < 2 {
		t.Fatalf("超长报告应拆多条, got %d", len(parts))
	}
	// 每条不超限
	for i, p := range parts {
		if len(p) > 1800 {
			t.Errorf("第%d条超限: %d", i+1, len(p))
		}
		if !strings.Contains(p, fmt.Sprintf("(%d/%d)", i+1, len(parts))) {
			t.Errorf("第%d条缺标识", i+1)
		}
		if strings.ContainsRune(p, '\uFFFD') {
			t.Errorf("第%d条UTF-8损坏", i+1)
		}
		// 第1条标题内嵌标识，不应双标题（不出现"指标报告续"独立行）
		if i == 0 && strings.Contains(p, "指标报告续") {
			t.Errorf("第1条不应有独立续行标题: %q", strings.Split(p, "\n")[0])
		}
		// 第2+条应有续标题
		if i > 0 && !strings.Contains(p, "续") {
			t.Errorf("第%d条应标注续", i+1)
		}
	}
	// 内容不丢失：所有原始行都出现在某一条中
	joined := strings.Join(parts, "\n")
	for i := 0; i < 40; i++ {
		if !strings.Contains(joined, fmt.Sprintf("第%d行:", i)) {
			t.Errorf("丢失第%d行", i)
		}
	}

	// 极长单行（>budget）：硬切不超限、UTF-8完整
	huge := "📊 报告\n" + strings.Repeat("超长中文字", 1000)
	hp := splitReport(huge, 1800)
	if len(hp) < 2 {
		t.Fatalf("极长单行应拆, got %d", len(hp))
	}
	for i, p := range hp {
		if len(p) > 1800 || strings.ContainsRune(p, '\uFFFD') {
			t.Errorf("极长单行第%d条异常: len=%d", i+1, len(p))
		}
	}

	// 【内容完整性】旧实现切出第一段就 line="" 丢掉整行剩余——
	// 用纯 ASCII 单行验证切分后所有字符都在（中文会被切在词中间，计数不可靠）。
	asciiHuge := strings.Repeat("A", 3000)
	ap := splitReport("📊 报告\n"+asciiHuge, 1800)
	if got := strings.Count(strings.Join(ap, ""), "A"); got != 3000 {
		t.Errorf("极长单行内容丢失: got %d want 3000", got)
	}
}

// TestSplitReport_NoSecondTruncation 回归：报告总长略超1800时，
// headerReserve 不足会导致拆后第1条仍超限→pushSingle二次截断→末尾丢"…"。
// 实测 1832字节 + 长标题(fuliApiGo/VM-240-7-centos/近299秒) 踩坑。
func TestSplitReport_NoSecondTruncation(t *testing.T) {
	// 构造与实测类似的报告：长标题 + 中等长度行，总长约1832字节
	var b strings.Builder
	b.WriteString("📊 fuliApiGo 指标报告 · 近299秒 · VM-240-7-centos\n")
	b.WriteString("✅ 正常 · 入口 QPS 0.0 · 可用性 100.00% · P99 23.9ms（样本7<10，KPI仅供参考）\n")
	b.WriteString("────────────────────────────\n")
	for i := 0; i < 20; i++ {
		b.WriteString(fmt.Sprintf("  【组件%d】QPS 0.3 · 错误 0.00%% · P99 79.3ms · 分链 /api/order/create=87.0ms, /api/order/getCard=71.5ms\n", i))
	}
	b.WriteString("  http_request_count_total: 7 次 · 200=7 · 401=1 · 403=1 · 500=1\n")
	content := b.String()
	t.Logf("原始报告=%d字节", len(content))

	parts := splitReport(content, maxContentLen)
	if len(parts) < 2 {
		t.Fatalf("应拆多条, got %d", len(parts))
	}
	for i, p := range parts {
		if len(p) > maxContentLen {
			t.Errorf("第%d条超限: %d > %d", i+1, len(p), maxContentLen)
		}
		if strings.Contains(p, "…") {
			t.Errorf("第%d条含二次截断省略号: ...%s", i+1, p[max(0, len(p)-40):])
		}
	}
	// 末尾内容必须完整保留（不再丢 500=1）
	joined := strings.Join(parts, "\n")
	if !strings.Contains(joined, "500=1") {
		t.Error("末尾状态分布丢失（二次截断）")
	}
}

// TestSplitOversized 守护 splitReport 的二次兜底切分：标识加完后仍超限时，
// 按行边界再切且内容不丢。该函数此前覆盖率 0%。
func TestSplitOversized(t *testing.T) {
	const max = 500
	var b strings.Builder
	for i := 0; i < 30; i++ {
		b.WriteString(fmt.Sprintf("第%02d行:%s\n", i, strings.Repeat("数据", 40)))
	}
	text := strings.TrimRight(b.String(), "\n")

	got := splitOversized(text, max)
	if len(got) < 2 {
		t.Fatalf("超长文本应切成多条, got %d", len(got))
	}
	for i, p := range got {
		if len(p) > max {
			t.Errorf("第%d条超限: %d > %d", i+1, len(p), max)
		}
	}
	joined := strings.Join(got, "\n")
	for i := 0; i < 30; i++ {
		if !strings.Contains(joined, fmt.Sprintf("第%02d行:", i)) {
			t.Errorf("丢失第%02d行", i)
		}
	}
}
