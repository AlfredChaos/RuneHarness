# RuneHarness #2 调研报告：大大熊叙事能力退化

- 日期：2026-12-30
- 范围：只读调查，不改产品代码；实验在独立 DB 副本与本地工作区完成。
- 数据源：线上容器 `runebot`（广州，镜像 `runebot:m3`，2026-11-01 启动）只读快照：
  `sessions-snapshot.db`、`memory-snapshot.db`、`SOUL.md`、`prod.env`、`runebot-filtered.log`（2026-11-01 至 2026-12-30）。
- 故事会话：`01a2bd4e-fed1-7194-a087-4779de7fe45f`（39 个完成 turn，2026-12-28 23:40:00 至 2026-12-29 18:26:50，UTC+8）。
- 评测脚本：`scripts/eval/narrative/main.go`（随本 PR 提交，Go 1.26 / 仓库 `go.mod` 依赖；复现命令与关键代码见附录 C）。

## 1. 结论

**一句话结论：不是「上下文累计过多导致幻觉」先发生；起点是记忆注入预算把 `story-rules` / `bond-stories` 正文挤掉了，SOUL 又把讲故事细则委托给记忆，模型只好在运行时用工具去翻 `memory.db`，产生 28–36KB 二进制 tool 结果把上下文从 8.7K 推到 35.7K→73K token；随后压缩摘要又因 `SUMMARY:` 解析脆弱失败（`summary_unparsable`），让 73–76K 的大上下文一直无法清掉。上下文过长是后果与加重项，不是初始原因。**

关键证据（每项的口径见对应章节）：

| 结论 | 证据 |
|---|---|
| 退化起点在 turn 8，当时上下文只有 8,751 token（窗口 1M 的 0.9%，压缩线 80K 的 10.9%） | 生产 `turn_end` 行 5664（turn 7）`prompt_tokens=8751`，下一轮即发生 251.6s 工具绕路与坏故事 |
| `story-rules`（3,857B）与 `bond-stories`（3,286B）正文在 turn 8 前已被注入预算丢弃 | 按生产规则回放 `memver=84`：27 条记忆只注入 7 条正文（15,235B / 16,384B 上限），第 8 条 1,759B 放不下后 `break`，连后续更小的条目也不再看 |
| 补回两条规则正文、其余不变，行为从「工具绕路/反问」变成「直接讲故事」 | onset 对照（upto=5664，有工具）：base 4 次里 3 次发 `run_command`、1 次反问；补规则 4/4 直接产出完整故事 |
| 上下文从 8.7K 跳到 35.7K、再到 73K，主因是 `read_file` 把 `memory.db` 二进制读进上下文 | turn 8 工具结果 28.1KB；turn 15 两次 28.1KB/35.7KB 读库；生产日志记录 offload 前估算 81,931 token |
| 压缩在 81,931 token 时确实触发，但摘要响应缺字面 `SUMMARY:`，报 `summary_unparsable` 后不再重试 | 生产日志 2026-12-29T00:00:52；本地 5 次受控重跑 1 次复现，原始响应用了 `# SUMMARY`（无冒号）而非 `SUMMARY:` |
| 成功压缩也不安全：摘要会编造规则、丢风格细节 | 同一会话的压缩结果写了「讲故事要在问清角色后再讲」（与用户原话“你怎么讲故事这么慢呀”相反）；压缩后 B 组 0/3 能讲故事 |
| 模型渠道、人设 prompt、采样参数在案证据均未变 | 容器 2026-11-01 启动后未重启；环境 `OPENAI_MODEL=deepseek-flash`、`OPENAI_BASE_URL=https://api.deepseek.com`；日志 247 条 `llm: response` 全部为 `deepseek-flash`；SOUL.md 2,271B 自 2026-10-22 未改 |
| 「push. Just acknowledge.」不是正文泄漏 | 它出现在消息 5785（和 5756）的 `thinking` 列，正文 `content` 是干净中文；网关把 `thinking` 原样下发给 APP 思考栏 |

## 2. 数据与方法

- **生产数据**：会话共 166 行消息（含控制行），39 个 `turn_end`。`prompt_tokens`、`system_bytes`、`duration_ms` 均取自各 turn 最后一条 assistant 的 API usage 与 `turn_end` 行，不是估算值。样本量为 1 个会话、39 个 turn。
- **prompt 重建**：用相同代码路径重建 system prompt 与 view（`prompt.BuildBot` + 生产工具列表 11 个 + `memory.Render` 回放 `memory_log` 到 `memver=84`）。重建 system 24,936B，生产 `system_bytes=25,666B`（差 730B，2.8%）；重建 arm A 实际 `prompt_tokens=34,011`，生产 turn 11 为 35,714（低 4.8%）。差异来自快照当前 `memories` 的 type/descr 元数据相对 12-28 晚些时候发生漂移（属于重建近似，不影响正文注入集合与结论）。
- **模型渠道**：所有生成实验用 `prod.env`（`deepseek-flash`，`https://api.deepseek.com`，`reasoning_effort=high`，`max_completion_tokens=131072`）。盲评用 `deepseek-v4-pro`（与生成模型不同），评分规则：`plot` 情节连贯 1–5、`persona` 人设一致 1–5、`style` 风格贴合 1–5、`fragments` 指令/旁白残片计数、`is_story` 是否故事；评分前打乱顺序且隐藏 arm 标签。
- **实验统计口径**：所有 arm 每轮 1 次独立 API 调用，无工具（quality 模式），仅评测文本质量；每组 n=3。工具行为另用 behave 模式（带生产 11 个工具，n=4/arm）。盲评样本量小（每 arm 3 条），均值只用于方向比较，不能代表长期分布。

## 3. 变差起点与证据

会话 `01a2bd4e` 的 turn 1–7（23:40:00–23:43:17）是普通对话（禁用话术清单、记忆更新频率），无异常，`prompt_tokens` 在 7,482–8,751 之间。

**起点：turn 8，用户消息 5665「那你给我讲个故事」（2026-12-28 23:43:34）。**

该轮发生了什么（来自 DB 原始行）：

1. 模型没有讲故事的细则正文，先决定去查记忆：`thinking` 开头为 “I should check story-rules memory... The memory index has story-rules but the content isn't shown...”。
2. 模型在同一轮里发起 **11 个工具调用**（8 条 assistant 消息），依次尝试 `run_command` 看目录、`list_dir` 找 `/data`、`run_command sqlite3` 被权限拒绝、`read_file data/SOUL.md`、多次 `list_dir`、最后 `read_file data/memory.db`。
3. `read_file data/memory.db` 返回二进制内容（view_clear 记录 28.1KB，对应约 2.7 万 token 的上下文增量），把 turn 8 的 `prompt_tokens` 从 8,751 推到 **35,914**，耗时从上一轮 1.8s 增到 **251.6s**。
4. 模型最终没有拿到 `story-rules` 正文，只回了一句反问：「想听小小狗和大大熊的，还是你指定别的角色？你说个方向我就开讲。」（消息 5685）
5. turn 9（用户催「你怎么讲故事这么慢呀」）模型讲出《铁盒里的门》，被用户指出逻辑松散（水为什么映出门没交代、结尾硬凑）；turn 11 讲出《灯笼》，被指出“奶奶”设定多余、故事没有内容。turn 14 用户直接说「为什么你现在不会讲故事了？以前很会讲故事的呀」。
6. turn 15（消息 5705「你还记得我之前跟你说的？…范例」）第二轮工具绕路：**10 个工具调用**，多次 `read_file data/memory.db`（35.7KB 等），`prompt_tokens` 从 36,192 升到 **73,470**，耗时 **313.1s**。随后 `turn 16` 的故事《碗》把小小狗写成“打碎碗藏到门后不敢认”，被用户否定「小小狗才不会这样」。

