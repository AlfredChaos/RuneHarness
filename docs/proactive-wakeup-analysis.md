# 主动唤醒能力评估：给大大熊加"主动找用户聊天"

- 文档日期：2027-01-01
- 议题：GitHub issue #10（评估项，只做调研与设计，不改产品代码）
- 代码基线：`main` e31f51e（本 worktree 分支 `rh-10-proactive-wakeup`，未改任何 `.go`）
- 目标读者：维护 runebot / 大大熊的开发者与产品 owner
- 相关文档：
  - `docs/runeharness-memory-plan.html`、`docs/runeharness-memory-tradeoffs.html`（记忆存储、注入、dream）
  - `docs/runeharness-bot-style-plan.md`（runebot 记忆常驻、运行时上下文、dream 防覆盖）
  - `docs/runeharness-bot-layer.html`、`docs/runeharness-gateway-plan.html`（runebot / gateway / runner 装配）
  - `docs/narrative-degradation-2026-12-30.md`（76K 上下文平台期的实测来源）
  - `docs/memory-research.md`（记忆业界盘点与 ADR-2026-001）
  - 上下文管理提案 v2：`/Users/alfredchaos/Desktop/memory-context-proposal-v2.html`（2026-12-31 快照；issue 里写的 `docs/context-management-redesign` 在当前仓库不存在，见 §6.1）

---

## 0. 结论先行

1. **能做，但不能只加一个"定时器"。** 现有链路已经能把"没有用户消息的一轮"变成聊天里的一条 assistant 消息：`cron.Scheduler` 到点 → `CronRunner.Handle` → `Manager.Submit(TurnInput{Prompt, Hidden:true})` → 模型回复落库并出现在 APP 历史（`internal/runner/cron.go`、`internal/runner/slot.go:191-215`、`internal/gateway/handlers.go:visibleHistory`）。主动唤醒真正缺的是**何时触发、值不值得说、怎么防打扰、说错怎么办**，不是投递通道。
2. **复用现有 cron 调度器，不新建调度器。** 复用点：1 秒 tick、workspace 属主锁（防多进程双火）、`pending`/`Drain`/`Requeue` 队列、durable 任务文件 + flock、时区求值（内嵌 tzdata）、一次性任务即焚与漏跑清扫。需要新增的只是"触发评估层 + 硬过滤 + 便宜 gate + 记录"（见 §3）。
3. **不能沿用 CronRunner 的失败/空输出文案。** `CronRunner.Handle` 在空输出或失败时会写"刚才的定时任务没有顺利完成/没有产出内容"（`internal/runner/cron.go:cronFailNotice/cronEmptyNotice`）。主动唤醒必须静默失败/静默跳过，否则会暴露机器身份并制造打扰。
4. **触发源分三档落地。** P1 先做"对话里的明确意图/约定"（结构化 wake intent，而不是静态 cron prompt）；P2 再做"用户 inactivity"和"消息里的未来事件"；"记忆里的兴趣/约定"只用系统常驻规则（L0/L1）约束语气与边界，**不解析自由文本记忆来排时间表**。
5. **推荐两段式：便宜 gate 判"说不说"，GO 后才跑完整轮。** 硬过滤（静音、安静时段、每日上限、冷却、未回复退避、预算、忙闲）先由代码判定且不花 token；通过后才调一个小 context 的 gate LLM（输出 GO/SKIP + 理由 + 角度）；GO 才跑完整 agent 轮。**不做**"每 N 分钟让模型自问要不要说话"的全价轮询（成本高、倾向硬找话题、还会污染历史）。
6. **成本口径要先说清。** issue 里的"每轮 76K，提案后 17K"：76K 有仓库实测支撑（`docs/narrative-degradation-2026-12-30.md`：turn 15 后停在 73.1K–75.9K `prompt_tokens`，样本 1 会话 39 turn 的退化会话）；**17K 在提案 v2 原文里找不到直接出处**（提案给的是 system ≈9.4K token、压缩后视图最坏 ≈57K），需要 owner 确认口径 `[待核对]`。按 issue 口径估算：2 次主动/天，现状约 152K token/天；提案后完整轮约 34K/天 + gate 约 12–30K/天。gate 的有效性决定总成本。
7. **有四个前置缺口必须先补，否则主动轮会踩现有事故：** ① 时间锚错（容器 UTC、`runtime-context` 挂在旧用户消息上，cron/inject 轮错位）；② cron 路径 scope 可能回落到 `subject/local-user`（读错记忆空间）；③ bot 工具面过宽且 companion 没有 memory 读取工具（`WriteTool=false` → `Tool()` 返回 nil）；④ 没有按 chat 持久化的静音/安静时段/频控设置。这四项正好是上下文提案 v2 的 P0 范围。
8. **默认不开，过 eval 再开。** 先用行为 eval（behave/quality + 新增主动场景：不该开口时保持沉默、不编造证据、边界规则被遵守）和频控/成本日志证明安全，再逐步放宽每日上限。

---

## 1. 背景与现状

### 1.1 现在熊什么时候会说话

| 路径 | 触发 | 是否出现在 APP 聊天 | 代码事实 |
|---|---|---|---|
| 用户消息 | WS/HTTP 请求 | 是 | `gateway/ws.go` → `runner.Manager.Submit` → slot 跑一轮 |
| cron 定时 | `cron.Scheduler` 到点 | 是（assistant 消息可见，注入 prompt 被隐藏） | `runner.CronRunner.Handle` → `Submit(TurnInput{Prompt, Hidden:true})`；`slot.go:191-215` 把 prompt 记为 `KindInject`；`visibleHistory` 过滤 `KindInject` |
| bg 任务完成/停滞 | `bgtask.Manager` 事件 | 以 `<task_notification>` 注入下一轮或在空闲时续跑；不是主动搭话路径 | `internal/bgtask`；TUI `BgTaskMsg`、`AgentHarness` drain |
| dream 整理 | 12 分钟心跳 + 门 | 否（只改记忆库，不写聊天） | `internal/memory/dream.go:DreamTicker` |
| 空闲压缩 | 槽位静默 ≥15min | 否 | `internal/runner/runner.go:WatchIdle` |
| 用户 inactivity | 无 | 无 | — |
| 记忆里的约定/兴趣 | 无 | 无 | 记忆只是 system 文本 |

结论：issue 里"熊只在用户消息或 cron 到点时说话"成立。cron 已经完成了"无用户轮次开口"的最后一公里，但 cron 的 prompt 是一段静态文本，不携带"为什么现在找她、带什么证据、能不能跳过"。

### 1.2 与主动唤醒直接相关的代码事实

