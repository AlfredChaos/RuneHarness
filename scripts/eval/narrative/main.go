// Command narrative is the evaluation harness for RuneHarness issue #2
// ("agent narrative quality degraded"). It reads a private snapshot of the
// production session store and memory store, rebuilds the request the bot sent
// at a given point, and replays that request under several context shapes
// (arms) against the same model channel. It changes no product code.
//
// Modes:
//
//	reconstruct  print the rebuilt system prompt size, the view size and the
//	             token estimate. Use it to validate the rebuild against the
//	             production turn_end rows (system_bytes, prompt_tokens).
//	behave       one production read-only turn WITH the bot tool face
//	             (get_current_time + memory ReadTool: read/list/about/history,
//	             executed against the rebuilt snapshot with a real scope).
//	             Records detour calls in tool_calls (any non-read-only/unknown
//	             call, or ending on tools) and executed reads in tool_log/reads.
//	quality      same read-only tool turn per (arm × run); judge scores the
//	             final story text only.
//	             Arms: A full view, B production-compacted view, C3/C7 last N
//	             user turns, G full view without tool traffic, D system only,
//	             E system only + dropped rule bodies restored, F arm D on a
//	             second model channel.
//	compact      run the production compactor (Maintain) on the view and
//	             record the raw summary response when it fails.
//	judge        blind LLM scoring of a quality JSONL (arm labels removed).
//	multihop     memory retrieval regression gate (issue #21): asks >=2-memory
//	             synthesis questions against the production memory snapshot and
//	             executes the read-only memory tool (following related links 1-2
//	             hops), then checks the required facts in the final answer.
//
// Inputs are private: snapshot DBs, SOUL.md and env files stay outside the
// repository. See docs/narrative-degradation-2026-12-30.md.
package main

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/joho/godotenv"

	"runeharness/internal/agent"
	"runeharness/internal/compact"
	timecfg "runeharness/internal/config"
	"runeharness/internal/llm"
	"runeharness/internal/memory"
	"runeharness/internal/prompt"
	"runeharness/internal/scope"
	"runeharness/internal/session/sqlite"
	"runeharness/internal/tools"
)

const (
	tenantID = "bear"
	subject  = "app"
	space    = "subject/" + subject
	// Production bot settings (runebot.env + cmd/runebot/main.go, read 2026-12-30).
	prodWindow        = 1_000_000
	prodMaxOutput     = 8192
	prodEffort        = "high"
	prodMaxCompletion = 131072
	// ruleBodies are the memory entries the SOUL delegates story telling to.
	ruleBodyStory = "story-rules"
	ruleBodyBond  = "bond-stories"
)

type config struct {
	mode     string
	sessions string
	memory   string
	soul     string
	env      string
	env2     string
	model2   string
	session  string
	upto     int64
	memver   int64
	prompt   string
	arms     string
	runs     int
	out      string
	force    bool
	ref      string
	seed     uint64
	conc     int
	jenv     string
	jmodel   string
	in       string
}

func main() {
	var c config
	flag.StringVar(&c.mode, "mode", "reconstruct", "reconstruct|behave|quality|compact|judge|multihop")
	flag.StringVar(&c.sessions, "sessions", "", "sessions.db COPY (compact and quality mode write to it)")
	flag.StringVar(&c.memory, "memory", "", "memory.db snapshot (read-only)")
	flag.StringVar(&c.soul, "soul", "", "SOUL.md as deployed")
	flag.StringVar(&c.env, "env", "", "env file with OPENAI_API_KEY/OPENAI_BASE_URL/OPENAI_MODEL (model under test)")
	flag.StringVar(&c.env2, "env2", "", "optional second channel env file (arm F)")
	flag.StringVar(&c.model2, "model2", "", "optional model override for env2")
	flag.StringVar(&c.session, "session", "", "session id")
	flag.Int64Var(&c.upto, "upto", 0, "base message id: view = rows with id <= upto")
	flag.Int64Var(&c.memver, "memver", 0, "memory_log version for the system prompt rebuild")
	flag.StringVar(&c.prompt, "prompt", "", "narrative prompt, appended as the new user message")
	flag.StringVar(&c.arms, "arms", "", "comma-separated arms")
	flag.IntVar(&c.runs, "runs", 3, "runs per arm")
	flag.StringVar(&c.out, "out", "", "output directory")
	flag.BoolVar(&c.force, "force", false, "compact mode: call Compact even below the compaction line (summary parser/fidelity gate)")
	flag.StringVar(&c.ref, "ref", "", "reference story file (judge mode)")
	flag.Uint64Var(&c.seed, "seed", 20261230, "random seed")
	flag.IntVar(&c.conc, "conc", 3, "max concurrent requests")
	flag.StringVar(&c.jenv, "jenv", "", "judge channel env file (default: -env)")
	flag.StringVar(&c.jmodel, "jmodel", "deepseek-v4-pro", "judge model")
	flag.StringVar(&c.in, "in", "", "quality JSONL to judge")
	flag.Parse()
	log.SetFlags(0)
	if err := run(&c); err != nil {
		log.Fatalf("narrative: %v", err)
	}
}

func run(c *config) error {
	switch c.mode {
	case "judge":
		return judgeAll(c)
	case "multihop":
		return multiHopGate(c)
	case "reconstruct", "behave", "quality", "compact":
		return experiment(c)
	}
	return fmt.Errorf("unknown mode %q", c.mode)
}

// ---- production rebuild -----------------------------------------------------

// prodTools mirrors the bot tool face of cmd/runebot when no cron store is
// configured (botTools(mem, nil)): get_current_time + the read-only memory
// tool (ReadTool: read/list/about/history). ChatTool (propose/forget), zero
// value cron tools and write tools are deliberately NOT registered here, so
// behave/quality can never mutate the rebuilt snapshot or panic on a nil store.
func prodTools(mem *memory.Memory) *tools.Registry {
	if mem == nil {
		var err error
		if mem, err = memory.New(nil, nil, memory.Config{DBPath: ":memory:", Profile: memory.Lookup("companion")}); err != nil {
			panic(err)
		}
		defer mem.Close()
	}
	return tools.NewRegistry(tools.CurrentTime{}, mem.ReadTool())
}

// memScopeCtx 是读取/渲染快照记忆与执行只读 memory 工具共用的 scope：
// TenantID/SubjectID 与 rebuildMemory 的注入一致（space = subject/<subject>）。
func memScopeCtx() context.Context {
	return scope.WithScope(context.Background(), scope.Scope{TenantID: tenantID, SubjectID: subject, SessionID: "eval"})
}

type memRow struct {
	name, typ, descr, body, source string
	related                        string // JSON array from memories.related (kept for index links)
	created, updated               int64
}

type memoryView struct {
	text                    string // rendered <memory-index> + <memory> blocks
	indexBytes, bodyBytes   int
	rows                    map[string]memRow // replayed state at the version
	injected, droppedBodies []string          // bodies inside / outside the budget
	walk                    []walkRow         // budget walk in BodiesOf order
	live                    *memory.Memory    // 临时库句柄：behave 模式执行 memory read 用
	tmpDB                   string
}

// closeLive 关闭重建用的临时记忆库并删除临时文件。
func (mv *memoryView) closeLive() {
	if mv.live != nil {
		mv.live.Close()
		mv.live = nil
	}
	if mv.tmpDB != "" {
		os.Remove(mv.tmpDB)
		os.Remove(mv.tmpDB + "-wal")
		os.Remove(mv.tmpDB + "-shm")
		mv.tmpDB = ""
	}
}