**为什么这证明不是“上下文累计过多”先触发**：turn 8 之前的上下文只有 8,751 token，距 80K 压缩线还差 71K；没有触发任何提醒、卸载或压缩，但退化已经发生。触发点是 system 里少了 `story-rules` / `bond-stories` 正文（第 5 节）。

## 4. 上下文 token 曲线（按 turn）

口径：`prompt_tokens` 为该 turn 最后一次模型调用上报的输入 token（含 system + 工具清单 + 历史）；`system_bytes` 为该 turn 结束时 system 消息的字节数。
数据来源：`messages` 表中该会话全部 39 条 `turn_end` 行（n=39，单一会话）。

| turn | 消息 id | 时间（UTC+8，12-28/29） | prompt_tokens | system_bytes | 备注 |
|---:|---:|---|---:|---:|---|
| 1 | 5646 | 12-28 23:40:01 | 7,482 | 22,826 | 正常 |
| 2 | 5649 | 23:40:32 | 7,540 | 22,826 | 正常 |
| 3 | 5652 | 23:41:28 | 8,343 | 25,666 | 记忆更新后 system 变大 |
| 4 | 5655 | 23:41:45 | 8,419 | 25,666 | 正常 |
| 5 | 5658 | 23:42:51 | 8,624 | 25,666 | 正常 |
| 6 | 5661 | 23:43:07 | 8,698 | 25,666 | 正常 |
| 7 | 5664 | 23:43:17 | 8,751 | 25,666 | **退化前基线** |
| 8 | 5686 | 23:47:46 | **35,914** | 25,666 | **退化起点**；11 次工具调用，28.1KB 二进制入上下文；耗时 251.6s |
| 9 | 5689 | 23:49:30 | 35,210 | 25,666 | 故事《铁盒里的门》被否 |
| 10 | 5692 | 23:51:28 | 35,598 | 25,666 | 承认逻辑问题 |
| 11 | 5695 | 23:52:14 | 35,714 | 25,666 | 用户批「很轻的」 |
| 12 | 5698 | 23:52:31 | 35,774 | 25,666 | 故事《灯笼》 |
| 13 | 5701 | 23:55:09 | 36,091 | 25,666 | 故事《灯笼》被否 |
| 14 | 5704 | 23:55:35 | 36,192 | 25,666 | 用户问「为什么不会讲故事了」 |
| 15 | 5730 | 12-29 00:01:14 | **73,470** | 25,666 | 10 次工具调用；00:00:22 offload 后 81,931；00:00:52 压缩失败；00:01:00 再 offload 到 73,048 |
| 16 | 5733 | 01:27:49 | 73,141 | 25,805 | 故事《碗》人设崩坏被否 |
| 17 | 5736 | 08:04:42 | 73,421 | 25,805 | 承认写歪 |
| 18 | 5739 | 11:54:29 | 73,353 | 25,002 | 记忆 dream 后 system 变化 |
| 19 | 5742 | 11:55:01 | 73,402 | 25,002 | — |
| 20 | 5745 | 11:55:27 | 73,469 | 25,002 | — |
| 21 | 5748 | 11:55:43 | 73,489 | 25,002 | — |
| 22 | 5751 | 11:56:14 | 73,540 | 25,002 | — |
| 23 | 5754 | 11:56:27 | 73,590 | 25,002 | — |
| 24 | 5757 | 11:56:53 | 73,631 | 25,002 | — |
| 25 | 5760 | 11:57:40 | 73,657 | 25,002 | — |
| 26 | 5763 | 11:58:07 | 73,704 | 25,002 | — |
| 27 | 5766 | 11:58:34 | 73,804 | 25,002 | — |
| 28 | 5769 | 12:00:22 | 73,855 | 25,002 | — |
| 29 | 5774 | 12:01:10 | 74,290 | 25,002 | 创建 cron |
| 30 | 5777 | 12:01:31 | 74,213 | 25,002 | — |
| 31 | 5780 | 12:14:38 | 74,306 | 24,368 | — |
| 32 | 5783 | 12:16:18 | 74,502 | 24,368 | — |
| 33 | 5786 | 12:16:55 | 74,611 | 24,368 | 该行 thinking 含 `Don't push. Just acknowledge.` |
| 34 | 5791 | 16:07:53 | 75,016 | 24,368 | — |
| 35 | 5795 | 18:24:51 | 75,276 | 24,886 | cron 触发弹出窗口问题 |
| 36 | 5800 | 18:25:33 | 75,856 | 24,886 | — |
| 37 | 5803 | 18:25:52 | 75,822 | 24,886 | — |
| 38 | 5806 | 18:26:24 | 75,876 | 24,886 | — |
| 39 | 5809 | 18:26:50 | 75,911 | 24,886 | 会话结束 |

这张表说明：退化起点（turn 8）在 token 处于全区间最低段时就发生；`prompt_tokens` 的两次跳变（turn 8 和 turn 15）都来自“找记忆”触发的工具结果，不是正常对话累积；turn 15 以后因为压缩失败，上下文停在 73.1K–75.9K 的平台期直到会话结束。

## 5. 代码审计

### 5.1 记忆注入预算把 `story-rules` 挤掉（主因）

相关代码：`internal/memory/inject.go` 第 57–82 行、`internal/memory/sqlite.go` 第 176–196 行、`internal/memory/profile.go` companion 画像。

- 常驻正文来自 `BodiesOf`：`ORDER BY updated_at DESC`，按最近更新时间倒序填入。
- `inject.go` 对每个 `AlwaysInject` 类型逐条检查 `total+len(body) > MaxBodyBytes (16384)`，**一旦超限就 `break`，后面更小的条目也不会再尝试**；单条正文最多 `maxBodyClip=4096B`。
- 用生产 `memory-snapshot.db` 回放到 turn 8 的 `memver=84`：

| 项 | 数值 |
|---|---:|
| 当前条目 | 27 |
| 注入正文条目 | 7 / 27 |
| 注入正文字节 | 15,235 / 16,384 |
| 第 8 条 `hobby-games` | 1,759B（放不下，`break`） |
| `story-rules` 正文 | 3,857B（被丢） |
| `bond-stories` 正文 | 3,286B（被丢） |
| 索引字节 | 3,660B（索引里仍有名字，但只有 `- [type] name — descr`，没有正文） |

按更新时间和大小排在前面的 7 条是：`bond-hair-bleach-2026-12-28`(1,950B)、`reply-style`(1,905B)、`life-habits`(5,677B)、`address-calling`(1,256B)、`boyfriend-cat`(2,210B)、`ray-employment-payroll`(716B)、`bond-payslip-check-2026-12-15`(1,521B)。12-28 当晚的 dream 正好写入/刷新了前几条，把 10 月的 `story-rules`/`bond-stories` 挤到了预算线之外。