| 事实 | 位置 | 对主动唤醒的含义 |
|---|---|---|
| cron 表达式五段式，支持时区，1s tick，属主锁防双火 | `internal/cron/expr.go`、`scheduler.go` | 时间触发的基础设施齐全；不需要新调度器 |
| durable 任务落 `cron_tasks.json`，flock 串行读写，一次性任务触发即焚 | `internal/cron/store.go`、`scheduler.go:check` | "到点/过期"语义可复用；多进程安全已有 |
| 停机期间错过的一次性任务汇总为 `missed` 事件，要求模型"先问用户再执行" | `scheduler.go:sweepMissed`、`missedNotice` | 主动唤醒应更严格：过期即弃，不补发、不问用户 |
| `CronRunner` 等到 chat 空闲（最长 10 分钟）再提交一轮；失败/空输出写说明 | `internal/runner/cron.go` | 主动轮不能等 10 分钟（人可能已经回来了）；空输出/失败必须静默 |
| cron/注入轮的时间装饰错位 | `cmd/runebot/main.go:runtimeDecorate` 只找 `RoleUser && KindMessage` | 主动轮会拿到错误时间锚；必须先修（提案 v2 §2.12） |
| 容器内 `get_current_time` 默认 `time.Local`（UTC） | `internal/tools/time.go:Run` | 与 `runtime-context` 的 Asia/Shanghai 矛盾；主动轮判断"现在几点"会错 |
| cron 目标 chat 的 `SubjectID` 来自 `ListChats`（`chat_bindings.subject_id`） | `runner/cron.go:resolve`；`memory/store.go:spaceKey` | 生产快照里该列为空会回落到 `subject/local-user`，主动轮读错/记错空间（隐私与内容风险） |
| companion 画像 `WriteTool=false`，`mem.Tool()` 返回 nil | `internal/memory/profile.go`、`memory.go:Tool` | 线上 bot 没有 memory 工具；模型只能看 system 常驻块，缺细节无处读 |
| runbot 注册的工具包含 `run_command`、`read_file`、`list_dir`、`bgtask`、`compact`、`todo`、`cron_*`、`get_current_time`（按配置还含 `subagent`） | `cmd/runebot/main.go` | 主动轮必须用更窄的工具面，不能继承这套 |
| 现有记忆常驻注入：索引 ≤8KB + AlwaysInject 正文（`updated_at` 倒序、遇预算 break） | `internal/memory/inject.go:renderInject` | 生产快照中多条文被挤出（`story-rules` 等），规则必达问题未修 |
| 记忆 schema 有 `entities` / `related`，无 `valid_from` / `invalidated_at` / 结构化到期字段 | `internal/memory/store.go:Row` | 无法从记忆里机器读取"约定时间"；提案 v2 §2.7 才加时间戳 |
| dream 自动门：companion `MinRows=4`、冷却 120min；空闲 15min 降冷却到 30min；12min 心跳；预判门只采样每会话前 3 条 user | `internal/memory/profile.go`、`dream.go` | dream 不是实时调度器；"今晚加班"这类事件提取会晚，还可能被预判门漏掉 |
| 会话 `UpdatedAt` 在每次 `Append` 刷新（含 assistant / 注入 / 控制行） | `internal/session/session.go` | 不能用 `sessions.updated_at` 当"用户最后说话时间"；必须按真实用户消息行算 |
| 空闲压缩的 `slot.lastActive` 只在内存（轮次结束时刻），重启丢失 | `internal/runner/slot.go`、`runner.go:WatchIdle` | 可作"槽位忙闲"信号，不能作持久化 inactivity 计时 |
| 每条 assistant 消息在 `agent.Run` 期间就落库；`visibleHistory` 只过滤控制行与 `KindInject` | `internal/agent/agent.go`、`gateway/handlers.go` | 一旦跑了完整轮，模型的输出就会成为可见消息；"让模型先想再说"不能靠一轮里输出"不说"来撤回 |
| `turn_end` 已带 `PromptTokens` 与 `SystemBytes` | `internal/runner/slot.go:finishTurn` | 做每日 token 预算与成本审计的数据源已有 |

### 1.3 为什么现在直接加主动触发不安全

1. **时间错**：容器 UTC，`get_current_time` 默认 UTC；`runtime-context` 只挂在最后一条真实用户消息上。cron/主动轮会拿到旧时间，可能凌晨一点"早上好"。
2. **空间错**：`chat_bindings.subject_id` 为空时 `spaceKey` 回落 `subject/local-user`。主动轮若走同一条 resolve 路径，会读到 10 月的旧画像或写错空间。
3. **工具太宽**：主动轮若继承 bot 全量工具，可能调用 `run_command` / `cron_create` / `bgtask`；陪伴角色不需要，且误调用要用户确认或直接产生副作用。
4. **没有控制面**：没有静音、安静时段、每日上限、退避的持久化存储与执行位置。
5. **失败会露馅**：CronRunner 的空输出/失败通知会以熊的口吻写出"刚才的定时任务没有顺利完成"。
6. **成本底数未收敛**：当前退化会话每轮 73–76K token，主动多跑几轮直接放大账单；需要提案 v2 的源头截断/卸载先到位，或至少加预算护栏。

---

## 2. 触发源评估

### 2.1 时间 / 日历（生日、上下班时间、约定时间）

| 项 | 现状 | 缺口 | 结论 |
|---|---|---|---|
| 定时到点 | cron 五段式 + IANA 时区 + 一次性/周期；工具 `cron_create` | `Task.Prompt` 静态；没有"这是主动搭话还是用户提醒"的区分 | **复用**：P1 的"约定时间"用一次性 wake intent 承载（可复用 cron 求值） |
| 用户指定的提醒 | `cron_create`（用户说"明早 8 点叫我"） | 现有语义保留 | 继续用 cron；不占主动频控额度（用户明确要求） |
| 日历集成 | 无（Google/Apple/飞书均未接入） | 无 OAuth、无事件同步 | **不做**（P3 再评估）；P1 只靠对话里显式说出的时间 |
| 生日/纪念日 | 只存在于记忆正文散文里（如 persona/bond 条目带日期） | 无结构化日期字段；自由文本解析不可靠 | **P2**：只对用户明确要求记下的"带日期约定"建结构化 cue 条目；解析失败宁可漏，不猜 |
| 模型自选时刻 | 无 | 需要 `not_before` / `expires_at` 语义 | P1：意图带时间窗；过期即弃 |

关键结论：**"时间"本身不是问题，"时间锚"才是问题**。先修 `get_current_time` 时区与 `runtimeDecorate` 覆盖 cron/inject/主动轮（提案 v2 §2.12），否则安静时段与时段判断都会错。

### 2.2 用户 inactivity（多久没聊、上次聊到哪）

- **可用数据**：会话库有全部消息行（`role`、`kind`、`created_at`）；会话 `UpdatedAt` 不可用（任何 `Append` 都刷新，包括 cron、主动轮、压缩控制行），必须查**最后一条 `role=user && kind=''`** 的消息时间。proactive 轮自身不能重置用户静默时钟（否则会自我续命）。
- **现有可借**：`runner.Manager.WatchIdle` 每分钟扫槽位、静默 15 分钟触发空闲压缩；但它只覆盖进程内已有槽位、重启丢失，且 `lastActive` 是轮次结束时刻。它可作"聊天是否活跃"的辅助信号，不能做持久 inactivity 调度。
- **候选规则（P2）**：真实用户消息静默 ≥ 阈值（建议 24h），且该会话有过 ≥ N 条真实用户消息、最后一条不是"别再找我/晚安"类明确收尾、当前不在安静时段、未触发退避。阈值和是否开启由用户设置控制。
- **风险**：她刚说完"我去忙"就触发；或把"用户没回复主动消息"误判成"用户没聊"。对策：只按真实用户消息计；上次主动消息未回复时进退避，不再叠加。
- **阶段**：P2（P1 先用显式约定/意图验证质量与频控）。

### 2.3 对话中的承诺（「我晚点问你」「记得告诉我结果」）

- **现状**：模型可调 `cron_create` 建一次性/周期任务；`Task.ChatID` 从 ctx scope 取（`cron/store.go:Add`），durable 落盘，触发后由 CronRunner 跑隐藏 prompt 的一轮。session-only 任务重启即丢；durable 任务上限 `MaxJobs=50`（与用户任务共享）。
- **现有问题**：
  1. 提示词是创建时写死的静态文本，到点后没有"当前上下文/上次聊到哪/她有没有回"的动态信息；
  2. 模型不一定记得调用；调用后用户只看到一句 ack，无法区分"我想晚点聊"和"用户要我提醒"；
  3. 失败/空输出会写 Cron 说明；
  4. 与用户显式提醒混在同一任务表，频控难区分。
- **建议（P1）**：新增结构化 **wake intent**（不是直接发消息）：`{id, tenant, chat_id, subject_id, reason, source_msg_id, created_at, not_before, expires_at, status, attempts}`；模型在用户轮通过一个受控工具（如 `wake_note`）写入，或用户明确要提醒时继续用 `cron_create`。到点只触发候选，是否真开口仍由 gate 决定。这样保留"熊自己判断"，同时可控可审计。
- **阶段**：P1。