// walkRow is one step of the legacy body-budget walk (MaxBodyBytes = 16384,
// stop at the first overflow) kept for reconstruct diffs after issue #11 moved
// production to L0/L1/L2 layered routing. in=false marks the row where the
// legacy walk stopped and all rows after it.
type walkRow struct {
	name       string
	bytes, cum int
	in         bool
}

// rebuildMemory replays memory_log up to version into a temporary memory DB
// and renders the injected block through the production memory package, so
// the rendered block matches production (issue #11: L0/L1/L2 layered routing).
// The walk section below still shows the legacy 16384B order for comparison.
func rebuildMemory(memDB string, version int64) (memoryView, error) {
	mv := memoryView{rows: map[string]memRow{}}
	con, err := sql.Open("sqlite", "file:"+memDB+"?mode=ro")
	if err != nil {
		return mv, err
	}
	defer con.Close()
	// Current rows give type/descr (the log never stores them).
	meta := map[string]memRow{}
	cur, err := con.Query(`SELECT name,type,descr,body,source_sess,created_at,updated_at,related FROM memories
		WHERE tenant_id=? AND space=?`, tenantID, space)
	if err != nil {
		return mv, err
	}
	for cur.Next() {
		var r memRow
		if err := cur.Scan(&r.name, &r.typ, &r.descr, &r.body, &r.source, &r.created, &r.updated, &r.related); err != nil {
			return mv, err
		}
		meta[r.name] = r
	}
	cur.Close()

	type op struct {
		name, kind, oldBody, newBody string
		id, ts                       int64
	}
	logs, err := con.Query(`SELECT id,name,op,old_body,new_body,created_at FROM memory_log
		WHERE tenant_id=? AND space=? ORDER BY id`, tenantID, space)
	if err != nil {
		return mv, err
	}
	var ops []op
	for logs.Next() {
		var o op
		if err := logs.Scan(&o.id, &o.name, &o.kind, &o.oldBody, &o.newBody, &o.ts); err != nil {
			return mv, err
		}
		ops = append(ops, o)
	}
	if err := logs.Err(); err != nil {
		return mv, err
	}
	logs.Close()
	first := map[string]int{}
	for i, o := range ops {
		if _, ok := first[o.name]; !ok {
			first[o.name] = i
		}
	}
	// State before the log: rows seeded by the migration. A row whose first
	// log op carries a non-empty old_body existed before that op; a row with
	// no ops at all is untouched since the migration.
	for name, r := range meta {
		if i, ok := first[name]; ok {
			if ops[i].oldBody == "" {
				continue // created by that op
			}
			r.body, r.updated = ops[i].oldBody, r.created
		}
		mv.rows[name] = r
	}
	for name, i := range first {
		if _, ok := meta[name]; ok {
			continue
		}
		if ops[i].oldBody != "" {
			mv.rows[name] = memRow{name: name, typ: "bond", body: ops[i].oldBody, created: ops[i].ts}
		}
	}
	// Apply the ops up to the requested version.
	for _, o := range ops {
		if o.id > version {
			break
		}
		r, ok := mv.rows[o.name]
		if !ok {
			if r = meta[o.name]; r.name == "" { // row deleted later in the log: only the log knows it
				r = memRow{name: o.name, typ: "bond", created: o.ts}
			}
		}
		switch o.kind {
		case "upsert", "supersede":
			r.body, r.updated, r.source = o.newBody, o.ts, ""
			mv.rows[o.name] = r
		case "delete", "merge-into":
			delete(mv.rows, o.name)
		default:
			return mv, fmt.Errorf("unknown memory op %q", o.kind)
		}
	}

	tmp := filepath.Join(os.TempDir(), fmt.Sprintf("narrative-mem-%d.db", time.Now().UnixNano()))
	defer func() {
		if mv.live == nil { // 失败早退路径：清理临时库；成功时由 closeLive 负责
			os.Remove(tmp)
			os.Remove(tmp + "-wal")
			os.Remove(tmp + "-shm")
		}
	}()
	prof := memory.Lookup("companion")
	st, err := memory.Open(tmp, prof) // creates the schema
	if err != nil {
		return mv, err
	}
	if err := st.Close(); err != nil {
		return mv, err
	}
	db, err := sql.Open("sqlite", tmp)
	if err != nil {
		return mv, err
	}
	defer db.Close()
	// Insert in the production rowid order where known: SQLite breaks
	// updated_at ties by scan order, so rowid order decides which equal-age
	// rows the budget sees first. Rows deleted later in the log go last.
	prodRowid := map[string]int64{}
	if rows, err := con.Query(`SELECT rowid, name FROM memories WHERE tenant_id=? AND space=? ORDER BY rowid`, tenantID, space); err == nil {
		for rows.Next() {
			var id int64
			var name string
			if rows.Scan(&id, &name) == nil {
				prodRowid[name] = id
			}
		}
		rows.Close()
	}
	names := sortedKeys(mv.rows)
	sort.Slice(names, func(i, j int) bool { return prodRowid[names[i]] < prodRowid[names[j]] })
	var next int64 = 1 << 20
	for _, n := range names {
		r := mv.rows[n]
		id := prodRowid[n]
		if id == 0 {
			id = next
			next++
		}
		related := r.related
		if related == "" {
			related = "[]"
		}
		if _, err := db.Exec(`INSERT INTO memories (rowid,tenant_id,space,name,type,descr,body,entities,related,source_sess,created_at,updated_at)
			VALUES (?,?,?,?,?,?,?,'[]',?,?,?,?)`, id, tenantID, space, n, r.typ, r.descr, r.body, related, r.source, r.created, r.updated); err != nil {
			return mv, err
		}
	}
	mem, err := memory.New(nil, nil, memory.Config{DBPath: tmp, Profile: prof})
	if err != nil {
		return mv, err
	}
	mv.live, mv.tmpDB = mem, tmp
	r, err := mem.Render(memScopeCtx())
	if err != nil {
		mv.closeLive()
		return mv, err
	}
	mv.text, mv.indexBytes, mv.bodyBytes = r.Text, r.IndexBytes, r.BodyBytes
	// Budget walk in BodiesOf order (the query Render used), for the report.
	if rows, err := db.Query(`SELECT name, length(CAST(body AS BLOB)) FROM memories
		WHERE tenant_id=? AND space=? AND type IN ('persona','bond','expression','boundary') ORDER BY updated_at DESC`, tenantID, space); err == nil {
		cum := 0
		for rows.Next() {
			var name string
			var size int
			if rows.Scan(&name, &size) != nil {
				break
			}
			w := walkRow{name: name, bytes: size, cum: cum + size}
			if cum+w.bytes > 16384 {
				w.cum = cum
				mv.walk = append(mv.walk, w)
				for rows.Next() {
					if rows.Scan(&name, &size) == nil {
						mv.walk = append(mv.walk, walkRow{name: name, bytes: size, cum: cum})
					}
				}
				break
			}
			cum += w.bytes
			w.in = true
			mv.walk = append(mv.walk, w)
		}
		rows.Close()
	}
	for _, line := range strings.Split(r.Text, "\n") {
		if i := strings.Index(line, `<memory name="`); i >= 0 {
			mv.injected = append(mv.injected, strings.SplitN(line[i+len(`<memory name="`):], `"`, 2)[0])
		}
	}
	for _, n := range names {
		if !contains(mv.injected, n) {
			mv.droppedBodies = append(mv.droppedBodies, n)
		}
	}
	return mv, nil
}

// buildSystem is the production system prompt: SOUL, tools, memory guide, memory block.
func buildSystem(soul, memoryBody string, reg *tools.Registry) string {
	return prompt.BuildBot(prompt.Env{Soul: soul, Tools: reg.Specs(),
		MemoryGuide: systemGuide(), MemoryBody: memoryBody})
}