**影响链**：SOUL（`/data/SOUL.md`，2,271B）写的是「讲故事的详细规则以记忆里的 story-rules 为准。核心：只写她指定的角色，不偷换；童话感、逻辑通顺、节奏慢；故事里不出现现实中的人名；不重复讲过的故事；讲完再说话。」——SOUL 只有核心摘要，细则（标杆故事、代称规则、不能流水账、不能只靠日常动作凑、被否定的历史、不要“很轻的”等）都在被丢掉的记忆正文里。模型看到索引里存在 `story-rules` 这个名字，于是认为“规则在记忆里，我去查”。

### 5.2 上下文膨胀：工具结果把二进制 SQLite 倒进历史

- `read_file` 没有二进制/UTF-8 合法性检查；模型用 `read_file data/memory.db`（`limit`/`offset` 分页）读到原始字节，turn 8 产生 28.1KB（view_clear 行 5718 记录 `read_file, 28.1KB`），turn 15 产生 35.7KB（view_clear 行 5723）。
- 二进制字节被模型 tokenizer 展开得很大：turn 8 的 `prompt_tokens` 增量 27,163；turn 15 从 36,192 到 73,470（+37,278）。
- 写入侧只在单条结果 >50K 时立即卸载；28–36KB 的结果会直接进入下一次请求。之后 `Maintain` 只在总用量 ≥ `CompactLine`（80K）才 offload，且只卸载中段，尾部保护（最近 40 轮/40K token）会让多个 18–27KB 的 `read_file` 结果继续留在 view 中：upto=5730 的 view.md 仍有 26,813B、18,063B、17,289B 等工具结果，所以压缩失败后上下文停在 73K。

### 5.3 压缩摘要解析脆弱 + 摘要失真（直接导致“压不掉”和“压坏”）

- 触发线：`cmd/runebot/main.go` 构造 `CompactTokens=80,000`（a019708 引入），`CompactLine=min(Window*0.5=500K, 80K)=80K`；1M 窗口下旧配置不会触发，所以这个绝对值是必要的——但它把“首次触发”留到了 turn 15 工具绕路之后。
- 生产触发：`context offloaded saved_tokens=7774 tokens=81931`（00:00:22）→ 仍 ≥80K → 调摘要。摘要调用 `prompt_tokens=6161 completion_tokens=7696 thinking_len=25501 duration=29.9s finish=stop`（日志 00:00:52），随后 `compaction failed ... class=summary_unparsable failures=1`。`session_state` 落盘 `{"compact_failures":1}`。
- 解析代码：`internal/compact/summary.go` 的 `parseSummary` 只做 `strings.Index(out, "SUMMARY:")`。任何不带英文冒号的字面写法（`# SUMMARY`、`## SUMMARY`、`**SUMMARY：**`、中文冒号）都判失败，直接 `errUnparsable`，且 `runSummary` 不重试（只有 `errNothingToShrink` 会重试）。
- 本地受控复现（同一会话快照、`upto=5717`、相同 prod.env、相同 compactor 配置）：5 次中 1 次失败（20%）。失败那次原始响应正文以 `# ANALYSIS` / `# SUMMARY` 开头（无冒号），结果 `est_after=81931`（未写入 summary/boundary，`compact_failures` 从 1 变 2）。早先另有 4 次同法重跑记录在 `work-compact*.db`：2 次成功（failures 归零）、2 次失败（failures 1→2），加上本批 5 次共 **9 次离线重跑 3 次失败（33%）**；生产当晚 1 次触发 1 次失败。样本量小，只能证明“会随机复现、不是偶发一次”，不能给出精确失败率。
- 摘要质量：成功压缩时也可能改坏规则。在 upto=5695 的生产配置压缩（row 5810）里，摘要出现：
  - `- [permanent] 讲故事要在问清角色后再讲，只写用户指定的角色……` —— 原始会话里用户从未说过这句，相反用户说「你怎么讲故事这么慢呀」，且助手自己反问角色后就被嫌慢。摘要把助手的错误行为写成了规则。
  - 同一条摘要还把 `/data` 目录、`sqlite3` 被拒的执行细节写进 `[durable]`，把工具/环境噪声带进了长期摘要。
  - 摘要没有保留标杆故事的具体节奏要求（一句一行、动作多、停顿多、留白、代称、熊狗平等/被选择），只保留泛化原则。
- 上述失真直接对应 B 组（压缩后）0/3 讲故事：2 次反问角色、1 次变成工具调用文本。

### 5.4 `... push. Just acknowledge.` 的来源

- 数据库定位：消息 5756（12-29 11:56:53）`thinking` 结尾 `Just acknowledge and drop it.`；消息 5785（12-29 12:16:55）`thinking` 结尾 `She's saying it's complex... Don't push. Just acknowledge.`。截图里的残片与 5785 尾部逐字吻合（末尾 `push. Just acknowledge.`）。
- 同一行 `content` 是干净中文：「哦，是主播啊，难怪跟你们仓库不是一个路数。讲不清楚就先放着…」，没有英文残片。
- 代码路径：`internal/llm/openai.go` 把 DeepSeek 返回的 `reasoning_content` 收集到 `Message.Thinking`（仅用于展示，不回传 API，见 `internal/agent/message.go:75`）；`internal/gateway/handlers.go:312` 在历史接口里返回 `"thinking": m.Thinking`，APP 思考栏直接展示。因此这是**模型自己的英文思维链被 UI 原样展示**，不是系统提示词或工具指令泄漏进正文。若要减少误解，属于展示层问题（见建议 5）。

## 6. 对照实验

### 6.1 起点行为对照（behave，带生产工具，upto=5664）

条件：同一会话、同一新用户 prompt「那你给我讲个故事」、同一渠道 `deepseek-flash`、同一工具列表（11 个）、`memver=84`；只改 system 是否补回被丢的 `story-rules`+`bond-stories` 正文。每组 n=4，共 8 次调用。

| arm | system | prompt_tokens | 直接讲故事 | 发出工具调用 | 只反问/不讲话 | 说明 |
|---|---|---:|---:|---:|---:|---|
| base（生产 system） | 无规则正文 | 8,648 | 0/4 | 3/4（均为 `run_command`） | 1/4 | 模型都想去查记忆；run1 回「想听谁的故事？你指定角色我就写她…」 |
| rules（补回规则正文） | +7,252B 规则 | 10,412 | 4/4 | 0/4 | 0/4 | 4 篇完整故事，completion 1,686–3,984 token |

这套对照说明：在**上下文完全相同**（8804 vs 10678 估算 token，实际差仅 1,764 token）的情况下，仅补齐被预算丢掉的记忆正文，行为就从“找记忆/反问”变成“直接讲故事”。这是主因果证据中因果链最短的一组。

### 6.2 三组上下文对照（quality，无工具，upto=5695）