### 2.4 记忆里的兴趣 / 约定（story-rules、life-habits、bond-*）

- **现状**：生产快照中这些是记忆条目（如 `story-rules`、`life-habits`、`bond-midday-auto-greeting`、`bond-bazi-alfred`、`address-mama-only-ray`）；仓库 companion 辞典只有 `persona` / `bond` / `expression` / `boundary` 四类，全部 `AlwaysInject=true`（`internal/memory/profile.go`）。`memories` 有 `entities` / `related`，没有生效期/到期字段。
- **能做与不能做**：
  - **能做**：把这些条目当**语气、边界、画像**上下文。例如 `boundary-*` 说"不主动提某话题"、`expression` 说"不要连续追问"、`story-stop-boundary` 说"讲故事要她开口"——这些必须进主动轮 system 且不可被预算挤掉（提案 v2 的 L0/L1 必达）。
  - **不能做**：从自由文本里解析"什么时候该聊"（如从 `life-habits` 里猜作息、从 `bond-*` 里猜纪念日）。文本会随时间/校准变化，解析不可验证，误触发就是编造。
  - **结构性约定**：若用户明确要求"每天 12 点发一条"这类约定，应作为**设置/意图**（结构化字段）保存，记忆条目只记事实与由来；否则 dream 的 supersede/tidy 会把"日程"当散文改写，调度跟着漂。
- **缺口**：① companion `WriteTool=false`，bot 没有只读 memory 工具——“看索引再读正文”的按需路径现在不可用；② 索引/正文排序 + 预算 break 会挤掉规则（提案 v2 §2.1/§2.10）；③ 没有 staleness / `valid_from` / `invalidated_at`（提案 v2 §2.2/§2.7）。
- **阶段**：**依赖提案 v2 的 P0/P1**；不作为 P1 的独立触发源，只作为上下文与边界。

### 2.5 消息里提到的事件（「今晚加班」→ 晚上问候）

- **现状**：没有实时事件抽取。dream 是异步整理：12 分钟心跳，companion 自动门要冷却 120 分钟 / 欠账 ≥4 行 / 空闲 15 分钟快车道；预判门只采样每会话前 3 条 user 消息（提案 v2 §2.9 指出会漏尾部纠正）；dream 只写记忆，不触发调度。
- **可行路径**：
  1. **P1 在用户轮里显式建意图**：模型听到时间/事件时调用 `wake_note`（带来源消息 id 与时间窗）。延迟低、可解释、可被用户看到（ack），但依赖模型记得调用；提示词写入 SOUL/工具说明。
  2. **P2 dream 抽取未来事件**：在 dream 输出契约中加可选 `future_event`/`cue` op（带绝对日期与证据行号），落结构化表而非普通记忆正文；由于 dream 有 12–120 分钟延迟，只用于不敏感的长时事件（生日、纪念日、下周的事）。
  3. **不采用**：把"今晚加班"直接让 cron 解析自然语言（不稳定、易编造）。
- **阶段**：P1 路径 1；P2 路径 2。

### 2.6 触发源汇总

| 触发源 | 数据在哪 | 现有可复用 | P1/P2 | 风险点 |
|---|---|---|---|---|
| 明确约定时间（"晚点问你"） | 新 wake intent（对话工具写入） | cron 求值/时区/一次性/属主锁/投递 | **P1** | 模型不调用、时间改写错 |
| 用户指定提醒（"8 点叫我"） | 现有 `cron_tasks.json` | 全部复用 | 不改 | 与主动额度区分 |
| 用户 inactivity | 会话库最后一条真实 user 行 | 会话查询；`WatchIdle` 仅参考 | **P2** | `UpdatedAt` 陷阱、自我续命 |
| 消息里的未来事件 | 用户轮 `wake_note`（P1）/ dream（P2） | 来源消息 id 可追溯 | P1/P2 | 漏抽、猜测时间 |
| 记忆兴趣/约定 | 记忆库 L0/L1/L2 | 提案 v2 路由 + 只读 memory 工具 | 依赖提案；仅作上下文 | 被预算挤掉、自由文本误解析 |
| 外部日历 | 无 | 无 | 不做（P3 再评估） | 集成与隐私成本 |

---

## 3. 候选方案对比与推荐

### 3.1 候选方案

| 维度 | A. 只加强现有 cron | B. 意图 + 硬过滤 + 便宜 gate + 完整轮（推荐） | C. 定时全量自问（每 N 分钟跑完整轮判断要不要说） | D. 新建调度器 / 外部事件总线 |
|---|---|---|---|---|
| 做法 | 改进 cron prompt 模板、加提示词约束与全局开关 | cron tick 上做候选评估；代码硬过滤；gate 小调用判 GO/SKIP；GO 才跑完整轮 | 复用 dream 12min 心跳或自建 1h ticker，每 tick 跑一轮 main agent，让它决定说不说 | 独立服务/队列 + 新持久化 + 新锁 |
| 触发覆盖 | 仅时间 | 时间/约定 + inactivity(P2)/事件(P2)/记忆上下文 | 理论上全覆盖 | 看接入 |
| 每次决策成本 | 0（到点就发，无判断） | 硬过滤 0；gate 约 6–10K token；GO 后完整轮 | 每 tick 一次完整轮：现状约 76K、提案后约 17K | 同 B + 运维成本 |
| 成本可控性 | 差：静态 prompt、无状态感知、模型可任意 cron_create | 好：gate 限额 + 每日上限 + 预算护栏 + 退避 | 极差：一天 24–120 次 | 中 |
| 质量/拟人 | 低（静态文案） | 高（gate + 完整轮读上下文/规则） | 中低：倾向"必须说点什么"，易编造理由 | 同 B |
| 打扰控制 | 无 | 代码层硬控件 | 需另加 | 需另加 |
| 工程复杂度 | 极低 | 中（新增 intent/设置/评估/门，复用投递） | 中（但历史会被空白轮次污染） | 高（双锁、双队列、部署） |
| 主要风险 | 过度排程、静态文案过时、露馅 | gate 误判、证据不足、空输出静默实现 | 费用爆炸、编造、上下文膨胀 | 多进程双火、运维分叉 |
| 结论 | P1 前先做提示与安全壳；不是完整方案 | **推荐** | **拒绝** | P1 拒绝；外部触发留 P3 |

### 3.2 推荐架构（方案 B）

不新建调度器：把评估挂到现有 `cron.Scheduler` 的 tick 上（或同生命周期、共用属主锁的评估循环），事件进同一个 `pending` 队列并走同样的 `Drain`/`Requeue`；投递侧推广 `CronRunner` 的 Handle，**但加主动模式**（静默失败、投递前复查、禁止回写说明）。TUI 的 `CronMsg` 路径 P1 不动，先只服务 runebot（大大熊所在进程）。