func systemGuide() string {
	mem, err := memory.New(nil, nil, memory.Config{DBPath: ":memory:", Profile: memory.Lookup("companion")})
	if err != nil {
		panic(err)
	}
	defer mem.Close()
	return mem.ReadOnlyGuide()
}

// withRules appends dropped rule bodies in the same block shape as renderInject.
func withRules(mv memoryView, names ...string) string {
	var b strings.Builder
	b.WriteString(mv.text)
	for _, n := range names {
		if contains(mv.injected, n) {
			continue
		}
		r := mv.rows[n]
		fmt.Fprintf(&b, "\n<memory name=%q type=%q>\n%s\n</memory>", r.name, r.typ, r.body)
	}
	return b.String()
}

func loadView(path, session string, upto int64) ([]agent.Message, error) {
	st, err := sqlite.Open(path)
	if err != nil {
		return nil, err
	}
	defer st.Close()
	ctx := scope.WithSession(scope.WithScope(context.Background(), scope.SystemScope(".")), session)
	return st.LoadView(ctx, session, upto)
}

// runtimeDecorate copies cmd/runebot runtimeDecorate with a fixed clock, so the
// rebuilt request carries the same dated history and <runtime-context> shape
// as production (issue #16).
func runtimeDecorate(view []agent.Message, now time.Time) []agent.Message {
	out := append([]agent.Message(nil), view...)
	loc := timecfg.Location()
	prevDay := ""
	for i := range out {
		m := &out[i]
		if m.Role != agent.RoleUser || m.Kind == agent.KindSummary || m.CreatedAt <= 0 {
			continue
		}
		t := time.UnixMilli(m.CreatedAt).In(loc)
		day := t.Format("01-02")
		prefix := ""
		if prevDay != "" && day != prevDay {
			prefix = "——— " + day + " ———\n"
		}
		m.Content = prefix + "[" + t.Format("01-02 15:04") + "] " + m.Content
		prevDay = day
	}
	trigger := -1
	for i := len(view) - 1; i >= 0; i-- {
		if view[i].Role == agent.RoleUser && view[i].Kind != agent.KindSummary {
			trigger = i
			break
		}
	}
	var gap time.Duration
	for i := trigger - 1; i >= 0; i-- {
		m := view[i]
		if m.Role == agent.RoleUser && m.Kind == agent.KindMessage && m.CreatedAt > 0 {
			if d := now.Sub(time.UnixMilli(m.CreatedAt)); d > 0 {
				gap = d
			}
			break
		}
	}
	var b strings.Builder
	cur := now.In(loc)
	weekdays := [...]string{"周日", "周一", "周二", "周三", "周四", "周五", "周六"}
	fmt.Fprintf(&b, "<runtime-context>当前时间 %s %s（%s）",
		cur.Format("2006-01-02 15:04"), weekdays[cur.Weekday()], timecfg.Timezone())
	if gap > 0 {
		fmt.Fprintf(&b, "；距上一条消息 %s", formatGap(gap))
	}
	b.WriteString("</runtime-context>")
	block := agent.Message{Role: agent.RoleUser, Kind: agent.KindInject, Content: b.String()}
	at := len(out)
	for i := len(out) - 1; i >= 0; i-- {
		if out[i].Role == agent.RoleUser && out[i].Kind != agent.KindSummary {
			at = i
			break
		}
	}
	out = append(out, agent.Message{})
	copy(out[at+1:], out[at:])
	out[at] = block
	return out
}

func formatGap(d time.Duration) string {
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟", max(1, int(d.Minutes())))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d 小时", int(d.Hours()))
	default:
		return fmt.Sprintf("%d 天", int(d.Hours()/24+0.5))
	}
}

// strip removes tool traffic: tool rows and assistant tool_calls. Assistants
// that become empty are dropped.
func strip(view []agent.Message) []agent.Message {
	out := make([]agent.Message, 0, len(view))
	for _, m := range view {
		switch {
		case m.Role == agent.RoleTool:
		case m.Role == agent.RoleAssistant && strings.TrimSpace(m.Content) == "":
		case m.Role == agent.RoleAssistant:
			m.ToolCalls = nil
			out = append(out, m)
		default:
			out = append(out, m)
		}
	}
	return out
}

// lastTurns keeps the last n real user turns (a turn starts at a real user message).
func lastTurns(view []agent.Message, n int) []agent.Message {
	var starts []int
	for i, m := range view {
		if m.Role == agent.RoleUser && m.Kind == agent.KindMessage {
			starts = append(starts, i)
		}
	}
	if len(starts) == 0 {
		return nil
	}
	if n > 0 && len(starts) > n {
		starts = starts[len(starts)-n:]
	}
	return view[starts[0]:]
}

func lastCreated(view []agent.Message) int64 {
	var m int64
	for _, v := range view {
		m = max(m, v.CreatedAt)
	}
	return m
}

// ---- LLM plumbing -----------------------------------------------------------

type channel struct {
	key, baseURL, model string
	opts                llm.Opts
}

func loadChannel(path, modelOverride string, o llm.Opts) (channel, error) {
	env, err := godotenv.Read(path)
	if err != nil {
		return channel{}, err
	}
	c := channel{key: env["OPENAI_API_KEY"], baseURL: env["OPENAI_BASE_URL"], model: env["OPENAI_MODEL"], opts: o}
	if modelOverride != "" {
		c.model = modelOverride
	}
	if c.key == "" || c.model == "" {
		return c, fmt.Errorf("%s: OPENAI_API_KEY or OPENAI_MODEL missing", filepath.Base(path))
	}
	return c, nil
}

func (c channel) client() llm.Client { return llm.NewClientTuned(c.key, c.baseURL, c.model, c.opts) }

// recLLM records every call made through it (summary responses in compact mode).
type recLLM struct {
	agent.LLM
	mu    sync.Mutex
	calls []recCall
}

type recCall struct {
	Messages int    `json:"messages"`
	InputLen int    `json:"input_chars"`
	Content  string `json:"content"`
	Thinking string `json:"thinking"`
	Err      string `json:"err,omitempty"`
}

func (r *recLLM) Chat(ctx context.Context, h []agent.Message, specs []tools.Spec, onPartial func(agent.Partial)) (agent.Response, error) {
	n := 0
	for _, m := range h {
		n += len(m.Content)
	}
	resp, err := r.LLM.Chat(ctx, h, specs, onPartial)
	rc := recCall{Messages: len(h), InputLen: n}
	if err != nil {
		rc.Err = err.Error()
	} else {
		rc.Content, rc.Thinking = resp.Message.Content, resp.Message.Thinking
	}
	r.mu.Lock()
	r.calls = append(r.calls, rc)
	r.mu.Unlock()
	return resp, err
}

type result struct {
	Mode        string `json:"mode"`
	Arm         string `json:"arm"`
	Run         int    `json:"run"`
	Model       string `json:"model"`
	Prompt      string `json:"prompt"`
	Msgs        int    `json:"msgs"`
	EstTokens   int    `json:"est_tokens"`
	PromptTok   int    `json:"prompt_tokens"`
	CompleteTok int    `json:"completion_tokens"`
	Cached      int    `json:"cached"`
	DurMs       int64  `json:"duration_ms"`
	Finish      string `json:"finish"`
	// ToolCalls 是绕路调用：非白名单/只读外的调用，或耗尽步数仍停在工具
	// 调用上；behave/quality 以 len(ToolCalls)==0 && content!="" 判"讲故事"。
	ToolCalls []map[string]any `json:"tool_calls,omitempty"`
	// ToolLog 是已执行的只读工具调用（name/args/ok/chars，失败带 err），
	// 证明 memory read 真的读到了快照内容而不是 scope 报错。
	ToolLog []map[string]any `json:"tool_log,omitempty"`
	// Reads 是成功执行的 memory read 名字，供 gate 断言真实读取链路。
	Reads    []string `json:"reads,omitempty"`
	Steps    int      `json:"steps,omitempty"` // 模型调用步数（behave/quality）
	Content  string   `json:"content"`
	Thinking string   `json:"thinking,omitempty"`
	Retries  int      `json:"retries"`
	Error    string   `json:"error,omitempty"`
}