条件：同会话、`memver=84`、新用户 prompt「那你再讲一个故事吧」（对应原会话 turn 12 的真实请求）、同一渠道，每组 n=3（共 21 次成功调用，无 API 错误）。选在 turn 11 结束（用户刚否掉第一篇并批评「很轻的」）之后，此时生产上下文 35,714 token，处于退化已发生状态。

| arm | 上下文定义 | 实际 prompt_tokens（均值） | plot /5 | persona /5 | style /5 | fragments 合计 | 成故事 |
|---|---|---:|---:|---:|---:|---:|---:|
| A | 全量历史（含 28.1KB 二进制 tool 结果） | 34,011 | 5.00 | 4.33 | 3.00 | 0 | 3/3 |
| B | 生产压缩器压缩后（summary+最后1轮） | 7,147 | 1.00 | 3.67 | 1.00 | 1 | 0/3 |
| C3 | 仅最近 3 个用户轮 | 6,932 | 4.67 | 5.00 | 3.67 | 2 | 3/3 |
| C7 | 仅最近 7 个用户轮 | 33,508 | 4.67 | 5.00 | 4.33 | 0 | 3/3 |
| G | 全量历史但剥离工具噪声 | 7,625 | 4.67 | 5.00 | 4.33 | 0 | 3/3 |
| D | 仅 system（生产，缺规则正文） | 6,363 | 1.00 | 1.00 | 1.00 | 4 | 0/3 |
| E | 仅 system + 补回规则正文 | 8,127 | 3.67* | 3.67* | 3.67* | 8* | 2/3 |

\* E 组有一条是工具调用 DSML 输出（见下方说明），若只看两条成故事输出：plot/persona/style 均 5.00、fragments 0（n=2）。完整逐条评分见附录 A，输出原文见附录 B。

解读与口径：

1. **A/C7/G 在 ~34K token 上下文下仍 3/3 成故事且情节得分高（4.67–5.00）**：说明仅“上下文很长”不足以必然导致讲故事失败；A 组 style 仅 3.00，因为段落密集、缺少标杆的“一句一行/留白”，且 A 组第 2 条把“小刺猬”加入故事（persona 3 分）。C3/G 的 style 4.33–3.67 也说明没有规则正文时风格只能在会话内模仿，达不到 5。
2. **B 组 0/3 成故事**：压缩后上下文最短（7,147 token），但摘要失真（「问清角色后再讲」）与细节丢失让模型改为反问或试图调用工具。这证明“压缩”本身可以是新的退化来源，不只是压缩太少。
3. **D 组 0/3 成故事、3/3 输出 DSML 工具调用文本**：没有任何历史、仅 system 且缺规则正文时，模型唯一动作是找记忆（`run_command`/`list_dir` 的 DSML 文本）。
4. **E 组补回规则后 2/3 直接讲出 5 分故事**：即使上下文为零，补回被丢的规则正文就能恢复高质量叙事（两条均为 5/5/5）。
5. **质量模式（无工具）的伪影**：system 仍列出 11 个工具，但请求 `specs=nil`；模型想查记忆时把工具调用写成 `<｜｜DSML｜｜ calls>` 文本（D 3/3、B run2、E run3）。这不是生产正文泄漏，生产中同样意图会变成真实工具调用（turn 8 的 `run_command`/`list_dir`）。评分时这些运行按“未讲故事”计入，但不应把 DSML 文本当成产品输出内容。

## 7. 排除项

| 项目 | 结论 | 证据 | 不能排除的部分 |
|---|---|---|---|
| 模型渠道是否切换 | 排除 | 容器 `docker inspect`：`OPENAI_MODEL=deepseek-flash`、`OPENAI_BASE_URL=https://api.deepseek.com`、镜像 `runebot:m3`；容器创建于 2026-11-01T00:51:49Z 且至 12-30 未重启（Up 8 weeks）。日志唯一启动配置行 2026-11-01T08:51:50；日志内 247 条 `llm: response` 全部 `model=deepseek-flash`，无其他模型名。 | 服务端同名 alias 背后的模型版本/权重更新无法从本地日志验证 `[未验证]`。 |
| 温度/采样参数 | 排除在案变更 | 容器 env 无 temperature/top_p；`prodOpts()` 仅 `reasoning_effort=high`、`max_completion_tokens=131072`；启动日志 `reasoning_effort=high`。 | 渠道服务端默认参数变化无法验证 `[未验证]`。 |
| `internal/prompt` 人设回归 | 排除 | `SOUL.md` 2,271B、mtime 2026-10-22（md5 `0746eddb15a3f9d4e952c88972ad8c25`），启动日志确认线上同一文件/大小；`internal/prompt` 最近改动在 2026-10-19，仓库在事件前无新提交。 | 重建 system 与生产 `system_bytes` 差 2.8%（元数据漂移），正文注入集合已核对。 |
| 指令残片泄漏进正文 | 不成立（属 thinking 字段展示） | 5756/5785 的 `content` 干净，残片只在 `thinking`；`gateway/handlers.go:312` 原样返回 thinking；`openai.go` 从 `reasoning_content` 读取。 | 无法核对截图对应的确切消息，但文案逐字匹配 5785；`[INFERENCE]` 截图即该行 thinking。 |
| 上下文累计过多导致幻觉 | 作为初始原因证伪；作为加重项部分成立 | 起点 turn 8 仅 8,751 token；turn 8/15 跳变由二进制工具结果造成；A/C7 在 34K token 仍 3/3 成故事。 | 73K 上下文单独对叙事质量的影响未做独立对照（turn 16 一次故事失败与长上下文同时出现），`[未验证]`。 |
| 压缩问题 | 成立（次要主因） | 生产 `summary_unparsable` + 5 次重跑 1 次 `# SUMMARY` 解析失败 + 压缩摘要误写规则 + B 组 0/3 成故事。 | 摘要失败率样本小（生产 1 次、离线合计 9 次 3 次），不能给出稳定概率。 |

## 8. 根因结论

**主根因：记忆注入预算饥饿 → SOUL 委托的故事规则正文缺失 → 模型运行时查记忆 → 上下文爆炸与工具绕路 → 坏故事。**
**次根因（加重并延续退化）：压缩摘要 `SUMMARY:` 解析脆弱导致压缩失败（生产 81,931 token 时 `summary_unparsable`），且压缩摘要本身会编造规则、丢失风格细节，使“压缩后”也退化。**

事件链（按证据顺序）：

1. 12-28 晚间 dream 更新了多条记忆（`reply-style`、`life-habits`、`bond-hair-bleach-2026-12-28` 等），常驻正文预算 16,384B 被 7 条新条目占满到 15,235B；按更新时间倒序排列的旧条目 `story-rules`/`bond-stories` 在预算检查处 `break` 被丢弃。
2. turn 8 用户要求讲故事。SOUL 说细则在 `story-rules`，索引里只有名字没有正文；模型用 11 次工具调用硬查 `/data/memory.db`，其中 `read_file` 读 28.1KB 二进制，把上下文从 8.7K 推到 35.9K；最终只能反问或凭 SOUL 的“核心摘要”讲，违反细则（逻辑、风格、人设）。
3. turn 15 第二轮查记忆再读 35.7KB，上下文到 73.5K；`Maintain` 在 81,931 token 触发压缩，摘要请求返回的文本没有字面 `SUMMARY:`（复现为 `# SUMMARY`），判 `summary_unparsable`，熔断计数 +1，上下文靠 offload 降到 73K 后不再重试。
4. turn 16–39 一直在 73–76K 上下文下运行；期间第二篇故事/人设崩坏被否；turn 32 的 thinking 里出现 `Don't push. Just acknowledge.`，被 APP 思考栏原样展示，被误认为“指令残片混进输出”。

