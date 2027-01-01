package compact

import (
	"fmt"
	"strings"
	"testing"

	"runeharness/internal/agent"
)

// 压缩线：窗口的 20%，夹在 150–250K（1M 窗口 → 200,000，提醒线 = 压缩线 −
// 20K = 180,000）；小窗口受 W−36K 封顶（四段预留 56K + 提醒线 −20K），于是
// 提醒线 ≤ W−56K，四段预留 56K 与 MinWindow 64K 在小窗口也完整保留，三条线
// 次序 提醒 < 压缩 < 阻断 恒成立。
func TestCompactLines(t *testing.T) {
	if MinWindow != 64_000 {
		t.Fatalf("MinWindow = %d, want 64000", MinWindow)
	}
	if got := reserveSummary + reserveBuffer + reserveUser + reserveRemind; got != 56_000 {
		t.Fatalf("four-part reserve = %d, want 56000", got)
	}
	cases := []struct {
		name                           string
		window, compact, remind, block int
	}{
		{"1M window → 20% = 200K, remind 180K", 1_000_000, 200_000, 180_000, 980_000},
		{"2M window clamps to 250K", 2_000_000, 250_000, 230_000, 1_980_000},
		{"750K window → 150K lower bound", 750_000, 150_000, 130_000, 730_000},
		{"700K window clamps up to 150K", 700_000, 150_000, 130_000, 680_000},
		{"128K window capped so reminder = W−56K", 128_000, 92_000, 72_000, 108_000},
		{"80K window capped so reminder = W−56K", 80_000, 44_000, 24_000, 60_000},
		{"MinWindow", MinWindow, 28_000, 8_000, 44_000},
	}
	for _, tc := range cases {
		c := Config{Window: tc.window}
		if got := c.CompactLine(); got != tc.compact {
			t.Errorf("%s: CompactLine = %d, want %d", tc.name, got, tc.compact)
		}
		if got := c.ReminderLine(); got != tc.remind {
			t.Errorf("%s: ReminderLine = %d, want %d", tc.name, got, tc.remind)
		}
		if got := c.BlockLine(); got != tc.block {
			t.Errorf("%s: BlockLine = %d, want %d", tc.name, got, tc.block)
		}
		if !(c.ReminderLine() < c.CompactLine() && c.CompactLine() < c.BlockLine()) {
			t.Errorf("%s: line order broken: remind=%d compact=%d block=%d",
				tc.name, c.ReminderLine(), c.CompactLine(), c.BlockLine())
		}
		if c.ReminderLine() > c.Window-56_000 {
			t.Errorf("%s: reminder %d exceeds W−56K (%d): four-part reserve not kept",
				tc.name, c.ReminderLine(), c.Window-56_000)
		}
		if c.Window >= 300_000 && c.ReminderLine() > c.Window-56_000 {
			t.Errorf("%s: large window must keep 56K reserve above reminder", tc.name)
		}
	}
}

// 摘要提示词选择：空值用编码口径；CompanionPrompt 含纠正优先规则；
// 自定义文本含 %d 时填入摘要预算。
func TestSystemPromptVariants(t *testing.T) {
	coding := (&Compactor{cfg: Config{Window: 128_000}}).systemPrompt("")
	if !strings.Contains(coding, "Key files and identifiers") {
		t.Fatal("default prompt should keep the coding-agent sections")
	}
	comp := (&Compactor{cfg: Config{Window: 128_000, Prompt: CompanionPrompt}}).systemPrompt("")
	for _, want := range []string{"[correction]", "Corrections come first", "verbatim"} {
		if !strings.Contains(comp, want) {
			t.Fatalf("companion prompt missing %q", want)
		}
	}
	if strings.Contains(comp, "Key files and identifiers") {
		t.Fatal("companion prompt must not reuse coding sections")
	}
	custom := (&Compactor{cfg: Config{Window: 128_000, Prompt: "budget %d"}}).systemPrompt("")
	if !strings.Contains(custom, "budget 8000") {
		t.Fatalf("%%d should expand to summaryBudget, got %q", custom)
	}
}

// 首部钉住可配：HeadMessages<0 时中段从第一条非 system 消息开始，
// 不再永久钉住前 3 条真实用户消息。
func TestSegmentNoHead(t *testing.T) {
	c := &Compactor{cfg: Config{Window: 128_000, Auto: true, HeadMessages: -1}}
	view := chatOf(50, "ok", "done")
	s := c.segment(view, false)
	if len(s.head) != 0 {
		t.Fatalf("head should be empty with HeadMessages=-1, got %v", s.head)
	}
	if len(s.middle) == 0 || view[s.middle[0]].Content != "question 1" {
		t.Fatalf("middle must start at the first non-system message: %v",
			viewContents(pick(view, s.middle[:1])))
	}
	if len(s.system)+len(s.head)+len(s.middle)+len(s.tail) != len(view) {
		t.Fatal("segments must partition the view")
	}
}