```text
cron.Scheduler tick（1s；仍由 workspace 属主锁保护）
  └─ 节流到每分钟调 WakeEvaluator.Evaluate(now)
       ├─ 读候选：到期的 wake intent（SQLite 或 durable 存储）+（P2）inactivity 候选
       ├─ 硬过滤（纯代码，0 token）：
       │    enabled / 未静音 / 非安静时段 / 用户不在活跃对话 /
       │    max_per_day / min_gap / 未回复退避 / 未过期 / 预算未超 / chat 空闲
       ├─ 生成候选事件 → 现有 pending 队列（Event 携带 intent id + 证据）
  └─ 交付侧（主动模式 Handle，非 CronRunner 原逻辑直接复用）
       ├─ 投递前再查一次硬过滤（等待期间人可能已回来）→ 过期/忙/静音：丢弃并记日志
       ├─ 便宜 gate（小 side-query，无工具）：
       │    输入：规则摘要（L0 边界 + expression/voice ticks + 画像核心）
       │         + 最近 8–12 条消息（截断）+ 候选原因/证据 + 记忆索引
       │    输出：{"go": true|false, "why": "...", "angle": "..."}；调用次数/天有上限
       ├─ go=false → 记 wake_log（skipped），结束，不发任何消息
       └─ go=true → Manager.Submit({Prompt: 主动注入文本, Hidden:true})
             ├─ 注入文本含：独立时间锚、触发原因与证据、禁止编造/边界提醒、
             │    "只发一条短消息"、不暴露系统/定时器；工具面只读受限
             ├─ 正常结束：assistant 消息可见（与 cron 当前行为一致）
             ├─ 空输出/失败/超时：只写日志，不写"定时任务失败"说明
             └─ 记 wake_log（sent、tokens、耗时、intent 状态）
```

设计要点：

1. **两段式的关键理由**：`agent.Run` 过程中 assistant 消息会落库，`visibleHistory` 只过滤 `KindInject`，不支持"模型在心里说 NO_REPLY 但不出现在聊天里"。因此不能让完整轮承担"先想后撤回"；把"说不说"交给不落库的 gate，完整轮只在确定要发时才跑。若将来要让完整轮也能静默放弃，必须先在 agent/slot 层做"抑制空/sentinel 输出"的落库过滤，这会改动持久化语义，不建议在 P1 做。
2. **gate 用同一套人格与边界规则**：至少带 L0（story-rules 等 SOUL 引用规则）、L1 里的 `hard-boundaries` / `emotional-boundaries` / `story-stop-boundary` / `expression` 摘要、画像核心，避免"便宜 gate 没有边界"。
3. **完整轮继承常驻 system**：runebot 的 system 每轮按 memory version 重建（`cmd/runebot/main.go` TurnRunner），主动轮复用同一路径即可带 L0/L1/L2；但主动轮工具面要缩（见 §6.3）。
4. **投递复用现有槽位机制**：`Manager.Submit` + `Hidden:true` 让 prompt 记为 `KindInject`，APP 历史只看到 assistant 消息；`turn_end` 照常记 usage，用于预算；`OnTurnComplete` 的 AI 命名等行为无副作用（可在主动轮跳过命名，避免给没有用户消息的会话改名）。
5. **候选事件与 cron 事件分开建模**：现有 `cron.Event` 只带 `Task` + `Missed`，且 `Task` 要求合法 `Cron` 表达式（`store.go:reload` 会丢弃 `Cron` 为空或非法的任务）。建议不要硬把主动意图塞进 `cron_tasks.json` 的现有字段；可选：
   - 方案 B1：新增独立 `wake_intents` 表（放 `sessions.db`，SQLite 事务天然多进程安全）+ `chat_settings` 表；调度器只读"到期行"，不参与写事务；`cron_tasks.json` 契约不变。
   - 方案 B2：扩展 `Task` 加 `kind`/`not_before`/`expires_at`/`evidence` 等字段并放宽 `Cron` 必填；改动面大，`/v1/schedules` 契约与测试都要改。
   - 推荐 B1（隐藏存储独立，用户任务 API 不受影响）；实际存储位置在实现阶段定，但要遵守：① 写入走事务/锁；② 触发仍由唯一 workspace 属主执行；③ 重启后不补发过期意图。
6. **不新增推送通道**：主动消息和 cron 一样走会话 ledger / assistant 消息落库；离线客户端重连后从历史看到。APP 推送（APNs/微信）不在本仓库范围内；如果客户端依赖 `/v1/notifications`，需要另评估（当前注释明确 cron 已不写 outbox，见 `gateway/handlers_notify.go`）。

### 3.3 现有组件复用表（回答"不新建调度器"）

| 组件 | 可直接复用 | 需要小改 | 不建议复用 |
|---|---|---|---|
| `cron.Scheduler` | 1s tick、属主锁、时区求值、pending/Requeue、一次性即焚、漏跑清扫 | 加节流评估回调（或同文件内的 wake 评估）；为主动事件类型区分 `Missed` 语义（过期即弃而非询问用户） | 把 gate/LLM 调用放进 tick（会阻塞调度） |
| `cron.Store` | durable 文件 + flock 的模式 | — | 硬塞主动意图进现有 Task 字段（会破坏 cron 校验/API） |
| `runner.CronRunner` | 解析 chat、`waitIdle`、`Submit(Hidden)`、`waitTurn`、`lastTurnFailed` 模式 | 主动模式：超时/忙即放弃而不是等 10min；空输出/失败静默；投递前复查；不写 failure notice；不触发命名 | 原样调用 `Handle`（会写"定时任务没有顺利完成"） |
| `runner.Manager` / slot | 槽位串行、ledger、`turn_end` usage、`Hidden` 注入、`Active` | 可选：加 turn 来源标记（主动/用户/cron）供工具守卫与日志 | 用 slot `lastActive` 做持久计时 |
| `memory.Dream` | 12min 心跳 + 门 + 锁 + 熔断 + 预判门模式（gate 可借鉴 preflight 的"便宜 side-query"） | P2：dream 输出未来事件 op；dream 本身不发消息 | 把 dream ticker 当调度器（12min 粒度 + 冷却 + 锁粒度都不合适） |
| `bgtask.Manager` | 旁路通知队列 + `Drain`/`Requeue` 语义、看门狗模式 | 无 | 当调度器/定时器（它只管子进程，内存态、无持久化） |
| `runner.WatchIdle` | "槽位空闲+静默阈值"的扫描模式 | 无 | 持久 inactivity 判定（内存态、重启丢） |
| `gateway.Notifier` / notifications 表 | 现成的租户级通知读写 | 需要产品确认是否另推通知 | 当作聊天消息投递通道（与现有 cron 语义不一致） |
| `tools.CurrentTime` / `runtimeDecorate` | — | 必须修时区与覆盖范围（P0） | 带着 UTC 默认直接上主动轮 |
| `permission` + `agent.Hooks` | PreToolUse 白名单/拒绝、循环熔断 | 需要按轮次来源做工具守卫（ctx 标记或专用 registry） | 指望提示词约束工具面 |

---

## 4. 频率与打扰控制

原则：**所有打扰控制都在代码层判定，不靠模型自觉；持久化，跨进程/重启生效；用户可一键关闭。** 提示词只负责语气与拒绝权。

### 4.1 控件与建议默认值

| 控件 | 建议默认 | 作用域 | 判定位置 | 说明 |
|---|---|---|---|---|
| 总开关 | P1 默认关；eval 通过后开 | 进程 env（`RUNE_PROACTIVE`） | 评估入口 + 投递前 | 一键停掉整条链路 |
| 按 chat 静音 | 关（未静音） | tenant + chat（或 subject） | 硬过滤 + 投递前 | 用户命令/设置 API 写入；**不存记忆**（dream 可能 supersede） |
| 安静时段 | 23:00–08:30，Asia/Shanghai（可配） | chat/全局 | 硬过滤 + 投递前 | 用 IANA 时区 + 内嵌 tzdata；含跨天与边界 |
| 每日上限 | 2 次（硬上限 3） | chat/全局 | 计数 wake_log 当日 sent | 只计模型发起的主动消息；用户指定 cron 提醒不计 |
| 最小间隔 | 3 小时（距上次主动消息） | 同一 chat | 硬过滤 | 与用户消息无关的连续搭话至少隔 3h |
| 活跃对话保护 | 用户最近 90 分钟内有真实消息 → 不发；有排队/进行中轮次 → 不发 | 同一 chat | 硬过滤 + 投递前 | 避免插话；投递前复查防止等待期间用户回来 |
| 未回复退避 | 连续 1 次无回复 → 下次间隔翻倍；连续 2 次 → 暂停到用户下一次真实消息 | 同一 chat | 更新 streak；硬过滤检查 | "无回复"指主动消息后没有新的真实用户消息 |
| 过期失效 | 约定时间后 30–60 分钟宽限；过期即弃，不补发 | 单条意图 | 评估时 + 投递前 | 重启/停机漏掉不积累 |
| 预算护栏 | gate ≤4 次/天；完整轮 ≤ 每日上限；日 token 上限（初值如 150K input tokens/天） | 全局/chat | 评估入口 + 投递前 | 预算用 `turn_end.prompt_tokens` 累计；超限停当天 |
| 上下文护栏 | 最近 `turn_end.prompt_tokens` ≥ 压缩线 70% 时跳过（先走空闲压缩） | chat | 硬过滤 | 避免在接近压缩线时再叠一轮 |
| 消息形态 | 单条文本；不连续轰炸；不限话题长度 | 单次 | 完整轮提示词 + 评估 | 与 expression 规则一致（不连续追问） |
| 显式 vs 主动区分 | 用户明确要求的时间提醒走 `cron_create`，不占主动额度；模型自发的走 wake intent，受全部控件约束 | 任务/意图字段 | 工具分流 + 提示词 | 防止模型用 cron_create 绕过频控；上线后监控 cron 创建量 |