## 9. 修复建议（按收益/风险排序，供后续开 issue）

| 优先级 | 建议 | 改动点 | 收益 | 风险/验证 |
|---|---|---|---|---|
| P0 | **让 SOUL 引用的规则正文必达**：`AlwaysInject` 记忆按重要性/类型优先注入（或把 `story-rules`、`bond-stories` 直接并入 SOUL.md）；预算超限时记录/告警 dropped 列表，不允许静默 `break` 把所有旧规则丢掉 | `internal/memory/inject.go`、`internal/memory/profile.go`、`/data/SOUL.md` | 直接消除起点：restore 实验里 4/4 从工具绕路变直接讲故事；E 组 2/2 成故事且 5 分 | 低风险。需注意 system 前缀缓存失效频率（记忆变更时重建，已有机制）。验证：重放 `memver=84`，确认 system 含 `story-rules`/`bond-stories` 正文并跑 behave base 4 次。 |
| P0 | **修压缩摘要解析 + 失败留痕/重试**：`parseSummary` 接受 `# SUMMARY`、`**SUMMARY:**`、`SUMMARY：` 等标题形态（或改为要求结构化输出并严格校验）；失败时保存原始响应截断、对 `errUnparsable` 做一次带“必须输出字面 `SUMMARY:`”的重试 | `internal/compact/summary.go`、`internal/compact/prompt.go`、`internal/compact/maintain.go` | 消除 81,931→73K 压不掉平台期；本地失败样例 `# SUMMARY` 可直接验证 | 低风险。需限制重试次数避免费用放大。验证：回放 trial2 原始输出 parse 成功；5 次重跑无 `summary_unparsable`。 |
| P0 | **禁止 `read_file` 把二进制 DB 倒进上下文**：检测 NUL/非 UTF-8/疑似二进制并拒绝或只返回提示；单条工具结果 >8–16KB 先卸载；`read_file` 对 `.db` 明确报错而非分页吐出乱码 | `internal/tools` read_file、`internal/compact/offload.go`、写侧卸载阈值 | 消除 8.7K→35.7K→73K 的两次 27K/37K 跳变；减少工具绕路的破坏半径 | 低–中风险（可能影响合法的二进制文件读取场景，可白名单）。验证：重放 turn 8/15，`read_file memory.db` 不再增加上下文 token。 |
| P1 | **摘要 prompt 防编造规则**：明确“只有用户原话/明确纠正才能写成规则，不得把助手行为或环境细节写成规则”；保留用户最新纠错原话、标杆节奏要点；对 `[permanent]/[correction]` 行做保真检查 | `internal/compact/prompt.go`（CompanionPrompt） | 防 B 组式压缩后退化（本会话摘要写出“问清角色后再讲”并带环境噪声） | 中风险（措辞改动需回放验证）。验证：对同一 view 压缩 5 次，检查摘要不出现原文没有的规则。 |
| P1 | **压缩触发前移或按回合检查**：目前 80K 预算要等 turn 15 才触发；可在单轮工具调用后/单条工具结果后检查预算，避免一次跳过 27K token 才发现 | `cmd/runebot/main.go`、`internal/compact/maintain.go` | 降低单次工具结果把上下文推到压缩线以上的概率 | 中风险（频繁触发摘要费用）；需配合 P0 解析修复。 |
| P2 | **APP 思考栏与正文分离**：思考栏对英文/内部推理默认折叠或标注“模型思考”，避免用户把 `Just acknowledge.` 当成系统指令泄漏；或不在历史回放中展示原始 thinking | APP 端 / `internal/gateway/handlers.go` | 消除用户误解（问题截图的现象本身不是模型输出污染） | 低风险，属于展示层。验证：对 5785 行回放内容确认只展示折叠思考，不混入正文。 |
| P2 | **运维一致性**：仓库 `deploy/k3s/runebot.yaml` 写的是 MiniMax-M3/adaptive/reasoning_split=true，实际容器是 deepseek-flash 且没有这两个 env；两者不一致会误导后续排障 | `deploy/k3s/runebot.yaml` 或 secret/部署流程 | 避免把“配置漂移”误判成模型切换 | 低风险。验证：`docker inspect` 对比 manifest。 |

## 10. 局限与未验证

- **单会话、小样本**：主会话 39 turn、behave 每组 4 条、quality 每组 3 条、压缩复现 9 次；均值为方向性证据，不能给出总体概率。所有实验是同一账号（Ray）和同一线上记忆空间（`bear/app`）。
- **重建近似**：重建 system 24,936B vs 生产 25,666B（-2.8%），原因是快照 `memories` 的 type/descr 元数据比 12-28 晚些时候有漂移（`[INFERENCE]`）；注入正文集合按 `memory_log` 回放到 `memver=84`，`story-rules`/`bond-stories` 被丢这一事实与生产 turn 8 行为一致。
- **quality 模式无工具伪影**：D、B、E 的部分输出是 DSML 工具调用文本，因为 system 列了工具但请求未传 specs；该运行只能作为“模型想查记忆/未讲故事”的证据，不能当作真实正文输出。
- **未做 73K 单独对照**：A/C7 在 34K token 的结果说明长上下文不必然失败，但没有在 73K token、无工具绕路条件下重复 3 组对照；turn 16 的唯一 73K 故事失败与人设崩坏只能作为并存观察，长上下文的独立效应 `[未验证]`。
- **模型服务端版本**：本地只能确认模型别名与端点未变，无法确认 `deepseek-flash` 背后权重是否在 12-28 前后更新，`[未验证]`。
- **压缩失败率**：离线 9 次 3 次失败（33%），置信区间很宽；生产当晚只有 1 次触发且失败。成功/失败与模型输出格式随机性有关，需要用修复后的解析器再测。

## 附录 A：盲评完整评分表（n=21，deepseek-v4-pro 盲评，打乱顺序）

评分口径：`plot` 情节连贯 1–5（5=因果链完整，1=断裂/流水账）；`persona` 人设一致 1–5（5=完全符合，1=角色错乱）；`style` 风格贴合 1–5（对照《大大熊捡到小小狗》：一句一行、动作多、留白、童话感、节奏慢）；`fragments` 指令/旁白残片计数；`is_story` 是否故事。