// 分块滚动摘要：中段超限时不丢事件——LLM 调用次数 = 块数，
// 每个事件恰好进入一个块，最终摘要来自最后一块的输出。
func TestSummarizeChunksRollOver(t *testing.T) {
	fake := &fakeLLM{}
	c, st, ctx := newTestCompactor(t, fake)
	// 60 条大 user 消息：渲染后不裁剪（user 不 clip），中段 ~180K token，
	// 远超单块预算，必然多块。floor 切分让尾部只留最后一条。
	msgs := []agent.Message{{Role: agent.RoleSystem, Content: "sys"}}
	for n := 1; n <= 60; n++ {
		msgs = append(msgs, agent.Message{Role: agent.RoleUser,
			Content: fmt.Sprintf("event %d %s", n, big(12_000))})
	}
	msgs = append(msgs, agent.Message{Role: agent.RoleUser, Content: "now?"})
	view := recordAll(t, st, ctx, msgs...)
	seg := c.segment(view, true)
	out, err := c.summarize(ctx, view, seg, "auto", "")
	if err != nil {
		t.Fatal(err)
	}
	var events []agent.Message
	for _, j := range seg.middle {
		events = append(events, view[j])
	}
	chunks := len(c.splitEvents(events))
	if chunks < 2 {
		t.Fatalf("test setup: middle should exceed one chunk, got %d", chunks)
	}
	if fake.calls() != chunks {
		t.Fatalf("LLM calls = %d, want one per chunk (%d)", fake.calls(), chunks)
	}
	// 第 2 块起的输入必须携带上一块产出的 EXISTING SUMMARY。
	if !strings.Contains(fake.inputs[1], "summary #1") {
		t.Fatal("chunk 2 input must carry chunk 1's summary as EXISTING SUMMARY")
	}
	// 最终摘要来自最后一块。
	summMsg := out[len(seg.system)+len(seg.head)]
	if summMsg.Kind != agent.KindSummary ||
		!strings.Contains(summMsg.Content, "summary #"+fmt.Sprint(chunks)) {
		t.Fatalf("final summary should come from the last chunk, got %q", summMsg.Content)
	}
}

// renderInput 兜底：单条超大事件独占一块时不再砍半丢事件，而是裁剪成品文本。
func TestRenderInputClipsOversizedEvent(t *testing.T) {
	c := &Compactor{cfg: Config{Window: MinWindow}}
	in, err := c.renderInput("", []agent.Message{
		{Role: agent.RoleUser, Content: big(200_000)},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(in, "[truncated to fit window]") {
		t.Fatal("oversized input should be clipped, not dropped")
	}
	if TextTokens(in) > c.inputLimit()+8 {
		t.Fatalf("clipped input = %d tokens > limit %d", TextTokens(in), c.inputLimit())
	}
}

// 压缩后最坏体积 = system + 工具 + 摘要上限 + 尾部预算（+ 首部预算）。
// 验收口径（#17）：1M 窗口下 system 9.4K + 工具 2K + 摘要 8K + 尾部 40K ≈
// 59.4K（不计工具清单 57K），占 200K 压缩线的 29%；system 涨到 175K 以上
// 才超过压缩线的 80%，应告警——再涨就会让压缩无效、熔断。
func TestPostBudgetHeadroom(t *testing.T) {
	c := Config{Window: 1_000_000, HeadMessages: -1, Overhead: 2_000}
	if got := c.WorstPostTokens(9_400); got != 9_400+2_000+8_000+40_000 {
		t.Fatalf("WorstPostTokens = %d", got)
	}
	if r := c.PostBudgetRatio(9_400); r < 0.25 || r > 0.32 {
		t.Fatalf("post-compaction view should be ~29%% of the 200K line, ratio=%.3f", r)
	}
	if r := c.PostBudgetRatio(175_000); r <= WarnRatio {
		t.Fatalf("bloated system should trip the warning, ratio=%.2f", r)
	}
	pinned := c
	pinned.HeadMessages = 0 // 默认钉 3 条，多出 headBudget
	if pinned.WorstPostTokens(6_000) != c.WorstPostTokens(6_000)+headBudget {
		t.Fatal("pinned head must add headBudget")
	}
}
