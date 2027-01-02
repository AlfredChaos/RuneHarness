// Command runebot 把 RuneHarness 装配成 headless 网关进程：
// 没有 TUI，外部客户端经 WS（bear 轨）或 HTTP/SSE 接入。
//
// 与 main.go（CLI）的关系：同一套 agent/tools/permission/compact/
// memory/cron 装配，差异只在前后台——CLI 把回调送给 Bubble Tea，
// 这里送给 runner 的每 chat 事件账本；Ask 不再是弹窗，而是路由到
// 该 chat 的客户端。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"runeharness/internal/agent"
	"runeharness/internal/breaker"
	"runeharness/internal/compact"
	"runeharness/internal/config"
	"runeharness/internal/cron"
	"runeharness/internal/gateway"
	"runeharness/internal/llm"
	"runeharness/internal/memory"
	"runeharness/internal/naming"
	"runeharness/internal/permission"
	"runeharness/internal/prompt"
	"runeharness/internal/push"
	"runeharness/internal/runner"
	"runeharness/internal/scope"
	"runeharness/internal/session/sqlite"
	"runeharness/internal/skill"
	"runeharness/internal/tools"
	"runeharness/internal/wake"

	// 容器运行时（alpine）没有 zoneinfo，time.LoadLocation 对任何命名时区
	// 都报 invalid（cron_create tz 参数实测踩中）；嵌入 tzdata 一劳永逸。
	_ "time/tzdata"
)

const maxToolSteps = 8

