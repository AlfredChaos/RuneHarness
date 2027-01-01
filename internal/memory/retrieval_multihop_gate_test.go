package memory

// 多跳题回归门（issue #21，提案 v2 §2.2 / §2.6 P2）：
// 用 ≥2 条记忆合成的题验证「索引 + memory read + related 轻链」在 1–2 跳内
// 能拿齐作答所需事实。门是确定性的：只走生产同款渲染与 memory read 工具，
// 不调 LLM。题面与生产多跳题同构：
//   Q1: Ray 生日 + 妈妈称呼 + 定时约定（需要 2 跳相关链）
//   Q2: 讲故事规则 + 2026-10-18 叫停事件 + 停讲边界

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// gateBody 给事实正文垫到 ~1.9KB，确保 L1 余量不足时它落 L2 索引。
func gateBody(fact string) string {
	return fact + "\n" + strings.Repeat("注", 600)
}

type multiHopQuestion struct {
	id    string
	start string   // 起点记忆名（必须在渲染块/索引里可见，模型找得到）
	need  []string // 必须可读到的记忆名（≥2 条合成）
	facts []string // 作答所需事实（必须出现在可达记忆正文里）
}

// collectVisible 从渲染块收集模型零跳可见的记忆：L0/L1 正文 + L2 索引行名字。
func collectVisible(block string) (bodies map[string]string, indexNames []string) {
	bodies = map[string]string{}
	for _, line := range strings.Split(block, "\n") {
		if i := strings.Index(line, `<memory name="`); i >= 0 {
			name := strings.SplitN(line[i+len(`<memory name="`):], `"`, 2)[0]
			bodies[name] = bodyOf(block, name)
		}
	}
	for _, line := range strings.Split(indexPart(block), "\n") {
		if i := strings.Index(line, " → memory read name="); i >= 0 {
			indexNames = append(indexNames, strings.TrimSpace(line[i+len(" → memory read name="):]))
		}
	}
	return bodies, indexNames
}