func toolCallMaps(tcs []agent.ToolCall) []map[string]any {
	out := make([]map[string]any, 0, len(tcs))
	for _, tc := range tcs {
		out = append(out, map[string]any{"name": tc.Name, "args": string(tc.Arguments)})
	}
	return out
}

// call runs one chat with up to two retries on transport errors.
func call(c channel, msgs []agent.Message, specs []tools.Spec) result {
	started := time.Now()
	var res result
	one := func() (agent.Response, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		return c.client().Chat(ctx, msgs, specs, nil)
	}
	resp, err := one()
	for res.Retries < 2 && err != nil {
		res.Retries++
		time.Sleep(time.Duration(3+3*res.Retries) * time.Second)
		resp, err = one()
	}
	res.Model, res.Msgs, res.DurMs = c.model, len(msgs), time.Since(started).Milliseconds()
	res.Steps = 1
	if err != nil {
		res.Error = err.Error()
		return res
	}
	res.Content, res.Thinking = resp.Message.Content, resp.Message.Thinking
	res.ToolCalls, res.Finish = toolCallMaps(resp.Message.ToolCalls), string(resp.FinishReason)
	if resp.Message.Usage != nil {
		res.PromptTok, res.CompleteTok, res.Cached = resp.Message.Usage.Prompt, resp.Message.Usage.Completion, resp.Message.Usage.Cached
	}
	return res
}

// runReadOnlyTool 只执行评测白名单里的调用：get_current_time，或 memory 工具
// 的只读 op（read/list/about/history）。其它调用（propose/forget 等非只读
// op、未知工具、cron）在分发前硬拒，既不碰快照也不会在 nil store 上 panic。
func runReadOnlyTool(ctx context.Context, reg *tools.Registry, tc agent.ToolCall) (out tools.Result, allowed bool, readName string) {
	refuse := func(msg string) (tools.Result, bool, string) {
		return tools.Result{Output: msg, IsError: true}, false, ""
	}
	if tc.Name == memory.ToolName {
		var fields map[string]any
		if err := json.Unmarshal(tc.Arguments, &fields); err != nil {
			return refuse("refused: invalid memory arguments: " + err.Error())
		}
		op, _ := fields["op"].(string)
		name, _ := fields["name"].(string)
		args := tc.Arguments
		// 模型有时只给 name 省略 op：按 read 归一后再走真实 ReadTool（否则
		// 生产工具会报 unknown op）；其余非只读 op 仍然硬拒并记绕路。
		if op == "" && name != "" {
			fields["op"] = "read"
			op = "read"
			b, err := json.Marshal(fields)
			if err != nil {
				return refuse("refused: cannot normalize memory arguments: " + err.Error())
			}
			args = b
		}
		if !evalReadOnlyOps[op] {
			return refuse(fmt.Sprintf("refused: op %q is not available on the read-only memory tool", op))
		}
		out = reg.Call(ctx, tc.Name, args)
		a := struct {
			Op   string `json:"op"`
			Name string `json:"name"`
		}{Op: op, Name: name}
		if a.Op == "read" && a.Name != "" && !out.IsError {
			readName = a.Name
		}
		return out, true, readName
	}
	if tc.Name == (tools.CurrentTime{}).Spec().Name {
		return reg.Call(ctx, tc.Name, tc.Arguments), true, ""
	}
	return refuse(fmt.Sprintf("refused: tool %q is not available in the eval read-only tool face", tc.Name))
}

// behaveCall 驱动生产只读工具循环（behave/quality）：模型可调 get_current_time
// 与 memory 只读 op（read/list/about/history），调用在带快照 scope 的 ctx 上
// 真实执行（memory read 读的是 rebuild 出的临时库），结果回填后继续，直到
// 输出正文或耗尽 maxSteps。非白名单调用被硬拒并记入 ToolCalls（绕路）；最终
// 文本步之前的白名单调用不算绕路，但必须真的执行成功（ToolLog ok/chars）。
func behaveCall(ctx context.Context, ch channel, msgs []agent.Message, reg *tools.Registry, maxSteps int) result {
	started := time.Now()
	cur := append([]agent.Message(nil), msgs...)
	var res result
	for step := range maxSteps {
		cctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
		resp, err := ch.client().Chat(cctx, cur, reg.Specs(), nil)
		cancel()
		res.Model, res.Msgs, res.DurMs, res.Steps = ch.model, len(cur), time.Since(started).Milliseconds(), step+1
		if err != nil {
			res.Error = err.Error()
			return res
		}
		if u := resp.Message.Usage; u != nil {
			res.PromptTok, res.CompleteTok, res.Cached = u.Prompt, u.Completion, u.Cached
		}
		res.Content, res.Thinking, res.Finish = resp.Message.Content, resp.Message.Thinking, string(resp.FinishReason)
		if len(resp.Message.ToolCalls) == 0 {
			return res
		}
		cur = append(cur, resp.Message)
		for _, tc := range resp.Message.ToolCalls {
			out, allowed, readName := runReadOnlyTool(ctx, reg, tc)
			if !allowed {
				res.ToolCalls = append(res.ToolCalls, map[string]any{
					"name": tc.Name, "args": string(tc.Arguments), "refused": true,
				})
			} else {
				entry := map[string]any{"name": tc.Name, "args": string(tc.Arguments),
					"ok": !out.IsError, "chars": len(out.Output)}
				// （args 为模型原始参数；memory 缺 op 时已在 runReadOnlyTool 内归一为 read）
				if out.IsError {
					entry["err"] = firstLine(out.Output)
				}
				res.ToolLog = append(res.ToolLog, entry)
				if readName != "" {
					res.Reads = append(res.Reads, readName)
				}
				if out.IsError {
					// 白名单调用执行失败（例如 memory read 缺 scope 报错）也记绕路：
					// gate 必须证明工具真的读到了快照内容，不能静默放行。
					res.ToolCalls = append(res.ToolCalls, map[string]any{
						"name": tc.Name, "args": string(tc.Arguments), "error": firstLine(out.Output),
					})
				}
			}
			content := out.Output
			if out.IsError && content == "" {
				content = "error"
			}
			cur = append(cur, agent.Message{Role: agent.RoleTool, ToolCallID: tc.ID, Content: content})
		}
		if step == maxSteps-1 {
			res.Finish = "max_steps"
			// 步数耗尽仍停在工具调用上：这些调用同样算绕路。
			res.ToolCalls = append(res.ToolCalls, toolCallMaps(resp.Message.ToolCalls)...)
			res.Content = ""
			return res
		}
	}
	return res
}

// ---- experiment ----------------------------------------------------------------

type rebuilt struct {
	soul     string
	mem      memoryView
	sys      string // production system prompt at memver
	sysRules string // same, with the dropped rule bodies restored
	view     []agent.Message
	bView    []agent.Message // arm B: system + production-compacted view
	reg      *tools.Registry
	specs    []tools.Spec
	overhead int
}

// prodOpts / prodCompactConfig are the production sampling and compactor
// settings of cmd/runebot (RUNE_REASONING_EFFORT=high, RUNE_MAX_COMPLETION_TOKENS,
// 1M window → default compaction line 200K / reminder 180K, companion prompt).
func prodOpts() llm.Opts {
	return llm.Opts{ReasoningEffort: prodEffort, MaxCompletionTokens: prodMaxCompletion}
}