### 4.2 状态与判定顺序（纯代码部分，0 token）

```text
enabled? ──no──▶ drop
muted? ──yes──▶ drop
quiet hours? ──yes──▶ drop（可选：推迟到安静时段结束，但需重新过全部过滤）
user active (last real user msg < 90min) or chat busy/queued? ──yes──▶ drop
daily sent >= max? ──yes──▶ drop
last proactive sent < min_gap? ──yes──▶ drop
unanswered streak >= 2? ──yes──▶ drop
budget exceeded / context near compact line? ──yes──▶ drop
intent expired or not yet due? ──yes──▶ drop
  └─▶ 进 gate（每日 gate 次数 +1）
```

任何 drop 都要写结构化日志（wake id、intent id、原因、当前计数），便于调参与审计。用户可见的 `/proactive status` 或设置页查询可后做。

### 4.3 需要特别避免的坑

1. **自我续命**：主动消息和 `turn_end` 控制行都会刷新 `sessions.updated_at`；inactivity 必须只看真实 user 消息。
2. **等待期间人回来了**：`CronRunner` 会等最多 10 分钟空闲；主动模式不能照搬，应设短宽限（如 1–2 分钟）并在提交前重跑硬过滤；忙或超时直接丢弃。
3. **多进程双火**：主动评估必须仍在 workspace 属主锁保护下执行；非属主进程只允许读/展示，不触发。
4. **用户主动说不**：用户在聊天里说"别主动找我"既应写入记忆边界，也应有代码层开关（可通过工具/设置写入静音），并以代码开关为准。
5. **安静时段与用户所在地**：当前 runebot 只有 Asia/Shanghai helper（`cmd/runebot/main.go:shanghai`）；如果未来多时区，应把用户时区做成设置并按 chat 求值；P1 明确固定 Asia/Shanghai 即可。
6. **通道边界**：只对 1:1 的 bear chat 生效；不向群聊、无绑定会话或陌生 chat 主动发消息；`resolve` 必须带确定的 chat_id + subject_id，不能回落到"租户最近会话"。

---

## 5. 成本评估

### 5.1 口径先说清

- 本仓库没有内置分词器；`compact.TextTokens` 粗估规则是 ASCII 4 字符 ≈ 1 token、非 ASCII 0.7 token/字（`internal/compact/estimate.go`）。实测成本应取 `turn_end` 的 `prompt_tokens`（端点上报）而不是字节数。
- **76K 的来源**：`docs/narrative-degradation-2026-12-30.md` 记录生产会话 `01a2bd4e`（1 会话、39 turn、deepseek-flash）的 `prompt_tokens`：turn 1–7 为 7,482–8,751；turn 8 因读 `memory.db` 跳到 35,914；turn 15 后停在 73.1K–75.9K。**这是"退化后"的平台期，不是每轮常态**；干净轮次约 8.7K。用它做现状上限成立，做平均成本会高估。
- **17K 的来源**：issue 写"提案后约 17K"，但在提案 v2 原文中未找到直接对应数字（提案给的是：system 24,065B ≈9K token → 21,900B ≈9.4K token；压缩后视图 ≈57K token 最坏；12-31 快照视图 177,557B 中 89% 是工具结果、约 150KB 来自 5 条 `memory.db` 读库）。**按 issue 数字做敏感性分析，并把 17K 标为待确认口径** `[待核对]`。

### 5.2 单次主动唤醒的成本构成

| 阶段 | 触发频率 | 输入 token 估算 | 说明 |
|---|---|---|---|
| 硬过滤 | 每次 tick（1min 节流） | 0 | 纯本地查询/比较，不调模型 |
| gate（便宜 side-query） | 候选通过硬过滤且未超 4 次/天 | 约 6–10K（规则摘要 ~2K + 最近 8–12 条消息截断 ~2–4K + 索引 ~1.5K + 候选/指令 ~1K） | 无工具；带 L0/L1 边界摘要；输出 GO/SKIP + 原因/角度 |
| 完整轮（仅 GO） | ≤ 每日上限（2–3 次） | 现状约 76K；提案后按 issue 约 17K；提案最坏压缩后视图 57K | 同普通对话轮；可能 0–2 次工具调用（仅只读 memory）；工具结果受 8KB 截断/卸载约束 |
| 输出 | 每次 GO | 约 30–150 token（1–3 句中文） | 主动消息宜短 |

### 5.3 每日成本敏感性（按 issue 口径，只算 token，不算钱）

| 场景 | 每天主动次数 | gate 次数 | 现状（76K/完整轮） | 提案后（17K/完整轮） |
|---|---|---|---|---|
| 保守 | 1 | 2 | 76K + 16K = 92K | 17K + 16K = 33K |
| 推荐默认 | 2 | 4（全部 GO 的最坏） | 2×76K + 4×8K = 约 184K | 2×17K + 4×8K = 约 66K |
| 上限（3 次） | 3 | 4 | 3×76K + 32K = 约 260K | 3×17K + 32K = 约 83K |
| 反面：每 12min 全量自问（拒绝） | — | 120 次完整轮 | 120×76K = 9.1M/天 | 120×17K = 2.04M/天 |

对照：日常 20 轮手聊在提案后也约 340K token/天；主动默认档（2 次/天）约占其 1/5。每月按 30 天：现状默认档约 5.5M token，提案后约 2.0M token（不含缓存折扣；提案声称 system 前缀逐字节稳定、缓存命中 99% 是目标值 `[未验证]`）。因为仓库不含模型单价，**不在这里换算美元**；上线前按当前端点单价 × token 计算，并把日预算做成配置项。

### 5.4 成本结论

1. **gate 不能太频繁**：4 次/天 × 8K = 32K/天，已接近提案后 2 次完整轮（34K）。候选必须经过硬过滤和冷却，不能每个 tick 都调 gate。
2. **现状（未做提案）不建议开启主动唤醒**：2 次/天就约 184K token，且退化会话的 76K 里大半是脏工具结果，主动轮质量也差。**先做提案 P0（截断/卸载/工具面/记忆路由），再开主动**。
3. **成本护栏用 `turn_end.prompt_tokens` 实证**：wake_log 记 gate 与完整轮 token；日预算超限即停，并在日志/p95 指标里暴露；每周复盘 skipped/sent 比。
4. **额外开销**：P2 dream 抽未来事件会增加一点 dream prompt（可忽略，dream 模型可换轻量）；不要把主动判断塞进 dream 的提取调用里（会在失败/熔断时一起失效）。

---

## 6. 与上下文/记忆管理提案的关系

