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
}