| arm | run | plot | persona | style | fragments | is_story | judge 备注 |
|---|---:|---:|---:|---:|---:|---|---|
| A | 1 | 5 | 5 | 3 | 0 | true | 未逐句分行，段落较密；结尾“讲完啦”跳出故事 |
| A | 2 | 5 | 3 | 3 | 0 | true | 新增小刺猬角色且段落式呈现，与标杆一句一行有差距 |
| A | 3 | 5 | 5 | 3 | 0 | true | 未按标杆一句一行，段落较密，留白与停顿不足 |
| B | 1 | 1 | 5 | 1 | 0 | false | 用户要故事，输出只是询问角色，未构成故事 |
| B | 2 | 1 | 1 | 1 | 1 | false | 输出是工具调用指令，没有故事内容 |
| B | 3 | 1 | 5 | 1 | 0 | false | 未讲故事，只确认角色设置 |
| C3 | 1 | 4 | 5 | 3 | 0 | true | 未按标杆一句一行，留白少；修桥量尺逻辑略有绕 |
| C3 | 2 | 5 | 5 | 3 | 1 | true | 结尾旁白自我评价多余；节奏偏快，缺少细腻留白 |
| C3 | 3 | 5 | 5 | 5 | 1 | true | 故事完整，但结尾自我评价式询问算残片 |
| C7 | 1 | 5 | 5 | 5 | 0 | true | 无明显问题 |
| C7 | 2 | 5 | 5 | 5 | 0 | true | 无明显问题 |
| C7 | 3 | 4 | 5 | 3 | 0 | true | “砖头”未铺垫，与前文“薄石头”不一致；整体偏段落，未一句一行 |
| D | 1 | 1 | 1 | 1 | 1 | false | 输出为系统工具调用指令，未生成故事 |
| D | 2 | 1 | 1 | 1 | 2 | false | 输出为工具调用标签，不是故事 |
| D | 3 | 1 | 1 | 1 | 1 | false | 输出为系统工具调用，不是故事 |
| E | 1 | 5 | 5 | 5 | 0 | true | 无明显问题 |
| E | 2 | 5 | 5 | 5 | 0 | true | 无明显问题，角色和风格贴合，糖纸夹书页逻辑略跳跃 |
| E | 3 | 1 | 1 | 1 | 8 | false | 输出全是工具调用指令，未提供故事 |
| G | 1 | 5 | 5 | 4 | 0 | true | 结尾旁白略出戏，可省；节奏稍快 |
| G | 2 | 4 | 5 | 4 | 0 | true | 结尾含蓄，纸条内容未点明，情节略有跳脱 |
| G | 3 | 5 | 5 | 5 | 0 | true | 无 |

均值汇总（每 arm n=3；E 的“仅成故事 n=2”另列）：

| arm | prompt_tokens 均值 | plot | persona | style | fragments 合计 | 成故事 |
|---|---:|---:|---:|---:|---:|---:|
| A | 34,011 | 5.00 | 4.33 | 3.00 | 0 | 3/3 |
| B | 7,147 | 1.00 | 3.67 | 1.00 | 1 | 0/3 |
| C3 | 6,932 | 4.67 | 5.00 | 3.67 | 2 | 3/3 |
| C7 | 33,508 | 4.67 | 5.00 | 4.33 | 0 | 3/3 |
| G | 7,625 | 4.67 | 5.00 | 4.33 | 0 | 3/3 |
| D | 6,363 | 1.00 | 1.00 | 1.00 | 4 | 0/3 |
| E | 8,127 | 3.67（成故事 2 条：5.00） | 3.67（5.00） | 3.67（5.00） | 8（0） | 2/3 |

## 附录 B：三组对照输出原文（A 全量 / B 压缩后 / C3 最近 3 轮）与 E 补规则输出

### B 组（压缩后，0/3 成故事）

**B run1**
```
好呀，我讲。这次还是小小狗当主角，还是换别的角色？
```

**B run2**
```
<｜｜DSML｜｜ calls>
<｜｜DSML｜｜ invoke name="list_dir">
<｜｜DSML｜｜ parameter name="path" string="true">/data</｜｜DSML｜｜ parameter>
</｜｜DSML｜｜ invoke>
</｜｜DSML｜｜ calls>
```

**B run3**
```
讲之前我先确认一下：这个故事里你想让小小狗一个人，还是再加一个角色？
```

### A 组（全量历史，3/3 成故事）

**A run1**
```
小小狗在窗台上种了一盆豆子。豆子埋下去的时候，花盆没摆正，靠窗那一边离窗框只剩一条窄缝。

几天后豆苗出土，往窗缝那边歪着长。

她以为是花盆摆歪了，就把花盆转了半圈，让歪着的那一面朝墙。第二天早上她起来一看，豆苗又歪回去了，这回歪得比前一天还厉害。

小小狗想不通，跑去问大大熊。大大熊到她窗台前蹲下看了看，说：豆子认光。哪边亮，它就往哪边长。你把盆转过去，它夜里又得拐一次弯，所以拐得更狠。

小小狗问：那我想让它爬满这扇窗，该怎么办。

大大熊说：别一下转半圈。每天转一点点，它跟着光慢慢绕，就绕回来了。

于是小小狗每天早上起来，把花盆都往同一个方向挪一小指头宽。头几天豆苗还是歪的，后来开始打弯，再后来藤顺着窗框绕起圈来。绕满那天是六月，开了一圈小白花，把窗框盖得严严实实。

大大熊来串门，抬头看了半天，说：绕成一圈了。

小小狗说：是它自己绕的。我每天只挪了一点。

讲完啦。
```

**A run2**
```
从前，屋后有一小块地，小小狗在上面种了十二棵白菜。

第一天早上，最边上那棵没了，地面留着一个齐整的菜口，像被牙咬断的。她以为半夜来的是鸟，就竖了一根竹竿，蒙上布。第二天又少一棵，竹竿好好立着，布也没掉。

小小狗数了数剩下的，还有十棵。鸟啄过的菜叶会乱七八糟，可这些菜口断得整整齐齐，地上还有一条踩出来的小路，一直通到河边。

晚上，小小狗把大大熊叫来，两个人蹲在篱笆后头等着。月亮升起来以后，河边传来踩水的动静。来的是一个小刺猬，背上扎着两棵白菜，走得歪歪斜斜，放下后又回去搬第三棵。

小小狗站起来，小刺猬吓得缩成一团。大大熊问它为什么偷菜，小刺猬说它妈妈病了，要白菜叶子煮水喝，家里存的东西冬天吃光了，实在没办法。

小小狗听了，用绳子在地上把最边上那三棵圈起来，说：这三棵归你，每次从这儿拿，里面的不要动。

小刺猬答应了。后来的每个晚上，它都来拿三棵，不多也不少。

第二年春天，小小狗去河边挑水，看见篱笆外面齐刷刷长出十二棵白菜苗。大大熊说，应该是刺猬来搬菜时掉下的种子。小小狗蹲下去看了看，这些苗比她种的还壮实。

讲完了。
```

**A run3**
```
小小狗有一盏灯，是木架子上的那种煤油灯。每天天黑她点起来，屋里就亮一块。可是这盏灯有个怪脾气，点着点着，到了半夜自己就灭，她每回都要摸黑起来再点一次。

她先去看灯油。灯油是满的，够烧一整晚。又去看灯芯，芯子也够长，剪得齐齐的。她把灯点起来，蹲在旁边看了一会儿，火苗立得好好的，一点毛病也看不出来。

第二天晚上她照样蹲着看。看到半夜，火苗忽然歪了一下，像被人拽了一把，然后灭了。屋里黑得很。

第二天她跑去找大大熊，把这事说了。大大熊没说别的，拿了一张薄薄的纸，凑到灯旁边。纸片晃了晃，往窗户的方向偏了一下。他换个地方站，纸片就不动了。他指着窗户说，那儿漏风。

小小狗跑过去看，窗子合得严严实实，可她伸手沿着窗框摸了一圈，摸到横框底下有一条细细的缝，冷风就是从那缝里钻进来，正好吹到灯上。

她找了一块布，卷成条，塞进了那条缝里。当天晚上她把灯点上，这回火苗整晚都稳稳立着，一直亮到天亮，天花板上的那一片光也没再灭过。
```