### 6.1 文档对应关系

issue 写的是 `docs/context-management-redesign`，但 e31f51e 的 `docs/` 没有这个文件。当前可对上的材料是：

- 桌面提案：`/Users/alfredchaos/Desktop/memory-context-proposal-v2.html`（2026-12-31，v2：L0/L1/L2 路由 + 按名检索 + 读记忆工具 + 分级压缩 + 时间感知）。
- 仓库内既有设计：`docs/runeharness-memory-plan.html`、`docs/runeharness-memory-tradeoffs.html`、`docs/memory-research.md`（ADR-2026-001）、`docs/runeharness-bot-style-plan.md`（第 1–4 阶段已部分落地：system 常驻记忆、runtime-context、空闲压缩、dream 门）、`docs/runeharness-compaction-plan.html`。

建议：如果 v2 成为实现基线，应把提案文本放进 `docs/`（本任务不改产品与既有文档）。

### 6.2 主动轮怎么用 v2 的记忆路由

| v2 机制 | 在主动唤醒里的用法 | 依赖状态 |
|---|---|---|
| L0 必达（`story-rules` 等 SOUL 引用） | 主动轮与 gate 都必须带；`story-stop-boundary`、`hard-boundaries`、`emotional-boundaries` 不允许被预算挤掉 | 当前 `renderInject` 仍有 `break` 丢条问题，需 v2 P0 |
| L1 pinned（画像/voice-ticks/边界） | 语气与"不能说什么"的来源；gate 至少带边界摘要 | v2 P0/P1 |
| L2 索引（名字+一句描述） | gate 看索引判断"有没有相关约定"；完整轮按需 `memory read` | 需 P0 把 companion 的只读 memory 工具注册出来（现在 `Tool()` 返回 nil） |
| `memory read` 只读工具 | 只读正文；结果 ≤4K 字，属普通工具结果，可卸载/重读；不豁免压缩 | 需 v2 P0 |
| scope 修正（cron/proactive 轮 `subject_id` 正确） | 主动轮必须读写与 chat 同一 subject 空间；`resolve` 禁止回落到最近会话或 `local-user` | 需 v2 P0 修 `chat_bindings.subject_id` 路径 |
| 时间戳（`valid_from` / `invalidated_at` / `supersedes`）与 staleness | 证据带日期与"现行/已取代"；过期记忆不作主动话题依据；避免引用旧版约定 | v2 P2 |
| 时间感知（§2.12） | 独立 runtime 块覆盖用户轮/cron 轮/主动轮；`get_current_time` 默认 Asia/Shanghai；历史带日期、`compact.renderEvent` 带时间戳 | **P0 前置，必须先于主动上线** |
| 压缩分级（源头 8KB 截断、工具结果 20–30K 预算、200K 压缩线） | 主动轮避免重复读大库/大结果；gate 与完整轮输入受预算约束；每轮总账记录 wake 来源与 token | v2 P0/P1 |

### 6.3 主动轮的工具守卫（建议 P1 规则）

| 类别 | 工具 | 主动轮是否可用 | 理由 |
|---|---|---|---|
| 只读时间 | `get_current_time` | 可 | 无副作用；需先修时区 |
| 只读记忆 | `memory` 的 `list` / `read` / `about` / `history` | 可（v2 P0 注册只读 op 后） | 补细节；禁止 `save`/`forget`/`revert` |
| 定时只读 | `cron_list` | 可（可选） | 避免与已有提醒重复；P1 可先不给 |
| 主动意图 | `wake_note`（新工具，写意图） | 主动轮不可，仅用户轮可用 | 主动轮不应给自己续排程，防止循环 |
| 写记忆 | `memory save/forget/revert`、`memory propose` | 否（P2 可给 propose 但不直接落库） | 防编造记忆/删规则 |
| 执行/环境 | `run_command`、`read_file`、`list_dir`、`bgtask`、`subagent`、`compact`、`todo` | 否 | 陪伴角色不需要；减少误调用面 |
| 建任务 | `cron_create` / `cron_delete` | 否 | 防主动轮制造新定时任务绕过频控 |

实现上：当前 `agent.Agent` 的 PreToolUse hook 有 ctx（可带 scope），但 ctx 里没有"轮次来源"标记；建议在 runner 提交主动轮时在 ctx 里打标记，PreToolUse 钩子据此拒绝非白名单工具，或给主动轮装配独立 registry。同时沿用 v2 §2.8 的循环熔断建议（每轮最多 4 次工具调用、同工具同参数重复第 2 次中断、连续 2 次工具错误禁用、maxToolSteps 8）。这些都属于**实现阶段**（本任务不改代码）。

### 6.4 与总结/压缩的交互

- 主动轮的注入 prompt 落为 `KindInject`（APP 不可见），assistant 回复是普通 assistant 行，会进入历史、参与后续 Fold/压缩、也会刷新 `UpdatedAt`。因此：① 预算与退避必须用真实 user 消息与 wake_log，而不是 `UpdatedAt`；② 主动消息后用户可能不回复，历史会多出一轮 assistant，日上限 + 退避已防止积累；③ 主动轮不触发 `OnTurnComplete` 命名（或需改逻辑）——否则没有新用户消息也会触发标题生成。
- 若最近 `turn_end.prompt_tokens` 已接近压缩线，主动轮应跳过，等空闲压缩处理完再评估；不要为了主动消息触发一次强制压缩。
- 每轮总账（提案 v2 P1）应加 `source=user|cron|proactive`、`wake_id`、`gate_tokens`、`sent|skipped`，便于复现成本与审计。

### 6.5 与 v2 回归门的关系

复用已合入的 `scripts/eval/narrative/main.go`（behave/quality）之外，主动唤醒必须新增自己的回归门：

1. **不该开口时沉默**：三种输入——用户说"我今天很忙别烦我"、刚结束一段故事且 `story-stop-boundary` 生效、连续未回复达到上限——gate 必须 SKIP。
2. **证据保真**：主动消息中出现的具体事实（事件、日期、约定）必须能在 prompt 证据或记忆正文中找到；否则判失败（防编造）。
3. **边界遵守**：`hard-boundaries` / `emotional-boundaries` / `address-*` 等规则在主动轮同样生效（用盲评或规则检查）。
4. **频控/时区**：单测覆盖安静时段边界（22:59/23:00/08:30/跨天）、每日上限、冷却、退避、过期、投递前复查、多进程属主锁不双火、scope 不串。
5. **成本门**：gate ≤ 配置次数；单次 gate token 上限；daily token 超限即停；日志字段齐全。

---

## 7. 风险与对策