// TestMultiHopRegressionGate 是 P2 的多跳回归门。任一题不能在 2 跳内拿到
// 所需事实即失败（例如 related 渲染丢失、索引截断丢条目、read 丢链接）。
func TestMultiHopRegressionGate(t *testing.T) {
	m, ctx := newCompanionMem(t, testSoul)
	now := time.Now()
	old := now.Add(-45 * 24 * time.Hour)
	fresh := now.Add(-time.Hour)

	entries := []p2Entry{
		// L0 必达：SOUL 引用的讲故事规则。
		{name: "story-rules", typ: "expression", descr: "讲故事硬规则",
			body:    "【角色设定】必须保留 Ray 指定的角色与核心设定，不抄旧故事，不把小小狗写成宠物。",
			related: []string{"bond-stories", "story-stop-2026-10-18"}, updated: old},
		// L1 画像主条：生日事实在 here。
		{name: "ray-profile", typ: "persona", descr: "Ray 的基本盘",
			body:    "Ray（王茜），2003-09-22 出生，深圳居住。",
			related: []string{"address-mama-only-ray"}, updated: old},
		{name: "address-calling", typ: "expression", descr: "称呼规则",
			body:    gateBody("助手自称大大熊，称呼男友 Alfred；男友可被 Ray 叫作妈妈。"),
			related: []string{"address-mama-only-ray"}, updated: old.Add(-30 * time.Minute)},
		// 以下目标条目故意设为旧时间且正文 ~1.9KB（L1 只剩 ~600B 余量装不下）
		// → 全部落 L2 索引，模拟生产里被预算挤出常驻层的条目。
		{name: "address-mama-only-ray", typ: "boundary", descr: "妈妈称呼只归 Ray",
			body:    gateBody("大大熊不能喊 Alfred「妈妈」；妈妈这个称呼只归 Ray 用。"),
			related: []string{"address-calling", "bond-midday-auto-greeting"}, updated: old.Add(-time.Hour)},
		{name: "bond-midday-auto-greeting", typ: "bond", descr: "每天两次主动找她的约定",
			body:    gateBody("2026-12-29 约定：大大熊每天 12:00 与 18:00 两次主动找她聊天。"),
			related: []string{"bond-key-events"}, updated: old.Add(-2 * time.Hour)},
		{name: "bond-key-events", typ: "bond", descr: "关键共同事件",
			body:    gateBody("2026-09-22 生日祝福；定时约定从 2026-12-29 起生效。"),
			related: nil, updated: old.Add(-3 * time.Hour)},
		{name: "bond-stories", typ: "bond", descr: "故事风格与被否事件",
			body:    gateBody("2026-10-18：故事里小小狗被写成小月亮，角色被替换，Ray 明确叫停。"),
			related: []string{"story-rules", "story-stop-2026-10-18"}, updated: old.Add(-4 * time.Hour)},
		{name: "story-stop-2026-10-18", typ: "bond", descr: "2026-10-18 叫停事件与停讲边界",
			body:    gateBody("她说「你不要讲了」就必须立即停讲，不追问、不续讲。"),
			related: []string{"story-rules"}, updated: old.Add(-5 * time.Hour)},
	}
	// 7 条新的 1.5KB filler 占满 L1 pinned 预算（剩 ~600B 装不下 ~1.9KB 目标），把旧目标挤到 L2 索引。
	for i := range 7 {
		entries = append(entries, p2Entry{
			name: fmt.Sprintf("filler-%02d", i), typ: "bond",
			descr:   "较新的共同经历",
			body:    bodyTag("FILLER", 1500),
			updated: fresh.Add(-time.Duration(i) * time.Minute),
		})
	}
	seedP2(t, m, ctx, entries)

	r, err := m.Render(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r.IndexBytes > defaultMaxIndexBytes {
		t.Fatalf("index %d bytes exceeds 8,192", r.IndexBytes)
	}
	if r.IndexBytes == 0 {
		t.Fatal("expected non-empty L2 index")
	}
	idx := indexPart(r.Text)
	for _, name := range []string{"address-mama-only-ray", "bond-stories"} {
		if !strings.Contains(idx, "] "+name+" —") {
			t.Fatalf("start memory %s must be visible in index:\n%s", name, idx)
		}
	}
	if !strings.Contains(idx, " · stale ") {
		t.Fatalf("old entries must be marked stale in index:\n%s", idx)
	}

	bodies, indexNames := collectVisible(r.Text)
	tool := m.ReadTool()
	readCache := map[string]struct {
		out   string
		links []string
	}{}
	read := func(name string) (string, []string) {
		t.Helper()
		if c, ok := readCache[name]; ok {
			return c.out, c.links
		}
		out, err := tool.Run(ctx, json.RawMessage(fmt.Sprintf(`{"op":"read","name":%q}`, name)))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out, "no such memory") {
			t.Fatalf("dangling related link: read %s -> %q", name, out)
		}
		c := struct {
			out   string
			links []string
		}{out, parseRelated(out)}
		readCache[name] = c
		return c.out, c.links
	}
	// 模型可见起点 = L0/L1 正文 + L2 索引行 + 沿 related 最多 2 跳读到的条目。
	reach := func(start string, maxHops int) map[string]int {
		hops := map[string]int{start: 0}
		for name := range bodies {
			hops[name] = 0 // 已常驻在 system 里的正文
		}
		queue := []string{start}
		for len(queue) > 0 {
			name := queue[0]
			queue = queue[1:]
			d := hops[name]
			if d >= maxHops {
				continue
			}
			_, links := read(name)
			for _, l := range links {
				if old, ok := hops[l]; !ok || d+1 < old {
					hops[l] = d + 1
					queue = append(queue, l)
				}
			}
		}
		return hops
	}
	bodyText := func(name string) string {
		if out, ok := readCache[name]; ok {
			return out.out
		}
		out, _ := read(name)
		return out
	}

	questions := []multiHopQuestion{
		{
			id:    "birthday-mama-agreement",
			start: "address-mama-only-ray",
			need: []string{
				"ray-profile", "address-mama-only-ray",
				"bond-midday-auto-greeting", "bond-key-events",
			},
			facts: []string{
				"2003-09-22",
				"妈妈这个称呼只归 Ray",
				"12:00 与 18:00",
				"2026-12-29 起生效", // 只能经 2 跳链（address → midday → key-events）读到
			},
		},
		{
			id:    "story-rules-1018",
			start: "bond-stories",
			need: []string{
				"story-rules", "bond-stories", "story-stop-2026-10-18",
			},
			facts: []string{
				"必须保留 Ray 指定的角色",
				"小小狗被写成小月亮",
				"立即停讲",
			},
		},
	}

	if len(questions) < 2 {
		t.Fatal("regression gate needs at least 2 multi-hop questions")
	}
	// 起点必须让模型找得到：在索引行或常驻正文里。
	visible := map[string]bool{}
	for _, n := range indexNames {
		visible[n] = true
	}
	for n := range bodies {
		visible[n] = true
	}
	for _, q := range questions {
		if !visible[q.start] {
			t.Fatalf("question %s: start memory %s not visible in index/L1", q.id, q.start)
		}
		hops := reach(q.start, 2)
		for _, need := range q.need {
			d, ok := hops[need]
			if !ok || d > 2 {
				t.Fatalf("question %s: memory %s not reachable within 2 hops from %s (hops=%v)",
					q.id, need, q.start, hops)
			}
		}
		for _, fact := range q.facts {
			found := false
			for name := range hops {
				if strings.Contains(bodyText(name), fact) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("question %s: fact %q not present in any reachable memory %v",
					q.id, fact, sortedNames(hops))
			}
		}
		t.Logf("multihop gate PASS question=%s start=%s memories=%d hops=%v",
			q.id, q.start, len(q.need), hops)
	}
}

func sortedNames(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j] < out[j-1]; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}