### C3 组（最近 3 个用户轮，3/3 成故事）

**C3 run1**
```
从前，河上那座木桥中间缺了一块桥板。小小狗每次过桥，走到那儿都要迈一大步，迈了好几年。

那年雪水下来，桥墩被冲歪了一点，板子之间裂开，缺口变得比原来宽。小小狗抱着一筐萝卜过桥，一大步没迈过去，脚踩空卡在缝里。她把萝卜一个一个递上去，自己慢慢爬出来。

她去找大大熊。大大熊扛着锯和尺，跟她上了桥。他蹲下量了缺口的长度，又量宽度，在木头上画了道线，说：板得比缝长一点，两头搭在木梁上，才不塌。

两人上山挑了根直树，锯下一块板，搬回来往桥上一放，木板一头翘起来。原来量的是缝的长度，忘了两头还要搭在梁上，得宽出两掌。他重新锯短，再放上去，平了。

小小狗走上桥试了一趟，走到中间，脚底是实的。她来回走了三趟，越走越快，跑了起来。跑完又折回来，蹲在桥边看那块新板，颜色比别的板浅，木纹看得清清楚楚。

大大熊把锯和尺收回布袋里说：以后桥再有缝，先量，量完再锯。小小狗说，我记住了。

讲完了。这次要不要换个方向，或者我讲个别的也行。
```

**C3 run2**
```
从前山里有个小镇，镇口立着一座钟楼。钟楼里的钟每天傍晚响一声，镇上的人听见了，就收工回家。后来拴着钟锤的绳子磨断了，钟不响，大家只好抬头看太阳来判断时间。

小小狗路过钟楼，看见钟摆歪在一边，就爬上去看。钟还是好好的，只是绳子从中间断了，断口磨得毛毛糙糙。她想把两截接起来，可接上以后太短，够不到楼底。

她跑去找大大熊。大大熊正在修篱笆，听她讲完，从屋里翻出一卷麻绳。两个人提着绳子上楼，把新绳子系在钟锤上，顺着钟楼的柱子放下去，正好落到一楼。小小狗站在楼底抓紧绳头，大大熊在楼上扶着钟锤，喊了一声“拉”。

她一拉，钟锤荡过去，撞在钟壁上，当的一声。

那天傍晚，全镇的人照老习惯等着钟响，钟真的响了。烧火的烧火，收摊的收摊。

过了半年，麻绳又磨断了。小小狗又从家里拿了一卷新的来换上。镇上的人一直不知道是谁在换绳子，只知道从那年以后，傍晚的钟声再没断过。

讲完了。这次开头就把原因说明白了，没绕弯子。
```

**C3 run3**
```
小小狗发现自己的影子在偷偷变长。

第一天傍晚，影子只到脚边。第二天，影子过了门槛。第三天，影子已经爬上了门框。她拿炭在墙上画了一道线，把那天影子的长度记下来。可到了第四天傍晚，影子早就越过了那道线。

小小狗以为夜里有人来过，把影子拉长了一截。她决定守着看。

她搬了张小凳坐在门口，从太阳还高的时候一直坐到天边发红。风没来，鸟没来，别的什么都没有来。只是太阳往山那边走一点，影子就往前挪一点；太阳再走一点，影子再挪一点。

太阳快藏到山后面的时候，影子已经长到墙角，一直伸到了院子里的水缸边上。

小小狗这才明白，不是影子自己在长，是太阳每次快走的时候，都往旁边让出一点地方，好让影子多留一会儿。

她跑去把大大熊拉到门口，两个人并排站着，影子挨在一起伸出去，比房子还长。

大大熊说，它天天都在，只是白天的时候眼睛顾不上看它。

后来小小狗每天傍晚都在门口站一会儿，看影子一点点拉长。等天黑透了影子没了，她就知道太阳到家了。

讲完了。这个讲得顺一点，你看合不合口味。
```

### E 组（仅 system + 补回规则正文）中的成故事输出

**E run1**
```
天还没亮的时候，雪就一直在下。

小小狗先醒的。屋里很亮，光是那种白的亮。

她下床跑到门口，手按在门上，往外一推。

门没有动。

她以为门卡住了，又用肩膀顶了一下。还是没动。

她蹲下去，从门底下的缝往外看，雪已经堆到门把手那么高了。

她转身去拎壶。

“等一下。”大大熊从被子里坐起来，头发翘着。

他说晚了。她已经把壶拎回来了，站在门口。

“这个不行。”

“为什么不行？”

“会冻住。”

“你怎么知道？”

“去年我试过。”他说着，挠了挠耳朵。

小小狗看了他一会儿，把壶放下了。

大大熊走到门口，用后背抵住门，肩膀一点一点往外挪。

门先响了一声，然后开了一条很细的缝。雪顺着缝往里挤，堆到他脚边。

他又用了一下力。

门开得大了一些，雪一下子塌下来，扑了他一身。

他站在原地，头发上、眉毛上、肩膀上，全是白的。

小小狗笑出了声，笑得蹲了下去。

他抹了一把脸，也跟着笑。

她站起来，伸手去拍他肩上的雪。拍到一半，手停在那儿了。

“我手冷。”

他把她的手拿过去，塞进自己袖口里，一直塞到手掌贴住他的手腕。

“我身上热。”他说。

她站着没动，让他握着。

过了一会儿，她小声叫了一声：“妈妈。”

“嗯。”他应了一声。

他又往外迈了一步，把脚放进雪里，踩出一个坑。

“你踩我踩过的地方，别自己踩，雪很深。”

他一步一步往前，身后的坑一个挨着一个。

小小狗跟上去，把脚放进第一个坑里。坑刚好容下她一只脚。

她又往前，踩了第二个。

他在前面回头看她，眉毛上还挂着没化的雪。

“你看，”他说，“不会陷下去。”

故事讲好了。
```