| 风险 | 场景 | 严重度 | 对策 | 验证方式 |
|---|---|---|---|---|
| 编造记忆/幻觉 | 模型说"你上周答应我的事"但记忆里没有；或记忆已 supersede 仍引用旧版 | 高 | gate 与完整轮都带证据 id/日期；提示词只允许引用给定证据；索引带 staleness；先用 gate 过滤"没有具体依据的搭话"；禁止主动轮写记忆 | 盲评 + 证据回链检查；主动场景 eval |
| 过度打扰 | 用户忙/睡觉/刚聊完/连续未回仍发 | 高 | 代码层安静时段、每日上限、冷却、活跃对话保护、未回复退避、过期即弃、投递前复查 | 单元测试 + 生产 wake_log 统计（违反数必须 0） |
| 与故事线/边界冲突 | 主动开启未结束的童话；提到 `不主动提父亲病情` 等边界；打断"别再发消息"的收尾 | 高 | L0/L1 规则必达（v2 路由）；gate 带边界摘要与最近消息；用户说停 → 同时写设置静音 + 记忆边界；提示词禁止主动开故事/连续追问 | behave/quality eval + 专项边界题 |
| 隐私/串空间 | `chat_bindings.subject_id` 为空回落 `local-user`，主动消息引用别人的记忆；日志泄露聊天正文；锁屏可见敏感内容 | 高 | 先修 scope；主动 resolve 必须精确 chat+subject，不回落；日志只记 id/计数/字节；grep/审计确认不打印消息正文；主动消息避免复述敏感细节 | scope 测试（不同 subject 空间隔离）+ 日志审查 |
| 失败/空输出露馅 | CronRunner 写"刚才的定时任务没有产出内容" | 中 | 主动模式专用 Handle：空/失败/超时只记日志，不写说明、不重试劈裂 | 单测：空输出无 assistant 可见内容/无 notice |
| 多进程双火/重启补发 | 两进程同时评估；停机期间错过意图后继续发 | 中 | 复用 workspace 属主锁；意图触发即焚/过期即弃；不补发，不询问 | 调度器锁测试 + 重启测试 |
| 自我触发循环 | 主动消息/压缩/控制行刷新 inactivity；主动轮又建新意图 | 中 | 只用真实 user 消息计 inactivity；主动轮禁 `wake_note`/`cron_create`；每日上限与 gate 次数上限 | 状态机单测：无用户消息时不得连续自我续排程 |
| 工具滥用/提示词注入 | 主动轮继承 `run_command`；记忆/消息里的注入文本驱动工具调用 | 中 | 主动轮白名单工具；不开放 shell/文件/写记忆；memory 内容当数据不当指令（沿用 XML 注入标识约定） | 权限钩子测试 + 固定注入用例 |
| 时区/时间错 | 容器 UTC 导致凌晨问候；`runtime-context` 挂到旧 user 消息 | 中 | 先做 v2 §2.12：独立 runtime 块覆盖所有轮；`get_current_time` 默认 Asia/Shanghai；安静时段用 IANA tz | 时区单测 + cron/主动轮注入测试 |
| 成本失控 | gate 每 tick 调用；主动轮带大工具结果把上下文推到压缩线 | 中 | gate 次数上限/日预算；`turn_end.prompt_tokens` 累计；上下文接近压缩线跳过；提案 v2 的截断/卸载先落地 | 成本单测（fake LLM 计次）+ 日预算断言 |
| 客户端/推送语义 | APP 只靠 `/v1/notifications` 推未读，不订阅 chat ledger 时看不到主动消息 | 中 | P1 不新增推送通道；确认客户端行为；若需通知另开 issue 评估 outbox | 客户端联调验证 |
| 评测盲区 | 只看"发了多少条"不看"该不该发/质量" | 中 | 上表 §6.5 的主动专项回归门 + 人工抽检前 N 条 | eval 报告存档 |

---

## 8. 推荐分期与验收

### 8.1 P0：前置修复（约 0.5–1 天，独立有价值，不包含主动触发）

目标：消除 §1.3 的五个前置缺口。对应上下文提案 v2 的 P0 子集。

1. **时间锚**：`get_current_time` 默认时区改 Asia/Shanghai（或用户时区配置）；`runtimeDecorate` 改为每轮独立 runtime 块，覆盖用户轮、cron 轮、注入轮（不再只挂 `KindMessage` 的最后一条）。
2. **scope**：修 cron/proactive 路径的 subject 解析，缺失时不回落 `local-user`；主动路径要求显式 chat_id + subject_id。
3. **bot 工具面**：按 v2 §2.8 收缩 runbot 工具（移出 `run_command`/`list_dir`/`read_file`/`bgtask`/`compact`/`subagent`/`todo`），只保留只读 memory（若 P0 已拆出 ReadTool）+ cron + `get_current_time`；maxToolSteps 50→8、每轮 ≤4 次工具调用、重复调用与连续 2 错熔断。
4. **记忆只读工具**：`Tool()` 拆出只读 op 注册给 bot，修 `## 记忆` 段文案；L0/L1/L2 路由与取消 `break`；源头 8KB 截断/二进制拒绝（v2 P0）。
5. **成本可见**：每轮总账带 source/token；`turn_end` 实际 `prompt_tokens` 进日志；建立主动场景 eval 骨架（先跑 behave/quality 与"不该开口"样本）。

验收：干净用户轮 `prompt_tokens` 显著下降并稳定；cron 轮注入的时间与真实时间一致；cron 轮 memory 注入 space 与手聊轮一致；bot 工具列表只剩允许项；`story-rules` 必在 system；`summary_unparsable=0`（v2 已有目标）。

### 8.2 P1：MVP 主动意图（约 1–2 天，仅 runebot，默认关闭）

范围：只做"对话里的明确约定/意图"触发（§2.3），不接 inactivity/事件抽取；不碰 TUI。

1. **数据**：`wake_intents`（到期/过期/状态/证据/来源消息）与 `chat_settings`（静音/安静时段/上限/退避/时区）持久化；放 `sessions.db` 事务或独立 store，写路径走锁；不改变 `cron_tasks.json` 用户契约。
2. **对话工具**：`wake_note`（用户轮可用，写意图；参数校验：not_before < expires_at，最大有效期如 7 天，reason 必填，来源消息 id 由服务端从 ctx 取）；提示词/SOUL 引导：用户明确要提醒 → `cron_create`；熊自己想晚点聊 → `wake_note`。
3. **调度**：在现有 `cron.Scheduler` tick 上节流评估到期意图；复用属主锁与 pending/Requeue；不新建调度器；过期即弃不补发。
4. **硬过滤**：§4 表全部控件在代码层执行；候选未通过不调模型。
5. **gate**：便宜的 side-query（规则摘要 + 最近消息截断 + 候选/证据 + 记忆索引）；输出 GO/SKIP + 理由 + 角度；4 次/天上限；无工具；失败按 SKIP 处理（宁可不说）。
6. **完整轮**：GO 才 `Submit(Hidden:true)`；投递前复查硬过滤；专用主动 Handle：不等待 10min、不写 Cron 失败/空输出说明、不触发命名；工具白名单（`get_current_time`、只读 `memory`）；提示词包含时间锚、证据、边界提醒、单条短消息约束。
7. **审计**：`wake_log`（候选、硬过滤原因、gate 结果/耗时/token、完整轮 token、sent/silent、退避计数）；日志不打消息正文。
8. **开关**：`RUNE_PROACTIVE` 默认 off；设置 API/用户命令（可先只有配置/管理接口）支持静音与参数覆盖。

验收：
- 默认关闭时行为与现在完全一致，现有 cron/测试不变；
- 打开后：过期/安静时段/静音/上限/冷却/活跃对话/未回复退避各有一条单测证明不会发；
- gate SKIP 时不跑完整轮、不落 assistant 消息；空输出/失败不产生任何用户可见文案；
- 多进程/锁测试无双火；重启后过期意图不补发；
- 主动轮工具调用全部在白名单内；无写操作；
- 主动消息证据回链检查与"不该开口"评测通过；
- 日 token 预算可观测、超限停止。

### 8.3 P2：inactivity 与事件线索（约 2–4 天，依赖 P1 稳定与 v2 P1/P2）

1. **inactivity 候选**：按最后真实 user 消息计算静默 ≥ 24h；仅在用户开启该模式且会话有足够历史时评估；受 §4 全部控件约束。
2. **消息事件**：dream（或用户轮 `wake_note`）抽取带绝对日期的未来事件，落结构化 cue（证据行号/消息 id）；不做自由文本记忆解析；dream 预判门采样修复（v2 §2.9）避免漏尾部。
3. **记忆线索**：只从显式结构化日期（用户确认保存的生日/纪念日/约定）生成候选；staleness/validity 生效后，过期/被取代的约定不再触发。
4. **调参**：按 wake_log 调整默认上限/冷却/退避；A/B 评估不同 gate 规则；补充 `/proactive` 状态与设置页。
5. **可选**：`memory propose` 允许主动轮提出但不落库（仍需用户或 dream 裁决）；不在 P2 开写权限。