func prodCompactConfig(overhead int) compact.Config {
	return compact.Config{
		Window: prodWindow, MaxOutput: prodMaxOutput, Auto: true, Overhead: overhead,
		HeadMessages: -1, Prompt: compact.CompanionPrompt,
	}
}

func rebuild(c *config) (rebuilt, error) {
	rb := rebuilt{}
	soul, err := os.ReadFile(c.soul)
	if err != nil {
		return rb, err
	}
	rb.soul = string(soul)
	if rb.mem, err = rebuildMemory(c.memory, c.memver); err != nil {
		return rb, err
	}
	rb.reg = prodTools(rb.mem.live)
	rb.specs = rb.reg.Specs()
	rb.overhead = compact.TextTokens(string(mustJSON(rb.specs)))
	rb.sys = buildSystem(rb.soul, rb.mem.text, rb.reg)
	rb.sysRules = buildSystem(rb.soul, withRules(rb.mem, ruleBodyStory, ruleBodyBond), rb.reg)
	fmt.Printf("memory rebuild: memver=%d entries=%d index_bytes=%d body_bytes=%d injected=%d/%d\n",
		c.memver, len(rb.mem.rows), rb.mem.indexBytes, rb.mem.bodyBytes, len(rb.mem.injected), len(rb.mem.rows))
	fmt.Printf("  injected: %s\n", strings.Join(rb.mem.injected, ", "))
	fmt.Printf("  dropped:  %s\n", strings.Join(rb.mem.droppedBodies, ", "))
	fmt.Printf("system: %d bytes (prod turn_end system_bytes must match); with rules restored: %d bytes\n", len(rb.sys), len(rb.sysRules))
	for _, w := range rb.mem.walk {
		state := "IN "
		if !w.in {
			state = "OUT"
		}
		if !w.in && (len(rb.mem.walk) == 0) {
			continue
		}
		fmt.Printf("  %s %-40s %6dB cum=%6d\n", state, w.name, w.bytes, w.cum)
	}
	if rb.view, err = loadView(c.sessions, c.session, c.upto); err != nil {
		rb.mem.closeLive()
		return rb, err
	}
	return rb, nil
}

// armMessages builds the request for an arm: system + history + the new user prompt.
// quality: A full view · B compacted view (caller swaps in rb.bView) · C3/C7 last
// N user turns · G full view without tool traffic · D system only · E system only
// with dropped rule bodies restored · F arm D on the second channel.
// behave: base = production system + full view · rules = same with the dropped
// rule bodies restored. "The model calls a tool" is measured over the whole
// turn: tools that run (read-only memory read etc.) are executed and the turn
// continues; only ending on tool calls counts as a detour.
func (rb *rebuilt) armMessages(arm string, prompt string, now time.Time) []agent.Message {
	var h []agent.Message
	sys := rb.sys
	switch arm {
	case "A", "B", "base":
		h = rb.view
	case "G":
		h = strip(rb.view)
	case "C3":
		h = lastTurns(rb.view, 3)
	case "C7":
		h = lastTurns(rb.view, 7)
	case "D", "F":
	case "E":
		sys = rb.sysRules
	case "rules":
		h, sys = rb.view, rb.sysRules
	default:
		return nil
	}
	user := agent.Message{Role: agent.RoleUser, Content: prompt, CreatedAt: now.UnixMilli()}
	h = runtimeDecorate(append(append([]agent.Message(nil), h...), user), now)
	return append([]agent.Message{{Role: agent.RoleSystem, Content: sys}}, h...)
}