func main() {
	listen := flag.String("listen", envOr("RUNE_LISTEN", "127.0.0.1:8765"), "listen address")
	profile := flag.String("profile", envOr("RUNE_MEMORY_PROFILE", "generic"), "memory profile")
	flag.Parse()

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	if cfg.MemoryProfile == "" {
		cfg.MemoryProfile = *profile
	}

	// 日志级别：RUNE_LOG_LEVEL 默认 info，debug 打开内部打点（plan §4）。
	lvl := slog.LevelInfo
	if strings.EqualFold(os.Getenv("RUNE_LOG_LEVEL"), "debug") {
		lvl = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: lvl})))

	// 认证：RUNE_TOKENS 静态表，格式 "tk1=tenant:subject,tk2=tenant2:"。
	tokens, err := gateway.StaticTokens(os.Getenv("RUNE_TOKENS"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	auth := gateway.StaticAuth(tokens)

	// 部署唯一租户：单租户部署里 RUNE_TOKENS 表的租户即本进程全部用户。
	// cron 链（调度器点火 scope、通知归属回落）都按它对齐——gwScope 的
	// "gateway" 是进程内部身份，与 durable 任务落盘时按请求租户打的标
	// 不一致会让任务永不点火、通知写成任何租户都查不到的孤儿。
	fallbackTenant := "local"
	for _, name := range slices.Sorted(maps.Keys(tokens)) {
		if t := tokens[name].TenantID; t != "" {
			fallbackTenant = t
			break
		}
	}

	wd, _ := os.Getwd()
	// 后台组件（dream/cron 点火）用系统租户 scope：跨租户枚举会话/任务，
	// 落库与通知按数据自带归属回填真实租户。HTTP 请求路径拿不到
	// scope.System()——auth 解析出的 Token 没有 System 位。
	gwScope := scope.SystemScope(wd)

	dbPath := cfg.DBPath
	if dbPath == "" {
		if dbPath, err = config.DefaultDBPath(); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
	}
	store, err := sqlite.Open(dbPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	defer store.Close()

	opts := llm.Opts{
		ReasoningEffort:     cfg.ReasoningEffort,
		ThinkingType:        cfg.ThinkingType,
		ReasoningSplit:      cfg.ReasoningSplit,
		Temperature:         cfg.Temperature,
		TopP:                cfg.TopP,
		MaxCompletionTokens: cfg.MaxCompletionTokens,
	}
	model := llm.NewClientTuned(cfg.APIKey, cfg.BaseURL, cfg.Model, opts)

	env := prompt.Env{Workspace: wd, Platform: runtime.GOOS + "/" + runtime.GOARCH}
	env.Soul = prompt.LoadSoul(os.Getenv("RUNE_SOUL"))
	// 技能：#43 起 runebot 走 bot 目录（skill 工具按名加载正文）。
	// 扫描为空时与旧行为一致——不注入技能段、不注册 skill 工具。
	skills := skill.Scan(skillsDir())
	if len(skills) > 0 {
		env.Skills = skill.BotCatalog(skills)
	}

	// 主动唤醒（#28）默认关闭；打开后在同一 sessions.db 建 wake 表，并经
	// cron 调度器 tick（属主锁内）评估到期意图。打开失败降级为关闭。
	var wakeStore *wake.Store
	var wakeLimits wake.Limits
	if cfg.Proactive {
		wakeLimits = wake.LimitsFromEnv()
		ws, werr := wake.Open(dbPath)
		if werr != nil {
			slog.Warn("proactive disabled: open wake store failed", "err", werr)
		} else {
			wakeStore = ws
			defer ws.Close()
		}
	}
	// cron 持久化任务随 workspace；属主锁同 CLI 语义。到点后由 CronRunner
	// 拉起一轮 agent，结果写入对应 chat。notify outbox 不再写 cron 事件。
	cronStore := cron.Open(filepath.Join(filepath.Dir(dbPath), "cron_tasks.json"))
	var cronSched *cron.Scheduler
	var cronRun *runner.CronRunner
	var wakeEval *wake.Evaluator
	var wakeRun *wake.Runner
	if cfg.Cron && cronStore != nil {
		// 调度器以部署唯一租户 + 进程 workspace 看任务（FileTasks/Remove
		// 都按 scope 过滤），与 durable 任务落盘打标一致才能点火/焚毁。
		// 调度器跑在 system scope：枚举全租户任务，点火时按任务自带
		// tenant 路由到对应 chat；fallbackTenant 只用于任务缺 tenant 的遗留数据。
		cronCtx := scope.WithScope(context.Background(), gwScope)
		cronCfg := cron.Config{
			LockPath: filepath.Join(filepath.Dir(dbPath), cron.LockFileName(wd)),
			OnFire: cronFireHandler(func(cron.Event) {
				if cronRun != nil {
					cronRun.Kick()
				}
			}),
		}
		if wakeStore != nil {
			// 主动唤醒评估挂在属主 tick 上（节流在 Evaluator.Tick 内）。
			// 关闭时 OnTick 为 nil，调度器行为与之前逐位一致。
			cronCfg.OnTick = func(now time.Time) {
				if wakeEval != nil {
					wakeEval.Tick(now)
				}
			}
		}
		cronSched = cron.NewScheduler(cronStore, cronCtx, cronCfg)
	}

	// 记忆层：dream 提取可换轻量模型，默认复用主模型。
	var mem *memory.Memory
	if cfg.Memory {
		mdbPath := cfg.MemoryDB
		if mdbPath == "" {
			if mdbPath, err = config.DefaultMemoryDBPath(); err != nil {
				fmt.Fprintln(os.Stderr, "error:", err)
				os.Exit(1)
			}
		}
		_ = os.MkdirAll(filepath.Dir(mdbPath), 0o755)
		var memLLM agent.LLM = model
		if cfg.MemoryModel != "" {
			// dream 复用同一组采样参数：reasoning_split 让思考不进正文，
			// 否则 <think> 会污染 ops 的 JSON 输出契约。
			memLLM = llm.NewClientTuned(cfg.APIKey, cfg.BaseURL, cfg.MemoryModel, opts)
		}
		if mem, err = memory.New(store, memLLM, memory.Config{
			DBPath:  mdbPath,
			Profile: memory.Lookup(cfg.MemoryProfile),
			Dream:   cfg.MemoryDream,
			Soul:    env.Soul, // 加载时校验 SOUL 引用的记忆名在 L0
		}); err != nil {
			slog.Warn("memory disabled", "err", err)
			mem = nil
		} else {
			defer mem.Close()
			if cfg.MemoryDream {
				go mem.DreamTicker(scope.WithScope(context.Background(), gwScope))
			}
		}
	}

	// bot 工具面（issue #14）：只保留只读 memory、cron 三件套与
	// get_current_time；run_command/文件读写/后台任务/compact/子代理/todo
	// 不进 bot，运维能力留给独立的 admin bot。
	// 主动唤醒打开且 cron 调度可用时额外注册 wake_note：默认关闭不注册；
	// RUNE_PROACTIVE=1 但 RUNE_CRON=0 时没有评估器，意图永远不会被评估，
	// 也不注册（与 wakeRun 创建条件一致）。
	botToolSet := botTools(mem, cronStore, skills)
	if wakeStore != nil && cronSched != nil {
		botToolSet = append(botToolSet, wake.NoteTool{S: wakeStore, Limits: wakeLimits})
	}
	registry := tools.NewRegistry(botToolSet...)

	// bot 工具全部在 safe 名单；ask 回调仍由 slot 提供兜底（runner 路由到
	// 客户端），名单外的调用一律弹确认。
	permCfg := permission.Config{}
	for _, s := range registry.Specs() {
		permCfg.SafeTools = append(permCfg.SafeTools, s.Name)
	}
	desk := permission.New(permCfg)
	specsJSON, _ := json.Marshal(registry.Specs())

	// 启动配置一览：本次排查只能靠 kubectl+数据库反推生效配置，启动行
	// 把模型/窗口/思考/记忆/灵魂/工具钉在日志里。不打正文与凭据。
	slog.Info("runebot config",
		"model", cfg.Model,
		"reasoning_effort", cfg.ReasoningEffort,
		"thinking", cfg.ThinkingType,
		"reasoning_split", cfg.ReasoningSplit,
		"context_window", cfg.ContextTokens,
		"window_source", windowSource(),
		"memory_profile", cfg.MemoryProfile,
		"memory_model", envOr("MEMORY_MODEL", cfg.Model),
		"memory_db", envOr("MEMORY_DB", "~/.rune/memory.db"),
		"soul", soulInfo(),
		"skills", len(skills),
		"tools", toolNames(registry),
		"auto_compact", cfg.AutoCompact,
		"proactive", cfg.Proactive,
		"push", cfg.Push,
	)

	// AI 命名（ALF-130）：成功轮次结束后异步生成 ≤12 字标题写回 sessions.title。
	namer := &naming.Namer{Store: store, LLM: model}

	// 记忆注入被预算丢弃的条目名按会话记最近一次渲染，供每轮总账 dropped 字段。
	// 生命周期：只在 Render 成功后 Store（[]string 落库后不再改写，sync.Map 保证
	// 并发读安全）；Version/Render 失败时保留旧 system，旧 dropped 与当前 system
	// 仍一致；条目数按本进程服务的会话数有界，无会话级删除钩子但值很小（名字列表）。
	var memDropped sync.Map // sessionID -> []string

	// 压缩器全进程共享一个实例：compact 是会话无关的（熔断/游标全在
	// session_state，key 按 ctx 里的 session id），槽位间复用安全。
	// 压缩线由 Config 的默认口径给出（1M 窗口的 20% = 200K，提醒线 180K，#17）。
	compCfg := compact.Config{
		Window: cfg.ContextTokens, MaxOutput: cfg.MaxOutputTokens,
		Auto:         cfg.AutoCompact,
		Overhead:     compact.TextTokens(string(specsJSON)),
		HeadMessages: -1,                      // bot 会话首部是旧寒暄，不钉
		Prompt:       compact.CompanionPrompt, // 纠正优先、带标签的陪伴版
		DroppedMemory: func(ctx context.Context) []string {
			sc, err := scope.FromContext(ctx)
			if err != nil || sc.SessionID == "" {
				return nil
			}
			if v, ok := memDropped.Load(sc.SessionID); ok {
				return v.([]string)
			}
			return nil
		},
	}
	if mem != nil {
		// 压缩前 flush 记忆（≤8,000 字）：摘要把中间段折叠前先沉淀持久事实。
		compCfg.FlushMemory = func(ctx context.Context, events []agent.Message) error {
			_, err := mem.Flush(ctx, events)
			return err
		}
	}
	comp, err := compact.New(model, store, compCfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}

	mgr := runner.NewManager(runner.Config{Workspace: wd}, runner.Harness{
		// 空闲压缩：槽位静默 15min 且估算用量过提醒线时后台 Compact。
		// 用户消息到达即取消（runner 管互斥与取消）。
		IdleCompact: func(ctx context.Context, history []agent.Message) []agent.Message {
			est := compact.Estimate(history, compact.TextTokens(string(specsJSON)))
			if est < min(comp.Config().ReminderLine(), comp.Config().CompactLine()) {
				return nil
			}
			next, err := comp.Compact(ctx, history, "idle")
			if err != nil {
				slog.Warn("runner: idle compact failed", "err", err)
			}
			return next
		},
		New: func(slotCtx context.Context, emit func(runner.Event),
			ask func(agent.ToolCall, string, int, int) <-chan bool) (runner.TurnRunner, error) {
			a := agent.New(model, registry, maxToolSteps)
			a.Rec, a.Requests = store, store
			a.Compactor = comp
			// 请求级运行时上下文：当前时间 + 距上一条消息的间隔；
			// 只进发送形态，不落库、不进返回的 history。
			a.Decorate = runtimeDecorate

			// 权限：本槽位的 ask 走 runner 路由（客户端弹确认）。
			a.Hooks.OnPreToolUse(permission.NewHook(desk, ask).Check)
			brk := breaker.New(0, 0)
			a.Hooks.OnPreToolUse(brk.Check)
			a.Hooks.OnPostToolUse(brk.Observe)
			a.Hooks.OnPreChat(brk.Nag)
			a.Hooks.OnPreChat(comp.ReminderHook())
			// cron 由 CronRunner 在空闲 chat 上单独开一轮，不在用户轮里 Drain，
			// 避免把定时 prompt 混进用户正在进行的对话。
			ah := &runner.AgentHarness{Agent: a, Store: store}
			tr, err := ah.New(slotCtx, emit, ask)
			if err != nil {
				return nil, err
			}
			// 常驻 system：bot 模式走 BuildBot——人设顶到 system 顶层，不背
			// coding-agent 的 Identity 段；工具/记忆说明首启时冻结进 env。
			if env.Tools == nil {
				env.Tools = registry.Specs()
			}
			if env.MemoryGuide == "" && mem != nil {
				env.MemoryGuide = mem.ChatGuide()
			}
			// 主动轮 system 的记忆说明用只读口径（配合 proactiveEnv 收窄的
			// 工具清单）：主动轮 schema 层只放开 read/list/about/history。
			proactiveGuide := ""
			if mem != nil {
				proactiveGuide = mem.ReadOnlyGuide()
			}
			// 记忆常驻：每轮比对 memory_log 版本，变了才用 Render 的新块
			// 重建 system——dream 写完规则下一轮生效，位置固定在最前。
			// 分层路由（L0 必达 / L1 pinned / L2 索引）在 memory.renderInject，
			// 超预算条目记 dropped 并告警，不再 break 静默丢。
			// env 跨槽位共享且 MemoryBody 因 subject 而异：重建走本地副本，
			// 避免本槽记忆泄漏到别的 chat 的 system。
			var mu sync.Mutex
			sysVer := int64(-1)
			var sys, sysProactive agent.Message
			rebuild := func(ctx context.Context, proactive bool) agent.Message {
				mu.Lock()
				defer mu.Unlock()
				pick := func() agent.Message {
					if proactive {
						return sysProactive
					}
					return sys
				}
				first := sys.Role == ""
				if first {
					sys = agent.Message{Role: agent.RoleSystem, Content: prompt.BuildBot(env)}
					sysProactive = agent.Message{Role: agent.RoleSystem,
						Content: prompt.BuildBot(proactiveEnv(env, proactiveGuide))}
				}
				if mem == nil {
					return pick()
				}
				v, err := mem.Version(ctx)
				if err != nil || v == sysVer {
					return pick()
				}
				// RenderForSystem：块真进 system 才记使用信号（Render 是只读预览）。
				r, err := mem.RenderForSystem(ctx)
				if err != nil {
					slog.Warn("memory render failed", "err", err)
					return pick()
				}
				slotEnv := env
				slotEnv.MemoryBody = r.Text
				reason := "version-change"
				if first {
					reason = "first"
				}
				sc, _ := scope.FromContext(ctx)
				if sc.SessionID != "" {
					memDropped.Store(sc.SessionID, r.Dropped)
				}
				slog.Info("memory: injected", "session", sc.SessionID,
					"space", sc.TenantID+"/"+sc.SubjectID,
					"l0_bytes", r.L0Bytes, "pinned_bytes", r.PinnedBytes,
					"index_bytes", r.IndexBytes, "body_bytes", r.BodyBytes,
					"dropped", len(r.Dropped), "missing_l0", len(r.MissingL0),
					"version", r.Version, "reason", reason)
				sysVer = v
				sys = agent.Message{Role: agent.RoleSystem, Content: prompt.BuildBot(slotEnv)}
				sysProactive = agent.Message{Role: agent.RoleSystem,
					Content: prompt.BuildBot(proactiveEnv(slotEnv, proactiveGuide))}
				warnPostBudget(comp.Config(), sys.Content)
				return pick()
			}
			return runner.TurnRunner(func(turnCtx context.Context, history []agent.Message) ([]agent.Message, error) {
				// slot 会把上一轮返回的历史原样回传：剥掉旧的 sys 再挂，保证恰好一份。
				if len(history) > 0 && history[0].Role == agent.RoleSystem {
					history = history[1:]
				}
				// 用户消息过 UserPromptSubmit 钩子链（对齐 TUI model.go:524）：
				// cron/bg 注入行是 KindInject，不会重复触发。
				if n := len(history); n > 0 && history[n-1].Role == agent.RoleUser && history[n-1].Kind == agent.KindMessage {
					replace, blocked := a.Hooks.TriggerUserPromptSubmit(turnCtx, history[n-1].Content)
					if blocked != "" {
						return nil, fmt.Errorf("prompt blocked: %s", blocked)
					}
					if replace != "" {
						history[n-1].Content = replace
					}
				}
				return tr(turnCtx, append([]agent.Message{rebuild(turnCtx, agent.IsProactiveTurn(turnCtx))}, history...))
			}), nil
		},
	}, store, store)

	// 主动唤醒投递侧：评估器只认领并排进调度器 pending 队列；投递侧在
	// WakeHandler 里复查硬过滤 → gate → GO 才 Submit(Hidden:true)。
	if wakeStore != nil && cronSched != nil {
		var memSrc wake.MemorySource
		if mem != nil {
			memSrc = mem
		}
		wakeRun = wake.NewRunner(wakeStore, mgr, store, memSrc, model, wakeLimits, wake.RunnerConfig{
			Channel: "bear", Workspace: wd,
		})
		wakeEval = wake.NewEvaluator(wakeStore, wakeLimits, "bear",
			func(tenant, chatID string) bool { return mgr.ActiveChat(tenant, "bear", chatID) },
			func(id string) { cronSched.Enqueue(cron.Event{WakeID: id}) })
	} else if cfg.Proactive && wakeStore != nil {
		slog.Warn("proactive disabled: cron scheduler is off (RUNE_CRON=0)")
	}

	if cronSched != nil {
		cronRunCfg := runner.CronRunnerConfig{
			Channel:        "bear",
			FallbackTenant: fallbackTenant,
			ListChats: func(tenant string) []runner.ChatKey {
				rows, err := store.ListByTenant(context.Background(), tenant, "bear")
				if err != nil {
					slog.Warn("cron: list chats failed", "tenant", tenant, "err", err)
					return nil
				}
				out := make([]runner.ChatKey, 0, len(rows))
				for _, row := range rows {
					cid, _ := row["chat_id"].(string)
					sub, _ := row["subject_id"].(string)
					if cid == "" {
						continue
					}
					out = append(out, runner.ChatKey{
						TenantID: tenant, Channel: "bear", ChatID: cid, SubjectID: sub,
					})
				}
				return out
			},
		}
		if wakeRun != nil {
			cronRunCfg.WakeHandler = wakeRun.Handle
			// 绑定到 session id：退避记账要对比"最后一次主动触达之后用户是否
			// 真的说过话"，LastRealUserMessage 按会话查询。
			sessionFor := func(key runner.ChatKey) string {
				sctx := scope.WithScope(context.Background(), scope.Scope{
					TenantID: key.TenantID, Workspace: wd,
				})
				if s, err := store.GetBinding(sctx, key.TenantID, key.Channel, key.ChatID); err == nil {
					return s
				}
				return ""
			}
			// 模型自建的 cron（origin=self）计入主动配额：成功送达后记一条
			// sent 到 wake_log 并推进未回复退避（与 wake 发送同一套记账），
			// 后续 wake intent 的每日上限/最小间隔会把它算进去。
			// 用户明确要求的提醒（默认 origin）不记。
			cronRunCfg.OnDelivered = func(key runner.ChatKey, ev cron.Event) {
				if _, err := wake.RecordCronDelivery(context.Background(), wakeStore,
					key.TenantID, key.ChatID, sessionFor(key), ev.Task.ID, ev.Task.Origin, time.Time{}); err != nil {
					slog.Warn("wake: log self cron send failed", "task", ev.Task.ID, "err", err)
				}
			}
			// 模型自建 cron 投递失败/空输出：失败说明是可见主动触达，推进
			// 未回复退避并记录为一次主动触达（用户明确要求的提醒不占额度也
			// 不推进）。
			cronRunCfg.OnDeliveryFailed = func(key runner.ChatKey, ev cron.Event) {
				if _, err := wake.RecordCronFailure(context.Background(), wakeStore,
					key.TenantID, key.ChatID, sessionFor(key), ev.Task.ID, ev.Task.Origin, time.Time{}); err != nil {
					slog.Warn("wake: record self cron failure failed", "task", ev.Task.ID, "err", err)
				}
			}
		}
		cronRun = runner.NewCronRunner(mgr, cronSched, store, cronRunCfg)
		go cronRun.Run(context.Background())
		go cronSched.Run(context.Background())
	}

	// 空闲压缩巡视：槽位静默满 15min 且用量过提醒线时后台 Compact（plan §1.5）。
	go mgr.WatchIdle(context.Background())

	// 命名触发链：turn_end(completed) → slot 异步回调 → namer 一次性 completion。
	mgr.OnTurnComplete = func(key runner.ChatKey, sid string) {
		namer.NameChat(key.TenantID, key.Channel, key.ChatID, sid)
	}

	// 系统推送（#44）：仅 cron/主动唤醒轮的回复触发（slot 侧保证）；RUNE_PUSH
	// 默认关，Sender 内部再卡一道开关，token 为空不发，失败只 slog。
	pushSender := push.New(push.Config{Enabled: cfg.Push, Store: store})
	mgr.OnPushReply = func(key runner.ChatKey, content string) {
		pushSender.Notify(context.Background(), key.TenantID, key.ChatID, content)
	}

	srv := gateway.NewServer(mgr, auth, store, "bear")
	srv.Mem = mem // nil 时 /v1/memory* 自然 503
	srv.Namer = namer
	srv.Purger = store
	srv.Notifier = store
	srv.Push = store
	if cronStore != nil {
		// 按请求租户过滤的任务清单；workspace 口径与调度器点火一致。
		srv.Schedules = func(tenant string) []cron.Task {
			ctx := scope.WithScope(context.Background(), scope.Scope{TenantID: tenant, Workspace: wd})
			return cronStore.List(ctx)
		}
	}
	httpSrv := &http.Server{Addr: *listen, Handler: srv}

	go func() {
		slog.Info("runebot listening", "addr", *listen, "model", cfg.Model)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("listen", "err", err)
			os.Exit(1)
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	<-sig
	slog.Info("shutting down")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpSrv.Shutdown(ctx)
	if mem != nil && cfg.MemoryDream {
		mem.DreamOnExit(scope.WithScope(context.Background(), gwScope))
	}
}

// proactiveEnv 返回主动唤醒轮使用的 system 环境：工具清单只列主动轮白名单
// （get_current_time + 只读 memory；memory 的 schema 描述同样裁成只读 op），
// 记忆说明换成只读口径。主动轮 tool schema 在 agent 层已收窄，system 文案
// 必须与之一致，不能把 cron/写记忆等不可用工具列给模型。
func proactiveEnv(env prompt.Env, readOnlyGuide string) prompt.Env {
	out := env
	out.Tools = agent.ProactiveSpecs(env.Tools)
	// 主动轮没有 skill 工具（不在 ProactiveSpecs 白名单）：清空技能段，
	// 不提示模型去调不可用的工具。
	out.Skills = ""
	if readOnlyGuide != "" {
		out.MemoryGuide = readOnlyGuide
	}
	return out
}

// botTools 是 bot 暴露给模型的完整工具面：get_current_time、cron 三件套
// （store 非 nil 时）、memory（ChatTool：只读 op + propose + forget）与
// skill（技能目录非空时，加载技能正文）。CLI/TUI 的工具面不在此列。
func botTools(mem *memory.Memory, cronStore *cron.Store, skills []skill.Meta) []tools.Tool {
	out := []tools.Tool{tools.CurrentTime{}}
	if cronStore != nil {
		out = append(out,
			cron.CreateTool{S: cronStore}, cron.ListTool{S: cronStore}, cron.DeleteTool{S: cronStore})
	}
	if t := memoryTool(mem); t != nil {
		out = append(out, t)
	}
	if len(skills) > 0 {
		out = append(out, skill.Tool{Skills: skills})
	}
	return out
}

// skillsDir 解析技能目录：RUNE_SKILLS 优先；未设则 RUNE_SOUL 同级的
// skills/（生产 /data/SOUL.md → /data/skills）；再退 $HOME/skills。
func skillsDir() string {
	if d := os.Getenv("RUNE_SKILLS"); d != "" {
		return d
	}
	if soul := os.Getenv("RUNE_SOUL"); soul != "" {
		return filepath.Join(filepath.Dir(soul), "skills")
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, "skills")
	}
	return ""
}

// memoryTool 返回 bot 注册的记忆工具（ChatTool）：read/list/about/history +
// propose（服务端当场裁决，不直写库）+ forget（仅用户明确「忘掉 X」时软失效）；
// save/revert 不暴露给聊天模型。
func memoryTool(mem *memory.Memory) tools.Tool {
	if mem == nil {
		return nil
	}
	return mem.ChatTool()
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// warnPostBudget 在 system 重建时检查压缩余量：最坏压缩后体积（system +
// 摘要上限 + 尾部预算 + 工具清单）超过压缩线 80% 就写 warn。system 随记忆
// 增长，涨到让压缩无效时会熔断、继而被阻断线拒发——要在那之前看到日志。
func warnPostBudget(cfg compact.Config, system string) {
	st := compact.TextTokens(system)
	if r := cfg.PostBudgetRatio(st); r > compact.WarnRatio {
		slog.Warn("compact: post-compaction headroom low",
			"system_tokens", st, "worst_post_tokens", cfg.WorstPostTokens(st),
			"compact_line", cfg.CompactLine(), "ratio", fmt.Sprintf("%.2f", r))
	}
}

// cronFireHandler 是调度器 OnFire：只唤醒投递，不写 notify outbox。
func cronFireHandler(dispatch func(cron.Event)) func(cron.Event) {
	return func(ev cron.Event) {
		if dispatch != nil {
			dispatch(ev)
		}
	}
}

// runtimeNow 是 runtimeDecorate 的时钟；测试替换为固定时刻。
var runtimeNow = time.Now

// runtimeDecorate 是请求级运行时装饰，只改发送副本（history 与落库行不变，
// 见 agent.Agent.Decorate）：
//   - 历史渲染：每条 user 消息（摘要行除外）头部加 [MM-DD HH:MM]，跨天首条
//     前插 ——— MM-DD ——— 分隔线，模型能读出绝对日期；
//   - 独立 runtime 块：当前时间（用户时区）+ 距上一条真实用户消息的间隔，
//     作为单独一条消息插在最后一条非摘要 user 消息之前。用户轮、cron/通知
//     inject 轮、工具续步每轮请求都带，不再挂到上一条旧用户消息上。
func runtimeDecorate(_ context.Context, view []agent.Message) []agent.Message {
	if len(view) == 0 {
		return view
	}
	now := runtimeNow()
	loc := config.Location()
	out := slices.Clone(view)

	prevDay := ""
	for i := range out {
		m := &out[i]
		if m.Role != agent.RoleUser || m.Kind == agent.KindSummary || m.CreatedAt <= 0 {
			continue
		}
		t := time.UnixMilli(m.CreatedAt).In(loc)
		day := t.Format("01-02")
		var b strings.Builder
		if prevDay != "" && day != prevDay {
			fmt.Fprintf(&b, "——— %s ———\n", day)
		}
		fmt.Fprintf(&b, "[%s] ", t.Format("01-02 15:04"))
		m.Content = b.String() + m.Content
		prevDay = day
	}

	var b strings.Builder
	cur := now.In(loc)
	fmt.Fprintf(&b, "<runtime-context>当前时间 %s %s（%s）",
		cur.Format("2006-01-02 15:04"), weekdayCN[cur.Weekday()], config.Timezone())
	if gap := prevUserGap(view, now); gap > 0 {
		fmt.Fprintf(&b, "；距上一条消息 %s", formatGap(gap))
	}
	b.WriteString("</runtime-context>")
	block := agent.Message{Role: agent.RoleUser, Kind: agent.KindInject, Content: b.String()}

	// 插在最后一条非摘要 user 消息之前：块独立存在，同时保住"最后一条
	// user 消息是本轮输入"的协议语义（附件只随本轮输入发送，见 llm.toParams）。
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

// prevUserGap 返回本轮触发前的最近一条真实用户消息距现在的时长；无时间
// 信息时为 0。本轮触发是最后一条非摘要 user 消息（用户轮为当前输入，
// cron/通知轮为 inject）；从它往前找真实用户消息——cron 轮仍能报出"距上一条
// 消息 18 小时"，时间块本身不落到那条旧消息上。
func prevUserGap(view []agent.Message, now time.Time) time.Duration {
	trigger := -1
	for i := len(view) - 1; i >= 0; i-- {
		if view[i].Role == agent.RoleUser && view[i].Kind != agent.KindSummary {
			trigger = i
			break
		}
	}
	for i := trigger - 1; i >= 0; i-- {
		m := view[i]
		if m.Role == agent.RoleUser && m.Kind == agent.KindMessage && m.CreatedAt > 0 {
			if gap := now.Sub(time.UnixMilli(m.CreatedAt)); gap > 0 {
				return gap
			}
			return 0
		}
	}
	return 0
}

var weekdayCN = [...]string{"周日", "周一", "周二", "周三", "周四", "周五", "周六"}

// formatGap 把间隔压成口语量级："3 分钟" / "5 小时" / "3 天"。
// 天数四舍五入：47 小时说"2 天"，不说"1 天"（模型会把 1 天转述成"昨天"）。
func formatGap(d time.Duration) string {
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%d 分钟", max(1, int(d.Minutes())))
	case d < 24*time.Hour:
		return fmt.Sprintf("%d 小时", int(d.Hours()))
	default:
		return fmt.Sprintf("%d 天", int(math.Round(d.Hours()/24)))
	}
}

// windowSource 报告上下文窗口的取值来源，便于排查窗口错配。
func windowSource() string {
	if os.Getenv("RUNE_CONTEXT_TOKENS") != "" {
		return "env"
	}
	return "model-table-or-default"
}

// soulInfo 返回灵魂文件的路径+字节数+mtime；未配置时返回 "none"。
func soulInfo() string {
	p := os.Getenv("RUNE_SOUL")
	if p == "" {
		return "none"
	}
	if st, err := os.Stat(p); err == nil {
		return fmt.Sprintf("%s (%dB, mtime %s)", p, st.Size(),
			st.ModTime().Format("2006-01-02"))
	}
	return p + " (missing)"
}

// toolNames 返回注册表里的工具名清单（启动配置日志用）。
func toolNames(reg *tools.Registry) string {
	specs := reg.Specs()
	names := make([]string, len(specs))
	for i, s := range specs {
		names[i] = s.Name
	}
	return strings.Join(names, ",")
}