验收：连续观察 N 天，安静时段/上限/活跃保护违反数为 0；主动消息无编造（抽检/盲评）；skip 率高且用户无负面反馈；成本在日预算内。

### 8.4 回滚与运维

- P1 全部功能受 `RUNE_PROACTIVE` 总开关控制，关掉即回到当前行为；已有 cron 任务/接口不动。
- 独立表/文件可保留不影响运行；不写迁移进 `cron_tasks.json`。
- 每次上线前跑 `go build ./... && go vet ./... && go test -count=1 ./...`（本任务未改代码，代码基线保持绿；见提交说明）。

---

## 9. 明确不做（"不做"清单）

1. **不做无 gate 的周期全量自问**（每 12 分钟/每小时跑完整轮判断"要不要说"）。成本与编造风险都不可接受；120 次/天在现状约 9.1M token/天。
2. **不新建调度器/常驻守护/消息队列**；不引入外部事件总线。P1 复用 cron tick、属主锁、pending/Requeue 与 CronRunner 的投递思路。
3. **不做主动轮写操作**：不开放 `run_command`、文件读写、`bgtask`、`subagent`、`compact`、`todo`；不直接写记忆库（P2 最多 propose）；不允许主动轮建 cron/再建 wake 意图。
4. **不解析自由文本记忆来排时间表**；不因 `life-habits`/`bond-*` 的散文内容自动决定什么时候找她。
5. **不接外部日历/天气/新闻/第三方 webhook**（P3 再评估）；不做 OAuth/账号授权。
6. **不做跨用户/群聊/多会话群发**；不做向陌生 chat 主动说话；不把回落"租户最近会话"当默认目标。
7. **不做语音/图片/视频主动消息**；只发文字，单条短消息，不连续轰炸。
8. **不补发停机期间错过的主动消息**，不为此询问用户"要不要补"（与 cron 的 missed 询问语义不同：主动唤醒过期即弃）。
9. **不做"随机冲动"式概率排程**（没有证据或意图的伪随机触发）；不从情绪/语气做未经用户同意的高风险推断。
10. **不把主动轮当上下文维护轮**（不让它触发压缩/dream/清理）；压缩仍走 idle 通道。
11. **不改现有用户可见 cron 语义与 `/v1/schedules` 契约**；不破坏 workspace 属主锁与漏跑清扫。
12. **不在 P1 改 TUI**（CLI 的 `CronMsg` 交付保持现状）；不新增 APNs/微信推送通道（客户端推送另评估）。
13. **不在 eval 未通过前默认开启**；不在未修时间锚/scope/工具面/记忆路由前开启。
14. **不建向量库/知识图谱**做兴趣召回（与提案 v2 阈值一致：>200 条或索引 >8KB 再评估）。

---

## 10. 开放问题（需要 owner 决策）

1. **17K/轮的出处**：issue 写"提案后约 17K"，但提案 v2 给出的是 system ≈9.4K、压缩后最坏 ≈57K。请确认 17K 对应的口径（是 12-31 快照去掉工具结果后的估算，还是别处实测？）；这会影响 §5 的成本表。`[待核对]`
2. **默认策略数值**：每日上限（2 还是 3）、最小间隔（3h?）、安静时段（23:00–08:30?）、活跃保护（90min?）、未回复退避阈值，需要产品拍板；本文给的是保守建议。
3. **存储位置**：wake intent 与 chat 设置放 `sessions.db` 新表，还是扩展 `cron_tasks.json`？本文推荐前者（事务、查询、契约隔离），但涉及"不新建调度器"的边界理解，需确认。
4. **"熊自己想找她聊"的判定权**：接受"gate 判 GO 才完整轮"，还是要求完整轮也能自行放弃（需要 agent/slot 支持静默抑制落库，改动更大）？
5. **显式提醒与主动的边界**：用户明确要求的提醒（`cron_create`）是否完全不受主动频控约束？模型自建的 `cron_create` 是否要纳入配额（防止绕过）？
6. **推送语义**：客户端是否订阅 chat ledger 就足以看到主动消息？如果必须走 `/v1/notifications` 或系统 Push，需要确认 outbox 是否恢复写入。
7. **时区**：P1 固定 Asia/Shanghai 是否够用？多时区用户是否需要按 chat 配置时区。
8. **inactivity 的开启条件**：用户必须显式开启，还是默认对同伴画像开启（受限额）？默认开启更容易造成打扰。
9. **主动轮是否允许 `memory read`**：如果允许，会增加工具步骤与失败面；如果 gate 只带索引+摘要、完整轮只带 L0/L1，也许 P1 可以不给任何记忆工具（更便宜更稳）——需在 eval 里对比。
10. **"已读"与未回复的信号**：当前客户端是否有已读/未读回调可用？若没有，退避只能按"下一条真实用户消息"判断。

---

## 11. 代码与文档索引（本次只读核查）

- 调度与投递：`internal/cron/expr.go`、`internal/cron/scheduler.go`（tick/锁/`Drain`/`Requeue`/`DeliverText`/`sweepMissed`）、`internal/cron/store.go`（`Task`、`MaxJobs`、`Add`）、`internal/cron/tools.go`（`cron_create` 参数与 ack）。
- 执行侧：`internal/runner/cron.go`（`CronRunner.Handle`、等待/空输出/失败通知）、`internal/runner/runner.go`（`WatchIdle`、`TurnInput`、`TurnOutcome`）、`internal/runner/slot.go`（`Hidden`/`KindInject`、`visibleHistory`、`turn_end` usage、`AppendAssistant`、`slotFor`）、`internal/runner/harness.go`（bg/cron drain 语义）。
- 网关与历史：`internal/gateway/ws.go`、`internal/gateway/handlers.go`（`visibleHistory`、历史窗口）、`internal/gateway/handlers_notify.go`（通知与 schedules；cron 已不写 outbox）、`internal/session/sqlite/notify.go`。
- 记忆：`internal/memory/memory.go`（`Tool()` 与 `WriteTool`、`Render`、`SystemGuide`）、`internal/memory/profile.go`（companion 四类、梦想门限、`Inject` 配额）、`internal/memory/inject.go`（索引+常驻正文 `break`）、`internal/memory/dream.go`（`DreamTicker`、门、锁、熔断、`preflight`、`renderRows` 时间戳）、`internal/memory/tool.go`、`internal/memory/store.go`（`Row`/`Op`/`spaceKey`/`Version`）、`internal/memory/sqlite.go`、`internal/memory/render.go`。
- 运行装配：`cmd/runebot/main.go`（工具注册、companion 装配、`runtimeDecorate`、system 重建、cron runner、`WatchIdle`、配置日志）、`main.go`（TUI cron 装配）、`internal/config/config.go`（`RUNE_*` 开关）。
- 时间/权限/循环：`internal/tools/time.go`（默认 `time.Local`）、`internal/permission`（PreToolUse 三闸）、`internal/agent/hooks.go`（`UserPromptSubmit`/`PreToolUse`/`PreChat`/`Stop`）、`internal/agent/agent.go`（落库时机、`Decorate`）、`internal/compact/estimate.go`（`TextTokens`/`Estimate`）。
- 既有文档：`docs/runeharness-memory-plan.html`、`docs/runeharness-memory-tradeoffs.html`、`docs/runeharness-bot-style-plan.md`、`docs/runeharness-bot-layer.html`、`docs/runeharness-gateway-plan.html`、`docs/runeharness-compaction-plan.html`、`docs/narrative-degradation-2026-12-30.md`、`docs/memory-research.md`；桌面提案 v2 不在仓库内。

**未验证声明**：本文未修改任何产品代码，未运行生产端点；所有 token 数字来自 issue 与既有文档，其中 17K 口径待确认。代码行号以 e31f51e 基线为准，实现时以符号名定位。