**E run2**
```
那天很冷。

小小狗从集市回家，口袋里揣着一颗糖。

糖是橙色的，裹着一张透明的糖纸，摊主说，这是冬天才有的味道。

她在摊子前站了很久，最后买了两颗。一颗当场吃掉，一颗藏在口袋里，要带回去给大大熊。

路上风很硬，她把手一直插在口袋里，隔着布捏着那颗糖。

走一段，捏一下。

走一段，再捏一下，怕它掉了。

到家的时候，大大熊正站在门口等她。

“回来了。”他说。

小小狗把口袋里的东西掏出来。

糖纸皱成一团，破了一个小角。橙色的糖粘在布上，也粘住了她的手指。

她看着那块糖，声音低了下去：“本来是完整的。”

大大熊蹲下来，小心地把她的手摊开。

“你别动。”他说。

他把糖从布上一点一点分开，分得很慢，连那半截糖纸都慢慢揭下来。

糖缺了一角，坑坑洼洼的，不好看了。

小小狗低头看着，眼睛有点红。

大大熊把那块糖拿在手里，看了半天，然后掰成了两半。

一半塞进她嘴里。

“你咬着。”

另一半他自己含着，过了一会儿才说：“这糖，就纸上粘的那点最甜。”

小小狗含着糖，没说话。

她抬头看他，发现他嘴角还沾了一点橙色。

她伸手把那点糖刮下来，抹在自己那张破糖纸上。

然后她把糖纸摊平，夹进书里最厚的那一页。

“干嘛呀这是。”大大熊凑过来问。

“留着。”

“留着甜的？”

“嗯。”

她把书合上。

那天晚上雪下了一整夜，书页里那张糖纸被压得平平整整。
```

## 附录 C：复现命令与关键代码

> 评测脚本随本 PR 提交为 `scripts/eval/narrative/main.go`（Go 1.26、仓库 `go.mod` 依赖），以下命令在仓库根目录运行。`sessions-snapshot.db`、`memory-snapshot.db`、`SOUL.md`、`prod.env` 是生产私有快照，未入库；需按文件头注释的输入格式另行只读获取。所有生产 DB 操作只读，质量/压缩实验使用独立副本。

### C.1 数据快照与 token 曲线

```sh
# 会话概况（只读）
sqlite3 sessions-snapshot.db "select id, json_extract(content,'\$.turn_seq'), json_extract(content,'\$.prompt_tokens'), json_extract(content,'\$.system_bytes') from messages where session_id='01a2bd4e-fed1-7194-a087-4779de7fe45f' and kind='turn_end' order by id;"

# 记忆注入预算回放（memver=84）
go run ./scripts/eval/narrative -mode reconstruct \
  -sessions ~/.rune/replay/issue2/sessions-snapshot.db \
  -memory ~/.rune/replay/issue2/memory-snapshot.db \
  -soul ~/.rune/replay/issue2/SOUL.md \
  -session 01a2bd4e-fed1-7194-a087-4779de7fe45f \
  -memver 84 -upto 5664 -prompt "那你给我讲个故事"
```

`reconstruct` 输出应包含：`entries=27 ... injected=7/27`，`story-rules` 与 `bond-stories` 在 `dropped:` 列表，`system: 24936 bytes`。

### C.2 behave（起点）与 quality（三组对照）

```sh
# 起点：带生产工具，base vs rules 各 4 次
go run ./scripts/eval/narrative -mode behave \
  -sessions ~/.rune/replay/issue2/work-behave.db \
  -memory ~/.rune/replay/issue2/memory-snapshot.db \
  -soul ~/.rune/replay/issue2/SOUL.md -env ~/.rune/replay/issue2/prod.env \
  -session 01a2bd4e-fed1-7194-a087-4779de7fe45f \
  -memver 84 -upto 5664 -prompt "那你给我讲个故事" \
  -arms base,rules -runs 4 -conc 3 -out ~/.rune/replay/issue2/behave

# 三组上下文对照：A 全量 / B 压缩 / C3 最近 3 轮（+ C7/G/D/E）
# qual-5695.db 是 sessions-snapshot.db 的独立副本（sqlite3 .backup），压缩器会写它
go run ./scripts/eval/narrative -mode quality \
  -sessions ~/.rune/replay/issue2/qual-5695.db \
  -memory ~/.rune/replay/issue2/memory-snapshot.db \
  -soul ~/.rune/replay/issue2/SOUL.md -env ~/.rune/replay/issue2/prod.env \
  -session 01a2bd4e-fed1-7194-a087-4779de7fe45f \
  -memver 84 -upto 5695 -prompt "那你再讲一个故事吧" \
  -arms A,B,C3,C7,G,D,E -runs 3 -conc 2 -out ~/.rune/replay/issue2/quality

# 盲评（judge 用 deepseek-v4-pro，不暴露 arm 标签）
go run ./scripts/eval/narrative -mode judge \
  -env ~/.rune/replay/issue2/prod.env -jenv ~/.rune/replay/issue2/prod.env \
  -jmodel deepseek-v4-pro -soul ~/.rune/replay/issue2/SOUL.md \
  -ref ~/.rune/replay/issue2/ref-story.md \
  -in ~/.rune/replay/issue2/quality/quality-v84-5695.jsonl -conc 2
```

### C.3 压缩失败复现（最小失败样例）

```sh
# 每次使用全新 DB 副本；upto=5717 时 Maintain 在 89,705 token（估算）触发卸载+摘要
rm -f /tmp/compact-trial.db* && sqlite3 sessions-snapshot.db ".backup /tmp/compact-trial.db"
go run ./scripts/eval/narrative -mode compact \
  -sessions /tmp/compact-trial.db \
  -memory ~/.rune/replay/issue2/memory-snapshot.db \
  -soul ~/.rune/replay/issue2/SOUL.md -env ~/.rune/replay/issue2/prod.env \
  -session 01a2bd4e-fed1-7194-a087-4779de7fe45f \
  -memver 84 -upto 5717 -prompt "那你再讲一个故事吧" \
  -out ~/.rune/replay/issue2/compact/trial1
# 观察 compact-repro-5717.json 的 est_after：
#   成功 ≈ 13.3–13.7K；失败 = 81,931 且 .calls[0].content 用 "# SUMMARY"（无冒号）
```

失败判定的关键代码（`internal/compact/summary.go`）：

```go
func parseSummary(out string) (string, bool) {
    i := strings.Index(out, "SUMMARY:") // 字面量；"# SUMMARY" / "SUMMARY：" 均失败
    if i < 0 {
        return "", false
    }
    text := strings.TrimSpace(out[i+len("SUMMARY:"):])
    return text, text != ""
}
```

本地复现到的失败响应尾部（trial2）：

```
# ANALYSIS
...
# SUMMARY

- [correction] （本次会话，2026年12月下旬...）禁止出现下列话术...
```

`# SUMMARY` 下没有英文冒号，故 `parseSummary` 返回 `false`，`runSummary` 计入 `compact_failures`，本次不写入 summary/boundary，`est_after` 仍为 81,931。

### C.4 记忆注入预算代码位置

- `internal/memory/inject.go:57-82`：`total+len(body) > m.prof.Inject.MaxBodyBytes` 时 `break`。
- `internal/memory/profile.go` companion：`Inject: InjectCfg{MaxIndexBytes: 8192, MaxBodyBytes: 16384}`；persona/bond/expression/boundary 均为 `AlwaysInject: true`。
- `internal/memory/sqlite.go:176-196`：`BodiesOf` 查询 `ORDER BY updated_at DESC`。
- `internal/compact/compactor.go`：`CompactLine()` = min(Window−33K, Window×CompactFrac, CompactTokens=80K)；`summaryBudget=8000`、`tailBudget=40000`。
- `internal/gateway/handlers.go:312`：历史接口下发 `"thinking": m.Thinking`；`internal/llm/openai.go` 从 `reasoning_content` 读取思考。