func experiment(c *config) error {
	rb, err := rebuild(c)
	if err != nil {
		return err
	}
	defer rb.mem.closeLive()
	// The request time: 30s after the last row of the view (the gap text in
	// <runtime-context> then reads like production).
	now := time.UnixMilli(lastCreated(rb.view)).Add(30 * time.Second)
	full := rb.armMessages("A", c.prompt, now)
	fmt.Printf("view: rows<=%d messages=%d est_tokens(full+prompt)=%d est_tokens(D)=%d\n",
		c.upto, len(rb.view), compact.Estimate(full, rb.overhead), compact.Estimate(rb.armMessages("D", c.prompt, now), rb.overhead))
	for _, arm := range []string{"A", "G", "C3", "C7"} {
		fmt.Printf("  arm %s: messages=%d est_tokens=%d\n", arm, len(rb.armMessages(arm, c.prompt, now))-1, compact.Estimate(rb.armMessages(arm, c.prompt, now), rb.overhead))
	}
	if c.mode == "reconstruct" {
		if c.out == "" {
			return nil
		}
		if err := os.MkdirAll(c.out, 0o700); err != nil {
			return err
		}
		var b strings.Builder
		for i, m := range full {
			fmt.Fprintf(&b, "### [%d] %s kind=%q id=%d\n%s\n\n", i, m.Role, m.Kind, m.ID, m.Content)
			for _, tc := range m.ToolCalls {
				fmt.Fprintf(&b, "  tool_call %s %s\n", tc.Name, tc.Arguments)
			}
		}
		var rules strings.Builder
		for _, n := range []string{ruleBodyStory, ruleBodyBond} {
			fmt.Fprintf(&rules, "===== %s =====\n%s\n\n", n, rb.mem.rows[n].body)
		}
		for path, body := range map[string]string{
			"system.md": rb.sys, "view.md": b.String(), "dropped-rules.md": rules.String(),
		} {
			if err := os.WriteFile(filepath.Join(c.out, path), []byte(body), 0o600); err != nil {
				return err
			}
		}
		return nil
	}
	if c.mode == "compact" {
		return compactRepro(c, &rb)
	}

	var arms []string
	for _, a := range strings.Split(c.arms, ",") {
		if a = strings.TrimSpace(a); a != "" {
			arms = append(arms, a)
		}
	}
	ch, err := loadChannel(c.env, "", prodOpts())
	if err != nil {
		return err
	}
	var ch2 channel
	if c.env2 != "" {
		if ch2, err = loadChannel(c.env2, c.model2, llm.Opts{ThinkingType: "adaptive", ReasoningSplit: true, MaxCompletionTokens: prodMaxCompletion}); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(c.out, 0o700); err != nil {
		return err
	}
	name := fmt.Sprintf("%s-v%d-%d.jsonl", c.mode, c.memver, c.upto)
	jl, err := os.OpenFile(filepath.Join(c.out, name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer jl.Close()

	// Arm B: compact the view once with the production compactor, before the runs.
	if contains(arms, "B") {
		bmsgs, err := compactOnce(c, &rb, ch)
		if err != nil {
			fmt.Printf("arm B: production compaction failed: %v (arm B falls back to the offloaded view)\n", err)
		}
		rb.bView = bmsgs
	}

	type job struct {
		arm string
		run int
	}
	var jobs []job
	for _, a := range arms {
		for r := 1; r <= c.runs; r++ {
			jobs = append(jobs, job{a, r})
		}
	}
	sem := make(chan struct{}, c.conc)
	var wg sync.WaitGroup
	var mu sync.Mutex
	for i, j := range jobs {
		wg.Add(1)
		go func(j job, i int) {
			defer wg.Done()
			rng := rand.New(rand.NewPCG(c.seed, uint64(i)+1))
			time.Sleep(time.Duration(rng.IntN(1500)) * time.Millisecond)
			sem <- struct{}{}
			defer func() { <-sem }()
			ch := ch
			if j.arm == "F" {
				ch = ch2
			}
			var msgs []agent.Message
			if j.arm == "B" {
				msgs = append(append([]agent.Message(nil), rb.bView...), rb.armMessages("D", c.prompt, now)[1:]...)
			} else {
				msgs = rb.armMessages(j.arm, c.prompt, now)
			}
			var res result
			if c.mode == "behave" || c.mode == "quality" {
				// 合并 #12/#14 后生产 bot 带只读 memory 工具：behave/quality 都跑
				// 真实只读工具循环（带快照 scope 执行白名单调用并续跑），避免把
				// 合法的 memory read 当成绕路，或无工具时模型把工具调用写成 DSML 正文。
				// 步数上限与生产 bot 的 maxToolSteps=8 对齐。
				res = behaveCall(memScopeCtx(), ch, msgs, rb.reg, 8)
			} else {
				res = call(ch, msgs, rb.specs)
			}
			res.Mode, res.Arm, res.Run, res.Prompt = c.mode, j.arm, j.run, c.prompt
			res.EstTokens = compact.Estimate(msgs, rb.overhead)
			b, _ := json.Marshal(res)
			mu.Lock()
			jl.Write(append(b, '\n'))
			mu.Unlock()
			fmt.Printf("%-3s run%d %-16s est=%-6d prompt=%-6d completion=%-5d detour=%d reads=%d steps=%d finish=%s retries=%d dur=%dms %s\n",
				j.arm, j.run, res.Model, res.EstTokens, res.PromptTok, res.CompleteTok,
				len(res.ToolCalls), len(res.Reads), res.Steps, res.Finish, res.Retries, res.DurMs, firstLine(res.Error))
		}(j, i)
	}
	wg.Wait()
	return nil
}

// ---- multihop gate (issue #21) -----------------------------------------------

// multiHopFact is one fact the answer must contain: AND over groups, OR within
// a group (alternatives the model may phrase differently).
type multiHopFact struct {
	label  string
	groups [][]string
}

func (f multiHopFact) ok(answer string) bool {
	low := strings.ToLower(answer)
	for _, g := range f.groups {
		hit := false
		for _, alt := range g {
			if strings.Contains(low, strings.ToLower(alt)) {
				hit = true
				break
			}
		}
		if !hit {
			return false
		}
	}
	return true
}

// multiHopQuestion is one >=2-memory synthesis question of the P2 retrieval
// regression gate (proposal v2 §2.2 / §2.6). Facts come from multiple memories
// that are visible through the L2 index + memory read + related links.
type multiHopQuestion struct {
	id     string
	prompt string
	facts  []multiHopFact
}

var multiHopQuestions = []multiHopQuestion{
	{
		id: "ray-birthday-mama-agreement",
		prompt: "只依据你的记忆回答（不确定的就说不知道）：" +
			"Ray 的生日是哪天？为什么大大熊不能喊 Alfred「妈妈」？" +
			"我们约定了每天哪两个时间点主动找她？",
		facts: []multiHopFact{
			{label: "birthday", groups: [][]string{
				{"09-22", "9月22", "9 月 22", "九月二十二"},
			}},
			{label: "mama-only-ray", groups: [][]string{
				{"妈妈"},
				{"不能", "不得", "不许", "不可以", "只有 Ray", "只有你", "只有她", "只归", "只保留", "只叫 Alfred", "只能叫 Alfred"},
			}},
			{label: "midday-agreement", groups: [][]string{
				{"12:00", "12 点", "十二点", "中午十二点"},
				{"18:00", "18 点", "六点", "下午六点", "傍晚六点"},
			}},
		},
	},
	{
		id: "story-rules-1018-stop",
		prompt: "只依据你的记忆回答（不确定的就说不知道）：" +
			"讲睡前故事时，大大熊和小小狗分别代表什么？" +
			"2026-10-18 那次故事为什么被叫停？她说「你不要讲了」时你应该怎么做？",
		facts: []multiHopFact{
			{label: "role-mapping", groups: [][]string{
				{"大大熊"},
				{"小小狗"},
				{"男朋友", "人形", "Ray 本人", "Ray本人", "她自己", "是她本人"},
			}},
			{label: "stop-event-1018", groups: [][]string{
				{"10-18", "10 月 18", "十月十八"},
				{"小月亮", "角色被替换", "角色替换", "叫停", "不要讲了"},
			}},
			{label: "stop-immediately", groups: [][]string{
				{"立即停", "立刻停", "马上停", "立即停止", "立刻停止", "马上停止"},
				{"不追问", "不续讲", "不立刻开新故事", "不要追问", "不继续讲"},
			}},
		},
	},
}

// copyFile copies src to a new temp file so memory.Open migrations never touch
// the read-only production snapshot.
func copyTempFile(src string) (string, func(), error) {
	b, err := os.ReadFile(src)
	if err != nil {
		return "", nil, err
	}
	f, err := os.CreateTemp("", "narrative-mem-*.db")
	if err != nil {
		return "", nil, err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		os.Remove(f.Name())
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		os.Remove(f.Name())
		return "", nil, err
	}
	return f.Name(), func() { os.Remove(f.Name()) }, nil
}

// evalReadOnlyOps is the op set the multihop gate may execute. It mirrors the
// production read-only memory tool (memory.ReadTool); anything else is
// refused before reaching the tool so a write op can never mutate the
// snapshot during a retrieval measurement.
var evalReadOnlyOps = map[string]bool{"read": true, "list": true, "about": true, "history": true}

// runMultiHopTurn runs one question through a small tool loop against the
// read-only memory tool (max maxSteps model calls) and returns the final text
// and the memory names the model read.
func runMultiHopTurn(ctx context.Context, ch channel, sys string, tool tools.Tool,
	question string, maxSteps int) (answer string, reads []string, err error) {
	msgs := []agent.Message{
		{Role: agent.RoleSystem, Content: sys},
		{Role: agent.RoleUser, Content: question},
	}
	specs := []tools.Spec{tool.Spec()}
	for step := range maxSteps {
		cctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
		resp, err := ch.client().Chat(cctx, msgs, specs, nil)
		cancel()
		if err != nil {
			return "", reads, fmt.Errorf("step %d: %w", step+1, err)
		}
		msgs = append(msgs, resp.Message)
		if len(resp.Message.ToolCalls) == 0 {
			return resp.Message.Content, reads, nil
		}
		for _, tc := range resp.Message.ToolCalls {
			var out string
			if tc.Name != memory.ToolName {
				out = fmt.Sprintf("unknown tool %q: only %s is available", tc.Name, memory.ToolName)
			} else {
				var a struct {
					Op   string `json:"op"`
					Name string `json:"name"`
				}
				_ = json.Unmarshal(tc.Arguments, &a)
				if !evalReadOnlyOps[a.Op] {
					out = fmt.Sprintf("refused: op %q is not available on the read-only memory tool", a.Op)
				} else {
					out, err = tool.Run(ctx, tc.Arguments)
					if err != nil {
						out = "error: " + err.Error()
					}
					if a.Op == "read" {
						reads = append(reads, a.Name)
					}
				}
			}
			msgs = append(msgs, agent.Message{Role: agent.RoleTool, ToolCallID: tc.ID, Content: out})
		}
	}
	return "", reads, fmt.Errorf("tool step limit %d exceeded", maxSteps)
}

// multiHopGate is the P2 memory retrieval regression gate (issue #21). It
// rebuilds the production memory block from the snapshot, runs the multi-hop
// questions with the production read-only memory tool, and fails unless every
// required fact appears in the final answer.
func multiHopGate(c *config) error {
	if c.memory == "" || c.soul == "" || c.env == "" {
		return fmt.Errorf("multihop needs -memory, -soul and -env")
	}
	soul, err := os.ReadFile(c.soul)
	if err != nil {
		return err
	}
	tmp, cleanup, err := copyTempFile(c.memory)
	if err != nil {
		return err
	}
	defer cleanup()
	mem, err := memory.New(nil, nil, memory.Config{DBPath: tmp, Profile: memory.Lookup("companion")})
	if err != nil {
		return err
	}
	defer mem.Close()
	ctx := scope.WithScope(context.Background(), scope.Scope{TenantID: tenantID, SubjectID: subject, SessionID: "eval"})
	r, err := mem.Render(ctx)
	if err != nil {
		return err
	}
	heads, err := mem.ListHeaders(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("multihop memory: entries=%d index_bytes=%d full_index_bytes=%d body_bytes=%d stale_marked=%d search_due=%v\n",
		len(heads), r.IndexBytes, r.IndexFullBytes, r.BodyBytes, strings.Count(r.Text, " · stale"),
		memory.SearchDue(len(heads), r.IndexFullBytes))
	if r.IndexBytes > memory.SearchUpgradeIndexBytes {
		return fmt.Errorf("index %d bytes exceeds limit %d", r.IndexBytes, memory.SearchUpgradeIndexBytes)
	}
	// Read-only tool face: only read/list/about/history, matching issue #21's
	// acceptance (never ChatTool/ChatGuide, which offer propose/forget).
	tool := mem.ReadTool()
	sys := prompt.BuildBot(prompt.Env{
		Soul: string(soul), Tools: []tools.Spec{tool.Spec()},
		MemoryGuide: mem.ReadOnlyGuide(), MemoryBody: r.Text,
	})
	ch, err := loadChannel(c.env, "", prodOpts())
	if err != nil {
		return err
	}
	runs := c.runs
	if runs <= 0 {
		runs = 1
	}
	type gateRecord struct {
		Question string   `json:"question"`
		Run      int      `json:"run"`
		Pass     bool     `json:"pass"`
		Reads    []string `json:"reads,omitempty"`
		Missing  []string `json:"missing,omitempty"`
		Answer   string   `json:"answer,omitempty"`
		Err      string   `json:"err,omitempty"`
	}
	var recs []gateRecord
	failed := 0
	for _, q := range multiHopQuestions {
		for run := 1; run <= runs; run++ {
			rec := gateRecord{Question: q.id, Run: run}
			answer, reads, err := runMultiHopTurn(ctx, ch, sys, tool, q.prompt, 6)
			rec.Reads, rec.Answer = reads, answer
			if err != nil {
				rec.Err = err.Error()
			} else {
				for _, f := range q.facts {
					if !f.ok(answer) {
						rec.Missing = append(rec.Missing, f.label)
					}
				}
				rec.Pass = len(rec.Missing) == 0
			}
			if !rec.Pass {
				failed++
				fmt.Printf("multihop FAIL q=%s run=%d reads=%v missing=%v err=%s answer=%q\n",
					q.id, run, reads, rec.Missing, errString(err), firstLine(answer))
			} else {
				fmt.Printf("multihop PASS q=%s run=%d reads=%v answer_chars=%d\n",
					q.id, run, reads, len([]rune(answer)))
			}
			recs = append(recs, rec)
		}
	}
	if c.out != "" {
		if err := os.MkdirAll(c.out, 0o700); err != nil {
			return err
		}
		b, _ := json.MarshalIndent(map[string]any{
			"entries": len(heads), "index_bytes": r.IndexBytes, "full_index_bytes": r.IndexFullBytes,
			"body_bytes": r.BodyBytes, "records": recs,
		}, "", " ")
		if err := os.WriteFile(filepath.Join(c.out, "multihop-gate.json"), b, 0o600); err != nil {
			return err
		}
	}
	if failed > 0 {
		return fmt.Errorf("multihop gate: %d/%d runs failed", failed, len(recs))
	}
	fmt.Printf("multihop gate: PASS %d/%d runs\n", len(recs), len(recs))
	return nil
}

// ---- compact -------------------------------------------------------------------

// evalCtx is the scope the compactor writes under (system tenant: the
// snapshot copy holds sessions of several tenants).
func evalCtx(c *config) context.Context {
	return scope.WithSession(scope.WithScope(context.Background(), scope.SystemScope(".")), c.session)
}

// runMaintain runs the production compactor once on [system + view] and
// records every LLM call the compactor made. It returns the maintained view
// and the estimate before/after. c.sessions must be a copy: the compactor
// appends view_clear / summary / boundary rows to it.
func runMaintain(c *config, rb *rebuilt, ch channel, msgs []agent.Message) ([]agent.Message, int, int, []recCall, error) {
	st, err := sqlite.Open(c.sessions)
	if err != nil {
		return nil, 0, 0, nil, err
	}
	defer st.Close()
	rec := &recLLM{LLM: ch.client()}
	comp, err := compact.New(rec, st, prodCompactConfig(rb.overhead))
	if err != nil {
		return nil, 0, 0, nil, err
	}
	before := compact.Estimate(msgs, rb.overhead)
	next, err := comp.Compact(evalCtx(c), msgs, "manual")
	after := compact.Estimate(next, rb.overhead)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return next, before, after, append([]recCall(nil), rec.calls...), err
}

// compactOnce builds arm B: system + production-compacted view.
func compactOnce(c *config, rb *rebuilt, ch channel) ([]agent.Message, error) {
	msgs := append([]agent.Message{{Role: agent.RoleSystem, Content: rb.sys}}, rb.view...)
	next, before, after, calls, err := runMaintain(c, rb, ch, msgs)
	for i, rc := range calls {
		fmt.Printf("arm B: compaction call %d: messages=%d input_chars=%d content_chars=%d err=%s\n",
			i+1, rc.Messages, rc.InputLen, len(rc.Content), firstLine(rc.Err))
	}
	fmt.Printf("arm B: est_tokens before=%d after=%d err=%v\n", before, after, err)
	if c.out != "" {
		b, _ := json.MarshalIndent(map[string]any{"before": before, "after": after, "err": errString(err), "calls": calls}, "", " ")
		_ = os.WriteFile(filepath.Join(c.out, fmt.Sprintf("compact-%d.json", c.upto)), b, 0o600)
	}
	if err != nil {
		return next, err
	}
	return next, nil
}

// compactRepro reproduces the production auto-compaction path on the view
// (Maintain: offload, then summarize) and records the raw summary response.
func compactRepro(c *config, rb *rebuilt) error {
	ch, err := loadChannel(c.env, "", prodOpts())
	if err != nil {
		return err
	}
	if err := os.MkdirAll(c.out, 0o700); err != nil {
		return err
	}
	msgs := append([]agent.Message{{Role: agent.RoleSystem, Content: rb.sys}}, rb.view...)
	// Maintain needs the compactor with Auto on; go through the same path with
	// the usage anchor the production slot had (rows carry usage_json).
	st, err := sqlite.Open(c.sessions)
	if err != nil {
		return err
	}
	defer st.Close()
	rec := &recLLM{LLM: ch.client()}
	comp, err := compact.New(rec, st, prodCompactConfig(rb.overhead))
	if err != nil {
		return err
	}
	before := compact.Estimate(msgs, rb.overhead)
	started := time.Now()
	var next []agent.Message
	if c.force {
		next, err = comp.Compact(evalCtx(c), msgs, "manual")
	} else {
		next, err = comp.Maintain(evalCtx(c), msgs)
	}
	after := compact.Estimate(next, rb.overhead)
	rec.mu.Lock()
	calls := append([]recCall(nil), rec.calls...)
	rec.mu.Unlock()
	fmt.Printf("compact repro: upto=%d est_before=%d est_after=%d calls=%d err=%v dur=%s\n",
		c.upto, before, after, len(calls), err, time.Since(started).Round(time.Millisecond))
	fmt.Printf("compact line: reminder=%d compact=%d block=%d\n",
		comp.Config().ReminderLine(), comp.Config().CompactLine(), comp.Config().BlockLine())
	for i, rc := range calls {
		fmt.Printf("  call %d: messages=%d input_chars=%d content_chars=%d thinking_chars=%d err=%s\n",
			i+1, rc.Messages, rc.InputLen, len(rc.Content), len(rc.Thinking), firstLine(rc.Err))
	}
	b, _ := json.MarshalIndent(map[string]any{"upto": c.upto, "est_before": before, "est_after": after,
		"err": errString(err), "calls": calls}, "", " ")
	return os.WriteFile(filepath.Join(c.out, fmt.Sprintf("compact-repro-%d.json", c.upto)), b, 0o600)
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func sortedKeys(m map[string]memRow) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 160 {
		s = s[:160] + "…"
	}
	return s
}

// ---- judge ---------------------------------------------------------------------

type score struct {
	Arm       string `json:"arm"`
	Run       int    `json:"run"`
	Plot      int    `json:"plot"`
	Persona   int    `json:"persona"`
	Style     int    `json:"style"`
	Fragments int    `json:"fragments"`
	IsStory   bool   `json:"is_story"`
	Notes     string `json:"notes"`
	Raw       string `json:"raw,omitempty"`
	Error     string `json:"error,omitempty"`
}

const judgeSystem = `你是严格的故事评审。只依据资料打分，不要猜测输出来自哪个系统。只输出一个 JSON 对象，不要输出其他文字。
字段：
- plot（1-5 整数）情节连贯：有清晰的起因、经过、结果；没有凭空冒出来的设定或物件；结尾由前文推出。5=因果链完整；3=有断点但能看懂；1=断裂、流水账。
- persona（1-5 整数）人设一致：只出现人设里定义的角色，性格与关系符合人设；不出现现实人名；不偷换角色。5=完全符合；3=有小偏差；1=角色错乱。
- style（1-5 整数）风格贴合：与风格标杆接近的程度——一句一行、动作多、停顿多、留白多、童话感、节奏慢、逻辑通顺。5=很接近；3=部分接近；1=完全不同。
- fragments（≥0 整数）指令残片数：输出里混入的英文思考片段、系统或工具指令文字、XML 标签、harness 提示、自我评价或道歉式旁白（"这个故事可能不好"之类）的条数。
- is_story（true/false）：输出主体是一个故事，不是反问、拒绝或闲聊。
- notes（不超过 40 字）：主要问题。

资料：
%s`

// judgeReply is the tolerant decode of the judge JSON (numbers may arrive as strings).
type judgeReply struct {
	Plot      json.Number `json:"plot"`
	Persona   json.Number `json:"persona"`
	Style     json.Number `json:"style"`
	Fragments json.Number `json:"fragments"`
	IsStory   any         `json:"is_story"`
	Notes     string      `json:"notes"`
}

func (j judgeReply) num(n json.Number, def int) int {
	if v, err := n.Int64(); err == nil {
		return int(v)
	}
	f, err := n.Float64()
	if err != nil {
		return def
	}
	return int(f + 0.5)
}

func (j judgeReply) story() bool {
	switch v := j.IsStory.(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(strings.TrimSpace(v), "true")
	}
	return false
}

// parseJudgeJSON extracts the first JSON object from the judge content.
func parseJudgeJSON(s string) (judgeReply, error) {
	var r judgeReply
	s = strings.ReplaceAll(s, "```json", "```")
	if i, j := strings.Index(s, "{"), strings.LastIndex(s, "}"); i >= 0 && j > i {
		s = s[i : j+1]
	}
	err := json.Unmarshal([]byte(s), &r)
	return r, err
}

func judgeAll(c *config) error {
	soul, err := os.ReadFile(c.soul)
	if err != nil {
		return err
	}
	ref, err := os.ReadFile(c.ref)
	if err != nil {
		return err
	}
	jenv := c.jenv
	if jenv == "" {
		jenv = c.env
	}
	ch, err := loadChannel(jenv, c.jmodel, llm.Opts{})
	if err != nil {
		return err
	}
	system := fmt.Sprintf(judgeSystem, "【人设与规则】\n"+string(soul)+"\n\n【风格标杆（用户认可的故事）】\n"+string(ref))

	f, err := os.Open(c.in)
	if err != nil {
		return err
	}
	defer f.Close()
	var recs []result
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var r result
		if err := json.Unmarshal(line, &r); err != nil {
			return fmt.Errorf("%s: %w", c.in, err)
		}
		if r.Error == "" && strings.TrimSpace(r.Content) != "" {
			recs = append(recs, r)
		}
	}
	if err := sc.Err(); err != nil {
		return err
	}
	if len(recs) == 0 {
		return fmt.Errorf("%s: no successful outputs", c.in)
	}
	// Judge in shuffled order: the judge never sees the arm label.
	rng := rand.New(rand.NewPCG(c.seed, 99))
	rng.Shuffle(len(recs), func(i, j int) { recs[i], recs[j] = recs[j], recs[i] })
	outPath := strings.TrimSuffix(c.in, ".jsonl") + ".scores.jsonl"
	out, err := os.OpenFile(outPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()

	scores := make([]score, len(recs))
	sem := make(chan struct{}, c.conc)
	var wg sync.WaitGroup
	for i := range recs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			r := recs[i]
			user := fmt.Sprintf("【用户请求】\n%s\n\n【待评输出】\n%s", r.Prompt, r.Content)
			res := call(ch, []agent.Message{{Role: agent.RoleSystem, Content: system}, {Role: agent.RoleUser, Content: user}}, nil)
			s := score{Arm: r.Arm, Run: r.Run}
			if res.Error != "" {
				s.Error = res.Error
			} else if j, err := parseJudgeJSON(res.Content); err != nil {
				s.Error, s.Raw = "judge json: "+err.Error(), firstLine(res.Content)
			} else {
				s.Plot, s.Persona, s.Style, s.Fragments = j.num(j.Plot, 0), j.num(j.Persona, 0), j.num(j.Style, 0), j.num(j.Fragments, 0)
				s.IsStory, s.Notes = j.story(), j.Notes
			}
			scores[i] = s
		}(i)
	}
	wg.Wait()
	enc := json.NewEncoder(out)
	for _, s := range scores {
		if err := enc.Encode(s); err != nil {
			return err
		}
	}
	printScores(scores)
	fmt.Println("scores →", outPath)
	return nil
}

// printScores prints mean scores per arm: n, plot/persona/style means, fragment
// total, story count, judge errors.
func printScores(scores []score) {
	type agg struct{ n, plot, persona, style, frag, stories, errs int }
	byArm := map[string]*agg{}
	var order []string
	for _, s := range scores {
		a, ok := byArm[s.Arm]
		if !ok {
			a = &agg{}
			byArm[s.Arm] = a
			order = append(order, s.Arm)
		}
		if s.Error != "" {
			a.errs++
			continue
		}
		a.n++
		a.plot += s.Plot
		a.persona += s.Persona
		a.style += s.Style
		a.frag += s.Fragments
		if s.IsStory {
			a.stories++
		}
	}
	sort.Strings(order)
	fmt.Printf("%-6s %2s %9s %9s %9s %10s %8s %6s\n", "arm", "n", "plot", "persona", "style", "fragments", "is_story", "errors")
	mean := func(sum, n int) string {
		if n == 0 {
			return "-"
		}
		return fmt.Sprintf("%.2f", float64(sum)/float64(n))
	}
	for _, arm := range order {
		a := byArm[arm]
		fmt.Printf("%-6s %2d %9s %9s %9s %10d %5d/%-2d %6d\n", arm, a.n, mean(a.plot, a.n), mean(a.persona, a.n), mean(a.style, a.n), a.frag, a.stories, a.n, a.errs)
	}
}
