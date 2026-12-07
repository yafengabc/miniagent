# miniagent 设计与实现

本文是**实现级**文档，讲清每个设计为什么这么定、关键代码在哪；怎么用看 [README.md](README.md)。

**行号基准**：`commit 09a16d6`（本文档同批提交前）。源码改动后行号会漂，函数名不会——
拿不准时用 `grep -n "func agentTurn" main.go` 复核，这也是本文所有引用的核对方式。

---

## 1. 要解决的问题

本地跑 15B 级小模型（MiniCPM5-15B-A2.5B Q4_K_M，192K 上下文）做 Go/C 改代码，
直接套通用 agent 框架会撞三堵墙：

| 墙 | 现象 | 本项目的对策 |
|---|---|---|
| 首轮 prompt 太重 | 通用框架系统提示 + 几十个 MCP schema ≈ 1~2 万 token，小模型 prefill 要 10s 起步，还容易选错工具 | 系统提示 ~400 token，工具 9 个，schema 只保留必需字段 |
| 小模型不会「克制」 | 反复调同一个工具烧光步数；把工具调用写进正文；硬猜不存在的命令（`make`） | 复读检测、正文兜底解析、把真实环境探测结果写进系统提示 |
| 上下文越长越慢 | 每轮重建 prompt → 前缀缓存全失效 | 历史只 append，只有压缩/中断才改写，缓存命中率接近 100% |

非目标（明确不做）：多模态、MCP 生态、并行工具调用、多用户/沙箱隔离、跨平台 GUI。
它是「一个人在自己机器上高频短回合改代码」的工具，不是平台。

---

## 2. 架构总览

单进程、单 goroutine 主循环，`package main` 一个包（不拆子包是刻意的：4.3k 行还没到需要
分层的时候，拆包只会让「谁能改 conv」这种问题变模糊）。

```
                stdin (Win32 按键 / 管道)
                        │
                 interactive.go        行编辑器：编辑、历史、Ctrl+C 分流
                        │ 一行文本
                        ▼
   ┌─────────────  repl() main.go:1550  ─────────────┐
   │  !cmd  → runShell 直接执行（不花模型算力）        │
   │  /xxx  → doCommand main.go:1305（切端点/压缩/…）  │
   │  其它   → agentTurn main.go:932                  │
   └───────────────────────┬──────────────────────────┘
                           │ 每步：messages[]
                           ▼
        chatStream main.go:232  ──HTTP/SSE──▶  llama-server / 任意 OpenAI 兼容端点
                           │                      （buildBody llmconfig.go:369 拼请求）
                           │ turn{Content, Calls, Timings}
                           ▼
        doTool main.go:589 → tools_fs.go（glob/grep/batch 纯 Go 实现）
                           │ 工具输出截断后回填
                           └──▶ 下一条 message 追加进 conv → 下一步
```

三个模块边界：

| 层 | 文件 | 只关心 |
|---|---|---|
| 协议层 | `llmconfig.go` + `chatStream` | 怎么把 messages 变成一次流式请求，怎么解析回来 |
| 循环层 | `agentTurn` + `doTool` | 什么时候继续、什么时候停、工具结果怎么回填 |
| 呈现层 | `interactive.go` + `palette`/`say` | 按键、颜色、重绘，不碰业务状态 |

`conv`（`[]message`）是唯一真相，由 `repl` 持有，指针传给 `agentTurn` / `doCommand` /
`compactHistory`。没有任何全局对话状态——这样 `oneShot` 和 `repl` 能共用同一套循环。

---

## 3. 数据模型

全部是裸 struct + 手工 JSON tag（`main.go:154-215`），没有 SDK、没有泛型包装：

| 类型 | 行号 | 说明 |
|---|---|---|
| `message` | `main.go:154` | role/content/tool_calls/tool_call_id，字段全部 omitempty 除前两个 |
| `toolCall` / `fnCall` | `main.go:161` / `167` | OpenAI 的 function calling 形状 |
| `timings` | `main.go:172` | **llama-server 专有**字段（prompt_n/predicted_n/…per_second） |
| `usageInfo` | `main.go:179` | OpenAI 标准 usage |
| `turn` | `main.go:203` | 一次请求的结果，带 `StatsFromUsage bool` 标记统计口径 |
| `streamChunk` | `main.go:185` | 流式分片，同时容忍 timings 与 usage |

不引 SDK 的理由：SDK 大多要求 context 一路透传 + 自带重试/日志，而这里要做的是
「流式增量拼 tool_calls 参数」这种非常具体的活儿，抽象层反而碍事；且零依赖是硬指标
（`go list -deps` 只有标准库）。

`turn.StatsFromUsage` 是个小但重要的设计：本地有 `timings`（真实 prefill/decode 速率），
远程只有 `usage`。同一行统计输出必须能区分「实测」和「按墙钟反推」，否则性能数字会骗人。

---

## 4. 协议层

### 4.1 请求体：用 map 而不是 struct

`buildBody`（`llmconfig.go:369`）把请求拼成 `map[string]any` 再序列化，原因只有一个：
**允许 `provider.body` 里的任意字段覆盖/追加**（某些网关要 `top_k`、`repetition_penalty`、
`enable_thinking` 的不同拼法）。用 struct 就得为每种厂商加字段或写 `Extra map[string]json.RawMessage`，
不如直接 map。

拼装顺序（后写覆盖先写）：

1. `model` / `messages` / `stream:true` / `temperature`
2. `max_tokens`（≤0 时不写，交由服务端默认）
3. `tools` + `tool_choice:"auto"`（仅 agent 请求；摘要请求不带）
4. 思考参数，按 `effThinkMode()` 三分支（见 §7.2）
5. `stream_options:{include_usage:true}`（`stream` 且 `effStreamUsage()` 为真）
6. `provider.body` 逐键覆盖

### 4.2 流式解析状态机

`chatStream`（`main.go:232`）是项目里最需要小心的一段。SSE 每行 `data: {...}`，逐个分片累积：

```
for each line:
    skip 非 "data:" 前缀（含 ": keep-alive" 心跳）
    skip 空 payload 与 [DONE]
    unmarshal → chunk
    timings != nil        → 记下（llama-server 最后一个 chunk 带）
    usage != nil          → 记下（OpenAI 最后一个 chunk，choices 为空）
    for choice in choices:
        delta.content     → 写入 contentBuf，首次出现时记 TTFT
        delta.tool_calls  → 按 index 归并到 byIdx：
                            id/name 出现就赋值，arguments **字符串拼接**
```

两个容易踩的点，都在代码里写成注释了：

- **tool_calls 参数是分片下发的**，`arguments` 必须字符串拼接（`main.go:344`），
  不能后到覆盖先到。实测用分片模拟服务验证：一个 `write` 的 JSON 被拆成 12 个
  12 字符的片段，拼完仍是合法 JSON。
- **`index` 不等于数组下标**。分片可能乱序/只给 index，所以先按 index 存 map，
  再用 `order` 保序（`main.go:356` 的 `sort.Slice`），否则并行调用会错位。

### 4.3 双口径统计

结束后若 `timings == nil && usage != nil`，用墙钟合成一份 timings（`main.go:364-379`）：

```
gen = wall - ttft            // gen <= 0 时退回 wall（极快响应会算出非正数）
prompt_per_second = prompt_tokens / ttft
predicted_per_second = completion_tokens / gen
```

并把 `StatsFromUsage` 置真，展示时加「usage 口径，速率为近似值」。
这不是洁癖：远程 decode 速率里混着网络抖动，跟本地 77 tok/s 直接比会得出错误结论。

### 4.4 超时与重试

- 每个 provider 一个超时（`effTimeout`，默认 600s；DeepSeek 模板 120s，reasoner 300s），
  在 `chatStream` 里用 `context.WithTimeout` **叠加**在外层 ctx 上——Ctrl+C 仍然能立刻取消。
- 只在**还没读到任何内容**时重试一次（1.5s 后），条件见 `retryableStatus`（`main.go:222`）：
  408/409/425/429/500/502/503/504。流已经开始再重试会重复输出，所以不干。

---

## 5. Agent 主循环

`agentTurn`（`main.go:932`）不长，但每条分支都是踩出来的。

### 5.1 单步流程

```
step N:
  chatStream(conv)                      ← 整段历史重发（靠服务端前缀缓存）
  有 tool_calls? ──否──▶ parseTextCall 兜底 ──仍无──▶ 当最终答案，结束
        │是
  追加 assistant{tool_calls} 到 conv
  逐个执行：
      arguments 不是 JSON 对象 → 回填错误说明（不崩、不中断）
      name == "done"          → 取 answer，结束
      复读检测 → 拦截或中止
      doTool → 截断 → 回填 tool 消息
  任一步 stuck → 中止本轮
```

### 5.2 三条不变式

| 不变式 | 代码位置 | 破坏后的后果 |
|---|---|---|
| 每个 `assistant.tool_calls` 必须有对应 `tool` 消息 | 回滚逻辑 `main.go:951-965` | 服务端 400，本轮之后所有请求都失败 |
| 工具输出 ≤ `toolOutMax`(6000) | `main.go:1061` | 一次 `cat` 大文件就把窗口塞满，小模型直接迷路 |
| 历史只在末尾追加 | 全局约定 | 前缀缓存失效，每轮重算 prefill |

**中断回滚**是第一条的实现：进入本轮时记 `base := len(*conv)`（`main.go:934`），
任何 chatStream 出错/被取消就把 `*conv = (*conv)[:base]` 截回去，整轮丢弃。
「整轮」而不是「半个 step」——因为只撤一半必然留下 tool_calls 没有 tool 的残缺历史。

### 5.3 复读检测（实测过的真实故障）

小模型会对着同一份参数反复调用同一工具。实测在一次「6 个 txt 改名」任务里，
它连续 10 次发出**完全相同**的 `batch` 调用，12 步全烧光没给结论。

实现（`main.go:1028-1049`）：

```
sig = toolName + "|" + json.Marshal(args)     // 先 marshal 规范化，消掉空白差异
同 sig 计数 repeat：
  repeat >= 5 → 回填「已中止」，stuck=true，结束本轮
  repeat >= 3 → 不执行，回填「这是你第 N 次相同调用，结果不会变；请 done 或换做法」
  否则        → 正常执行
```

阈值 3/5 的取舍：2 太急（「同一文件再读一遍」「同一命令重跑一次确认」都是合理的，
只是不常见），会给模型一次自己发现「我已经做过了」的机会；5 才中止是因为前两次提示
都没纠正过来，再烧步数没有意义。实测那个 10 次死循环就是在第 5 次被拦下的。

配套的另一个修复在工具侧：`batch` 无待办时返回「**无需操作：目标状态已达成，直接调 done**」
（`tools_fs.go:414-425`），而不是「成功 0 项」。措辞改了之后同一个任务从 12 步降到 3 步。

### 5.4 正文兜底解析

部分小模型不走原生 `tool_calls`，把 `<tool>{"name":...}</tool>` 或 ```json 代码块写进正文。
`parseTextCall`（`main.go:734`）用两个正则捞（代码块、裸 JSON 对象），且**只认 5 个工具**
（`ls/read/write/run/done`，`main.go:730`）——正文解析本身不可靠，只兜最常见的，
宁可让它失败也不要猜错参数去执行 `edit`。

### 5.5 结束语义

| 情况 | 行为 | 一次性模式退出码 |
|---|---|---|
| 调了 `done` | 打印 answer | 0 |
| 模型直接输出正文（无 tool_calls） | 当作最终答案（会打 yellow 提示） | 0 / 空则 1 |
| 步数耗尽 | 打 warn，无 answer | 1 |
| 复读中止 | 打 warn，无 answer | 1 |
| Ctrl+C / HTTP 错误 | 回滚上下文，回到提示符（交互）/ 1（一次性） | 1 |

「模型直接给正文也算完成」是刻意放宽的：小模型有时先答完再忘了调 `done`，
卡着不动比多给一次机会更烦。

---

## 6. 工具层

### 6.1 九个工具

`doTool`（`main.go:589`）是一个 switch，没有注册表。9 个工具的参数都简单到
「一两个字符串」，不需要 schema 驱动的分发。

| 工具 | 关键行为 | 边界 |
|---|---|---|
| `ls` | 排序输出，目录加 `/` | 空目录回 `(空目录)` |
| `read` | 带行号 `%4d\| `，默认 200 行 | >4MB 拒绝，提示改用 grep |
| `edit` | 字面量替换，**必须唯一匹配** | 0 处/多处都返回可操作的错误 |
| `write` | 自动建父目录，补结尾换行 | `content` 缺失与空串区分 |
| `glob` | `**` 跨目录，跳过 `.git`/`node_modules`/`__pycache__`/`target` | 默认 200 条 |
| `grep` | Go RE2，输出 `rel:行号: 内容` | 跳过二进制与 >4MB，行内容截 200 字符 |
| `batch` | 五种 op，默认 dry_run | 见 §6.3 |
| `run` | `bash -c`（无 bash 退 `cmd /c`），180s 超时 | `dangerRe` 拒绝递归删除/格式化 |
| `done` | 取 `answer` 结束 | — |

### 6.2 路径栅栏

所有文件工具先过 `resolve`（`main.go:411`）：`filepath.Rel` 之后检查 `..` 前缀，
越界直接报错。这是防「模型写 `../../` 把别处删了」的唯一闸门——它不是沙箱
（`run` 起来的编译器当然能读写任意文件），但对文件类工具是硬约束。

`run` 另有一道 `dangerRe`（`main.go:397`）：`rm -rf /`、`format c:`、`diskpart`、
fork bomb 形态。**只是兜底，不是防护**，README 的「已知限制」也这么写。

### 6.3 batch 的五个安全设计

批量操作是唯一「一次搞错就不可逆」的能力，所以它有五层（`tools_fs.go:262-500`）：

| # | 设计 | 位置 | 防的是什么 |
|---|---|---|---|
| 1 | `dry_run` **默认 true** | `tools_fs.go:277` | 全项目唯一一处「默认不做事」 |
| 2 | `delete` 首次**强制** DryRun | `tools_fs.go:346-352` | 小模型经常跳过确认直接传 `false` |
| 3 | 目标已存在一律跳过 | `tools_fs.go:316`、`339` | 覆盖不可逆；实测 1 个同名 `.md` 被正确跳过 |
| 4 | 批次内重名跳过 | `tools_fs.go:312` | `a.txt`/`b.txt` 都改成 `x.md` 时后者覆盖前者 |
| 5 | `pattern` 含 `..` 直接拒绝 | `tools_fs.go:271` | 越界遍历 |

`batchConfirmed`（`tools_fs.go:251`）是进程内 `map[pattern]bool`：先 DryRun 才解锁
同 pattern 的 delete。注意它**按 pattern 而非按文件**记忆，重开进程即清空——
这是刻意用「弱记忆」换「不可能静默删两批不同文件」。

命名冲突的细节值得记：`rename` 判断「目标已存在」用 `os.Lstat` 而不是 `Stat`，
符号链接也算存在，避免顺着链接把真实文件覆盖掉。

### 6.4 回填裁剪：两级

| 级 | 位置 | 规则 |
|---|---|---|
| `smartTrim` | `main.go:562` | 输出 >80 行时：保留头 8 行 + **命中 `reErrLine` 的行** + 末 3 行，中间标注省略 |
| `truncate` | `main.go:140` | 单条回填硬上限 6000 字符，按 rune 边界截断并标原文长度 |

为什么按「报错行」而不是按位置截：`gcc` 的模板/宏错误能刷几百行，但真正有用的是
`error:` 那几行；按位置截会把报错切掉，只留一堆 `In file included from`。
`reErrLine`（`main.go:559`）同时匹配中英文（`error|错误|undefined|cannot|declared|failed|--- fail|fatal|panic|warning:|note:`）。

### 6.5 glob 匹配器

不用 `filepath.Match`（不支持 `**`），自己写（`tools_fs.go:38-102`）：

- 路径统一 `/` 分隔后切段
- `matchSegs` 递归：模式段 `**` 时，尝试「吃掉 0..n 段」所有可能（回溯）
- `segRec` 段内匹配：`*`/`?` 递归回溯，按 rune 而不是 byte（中文文件名要正确）

`globWalk`（`tools_fs.go:104`）先 `filepath.WalkDir`，剪掉 `globSkipDirs`
（`.git`/`node_modules`/`__pycache__`/`target`）——不剪的话在 `node_modules` 里
`**/*.js` 能扫几万个文件，白烧 CPU 还污染上下文。

---

## 7. 上下文管理

三级，从轻到重，全部在 `main.go` + `compact.go`：

| 级 | 触发 | 做什么 | 可逆性 |
|---|---|---|---|
| 回填截断 | 每次工具返回 | 见 §6.4 | 原文还在磁盘上，可重读 |
| 摘要压缩 | 手动 `/compact`，或估算 > `compactAt`(默认 60000) | 早期轮次压成 ≤300 字纪要塞回 system，保留最近 `keepTurns` 轮原文 | **过程不可恢复**，结论保留 |
| 整轮丢弃 | 估算 > `historyBudget`(90000) 兜底 | 扔掉最早几轮 | 不可恢复 |

### 7.1 token 估算

`estimateTokens`（`main.go:1102`）：按 rune 数 × 0.4 粗算（`n*2/5`），
并把 tool_call 的 name+arguments 也计入。

为什么用粗算：精确 tokenizer 要么带 100KB 词表，要么再依赖一个库，两样都违反零依赖。
偏差方向是可接受的——中文约 1 字 ≈ 1 token，代码约 3 字符 ≈ 1 token，0.4 落在中间，
只用来判断「该不该压缩」，不用来算钱。

### 7.2 压缩算法

`compactHistory`（`compact.go:140`）：

```
1. 找所有 role=="user" 的下标；不足 keep+1 轮 → 报错「没有可压缩的部分」
2. cut = 倒数第 keep 个 user 的位置 → dropped = m[1:cut]，kept = m[cut:]
3. 把已有纪要（system 里的 summaryMarker 之后的内容）拼在待压缩记录前面，要求模型合并
4. transcript 超过 maxTranscriptChars(26000) 截断
5. chatPlain(max_tokens=700, temp=0.2) 请求摘要 —— 强制 think=false
6. 空摘要直接报错（小模型把预算耗在思考上时就是这个症状）
7. 重建 conv = [新 system（原文 + 纪要）] + kept
```

`summaryMarker`（`compact.go:24`）= `"\n\n## 此前工作纪要\n"`，既是拼接位置也是
二次压缩时取回旧纪要的依据——压缩可以叠加，纪要不会因为再压一次而丢。

摘要提示词（`compact.go:26`）明确要求「只写事实、不写流水账、不超过 300 字、
不要编造」；实测 40 轮会话压出 96 字纪要。

### 7.3 压缩的代价：前缀缓存全失效

这是本项目最反直觉的一处：

| 场景 | 首次 token | 说明 |
|---|---|---|
| 正常追加一轮 | **0.2s** 左右 | 历史是旧 prompt 的前缀，llama-server 只算增量 |
| 压缩后第一轮 | **3.95s**（1913 tok） | system 变了 → 从第 1 个 token 起全要重算 |

实测 40 轮模拟会话：22176 tok → 1440 tok，压缩本身 11.0s（摘要生成），
之后靠省下的 prefill 赚回来。所以压缩是**低频、批量**的操作，不该每轮都做。

`chatPlain` 里强制 `p.Think = false`（`compact.go:52`）也是这个原因：摘要这种活
一旦开思考，700 token 预算会被推理吃光，返回空串——代码里专门为此留了错误分支。

---

## 8. 配置层（多端点）

### 8.1 查找与合并

`findConfigPath`（`llmconfig.go:218`）顺序：`-config` 显式 > exe 同目录 > 当前目录 > `~/.miniagent/config.json`。
exe 同目录优先是为了「exe + json 一起拷走」的便携性——这跟「工作目录可以随便切」不冲突。

`loadLLM`（`llmconfig.go:248`）的合并语义：**文件里没写的字段沿用内置同名 provider 的默认值**。
所以配置文件里 `{"url":..., "model":...}` 两行就能定义一个新端点，其余全默认。

`save`（`llmconfig.go:329`）把原始 JSON 先读进 `map[string]any` 再写回，**未知顶层字段原样保留**——
用户加的注释性字段（如 `"my_note"`）不会因为 `/config <path>` 存盘而消失。这条有单测钉住
（`llmconfig_test.go` 的 `TestConfigRoundTrip`）。

### 8.2 think_mode：接外部模型最容易踩的坑

| 值 | 发出的参数 | 适用 |
|---|---|---|
| `template` | `chat_template_kwargs:{enable_thinking:bool}` | llama.cpp（本地默认） |
| `effort` | `reasoning_effort:"high"/"low"` | 支持该字段的网关 |
| `none` | 不发 | OpenAI 系（对未知参数直接 400） |

默认值按 host 判断（`effThinkMode`，`llmconfig.go:75`）：回环 → `template`，远程 → `none`；
判断函数是 `isLoopback`（`llmconfig.go:100`，覆盖 localhost/127.0.0.1/::1/.local）。

这个「按 host 猜默认」的设计是有代价的：如果哪天给本地 llama-server 套了域名，
就会默认不发思考参数。所以 `/thinking` 在 `none` 口径下会打一行提示，
`/config` 里也会显示当前口径（`main.go` 的 `/config` 分支），让默认值可见。

### 8.3 密钥解析三条链

`resolvedKey`（`llmconfig.go:161`）：配置里的 `api_key`（支持 `env:VAR`/`${VAR}`/`$VAR`，
`expandEnv` 在 `llmconfig.go:114`）→ 按域名猜的环境变量（`envKeyFor`，`llmconfig.go:129`，
覆盖 deepseek/openrouter/moonshot/siliconflow/dashscope/zhipu/ark/openai/groq/mistral）→ `MINIAGENT_API_KEY`。

界面上永远只显示掩码（`maskKey`，`llmconfig.go:435`：头 4 尾 4，≤10 字符全遮）。
`/key` 不带参数时还会顺带告诉你「这个域名该用哪个环境变量、设没设」，省掉「401 了才发现名字写错」。

### 8.4 stream_usage 的默认策略

`effStreamUsage`（`llmconfig.go:85`）：远程默认 true，本地默认 false。
本地有 `timings` 不需要 usage，少发一个字段少一个兼容风险；远程没有 usage 就没有任何统计。

---

## 9. 终端层

### 9.1 为什么自己实现行编辑

目标机的 `cmd.exe` 没有 readline，而 Go 的 `bufio.Scanner` 读 `os.Stdin` 在 Windows 控制台下
拿不到方向键（会变成 `ESC [ A` 序列）。要「像 shell 一样」就必须直接读控制台输入记录。

### 9.2 Win32 结构体布局（唯一必须逐字节对齐的地方）

`ReadConsoleInputW` 要求传入 `INPUT_RECORD` 数组，布局错了就是读脏内存：

| 结构 | 大小 | 关键偏移 |
|---|---|---|
| `KEY_EVENT_RECORD` | 16 字节 | `UnicodeChar` 在 **+10** |
| `INPUT_RECORD` | **20 字节** | 联合体 `Event` 在 **+4** |

Go 侧写法（`interactive.go:34-51`）：

```go
type keyRecord struct {
    KeyDown         int32   // +0
    RepeatCount     uint16  // +4
    VirtualKeyCode  uint16  // +6
    VirtualScanCode uint16  // +8
    UnicodeChar     uint16  // +10
    ControlKeyState uint32  // +12  → 共 16
}
type inputRecord struct {
    EventType uint16   // +0
    _         uint16   // 对齐
    Event     [16]byte // +4，联合体
    _         uint32   // 把结构体撑到 20 的倍数；内核只写 20 字节
}
```

`layout_test.go` 用 `unsafe.Offsetof` / `unsafe.Sizeof` 把这些数字**钉死**（`Event@4`、
`UnicodeChar@10`、`sizeof=20`、`keyRecord=16`）。这类断言的价值在于：以后有人「顺手」
把 `[16]byte` 改成 `[20]byte` 或加个字段，`go test` 会立刻红，而不是等到真机上手感变怪。

### 9.3 Ctrl+C 的两条路径

这是 Windows 上最容易做错的一处：

| 阶段 | 期望行为 | 实现 |
|---|---|---|
| 生成中 | 中断当前轮、**进程不退** | `signal.Notify(os.Interrupt)` + `cancelTurn`（`main.go:1537`） |
| 行编辑中 | 清空当前行、进程不退 | 关掉 `ENABLE_PROCESSED_INPUT` 后读到 `ch==3`（`interactive.go:299`） |

行编辑阶段必须 `setConsoleMode(old &^ 0x0001)`（`interactive.go:206-210`），
否则 Ctrl+C 直接被内核转成 `CTRL_C_EVENT`，进程就没了，根本收不到按键事件。
Enter 返回前再 `defer` 恢复原来的模式——忘了恢复会让下一条命令也吃掉 Ctrl+C。

生成阶段的 `cancelTurn` 用 `atomic.Value` 存 `context.CancelFunc`：信号协程不持有任何
业务状态，只负责「如果现在有一轮在跑，就取消它」。

### 9.4 渲染

- `enableANSI`（`main.go:106`）给 stdout 打开 `ENABLE_VIRTUAL_TERMINAL_PROCESSING`（0x0004）。
  曾经踩过的坑：早期版本在 `NO_COLOR` 时提前 return，导致 VT 没打开，
  行编辑的 `\x1b[K` 清行序列被原样打到屏幕上。现在**只要 stdout 是控制台就先开 VT**，
  `NO_COLOR` 只清空调色板（`main.go:118-134`）。
- `redraw`（`interactive.go:189`）+ `runeWidth`（`interactive.go:171`）：CJK 按 2 列算，
  否则中文输入时光标会漂。宽度表只覆盖常见宽字符区段，不追求完整 Unicode East Asian Width。
- 管道降级：`GetConsoleMode` 失败 → `plainReadLine`，并用 `stripEsc`（`interactive.go:134`）
  把混进来的 `ESC[...` 序列剔掉（`printf '...' | miniagent.exe` 能跑就靠这个）。

---

## 10. 零依赖与可移植性

「拷着就能走」不是口号，是硬约束：目标机可能只有 `cmd.exe`，没有 bash/grep/find/python。

| 能力 | 做法 | 不依赖 |
|---|---|---|
| 找文件 | 自写 `globWalk` + `**` 匹配器 | `find`/`dir` |
| 搜内容 | `regexp` 遍历 + 二进制/大小过滤 | `grep`/`findstr` |
| 批量改名 | `batch` 工具（`os.Rename` 等） | shell 循环 |
| 行编辑 | Win32 `ReadConsoleInputW` | readline/外部依赖 |
| JSON/HTTP | 标准库 | 任何 SDK |

**实测**：把 PATH 削到只剩 `C:/Windows/System32` 后跑「4 个 txt 转 md」「grep TODO」，
`glob/batch/grep` 全部正常（受限环境下 6 步 7.5s，正常环境 3 步 2.6s，差异主要在
`run` 类命令是否可用）。

### 10.1 runShell 的两个环境陷阱

1. **不能用 `bash -lc`**（`main.go:511-527`）。`-l` 会加载 `/etc/profile`，把 MSYS2 的
   PATH 和 `PYTHONHOME` 一起带进子进程，反而破坏本机 python 的可用性。用 `-c`。
2. **必须剔除 `PYTHONPATH`/`PYTHONHOME`/`PYTHONSTARTUP`/`PYTHONEXECUTABLE`**
   （`sanitizedEnv`，`main.go:455`）。本机 `python` 是个坏 shim：
   带这些变量时一启动就 `Failed to import encodings`。

### 10.2 自动纠正（不指望小模型读懂报错）

`runShell`（`main.go:495`）在输出里看到 `No module named 'encodings'` 时：
把命令里的 `python` 换成探测到的可用命令（`rewritePython`，`main.go:482`，同时处理
`python` 裸词和 `/d/.../python.exe` 绝对路径）重跑一次，并在结果前加
`[已自动修正：python -> py -3]`。

`detectPython`（`main.go:792`）按 `py -3` → `python3` → `python` 顺序探测，判定条件是
`sys.version_info[0]` 输出 `3`。这里有个踩过的坑：早期用的是 `version_info[0]+version_info[1]`
拼出 `17` 再比 `== 3`，永远失败；改成只取主版本后正常。

### 10.3 envCard：把环境写进系统提示

`envCard`（`main.go:816`）探测 shell 类型（bash 还是 cmd.exe）、Go/gcc/clang 版本、
有无 `make`（没有但 `mingw32-make` 有就明确写「无 make，要用 mingw32-make」）、Python 可用性，
拼成一行塞进 system 提示（`buildSystem`，`main.go:863`）。

这条设计的收益很直接：小模型最爱在这里瞎猜（本机就发生过硬写 `make` 的失败）。
探测 5 条命令、200ms 左右的成本，换掉整轮试错。

---

## 11. 关键决策速查

| 决策 | 选择 | 放弃的方案及原因 |
|---|---|---|
| 依赖 | 纯标准库 | 官方 SDK（体积/透传控制），QuickJS/Lua 绑定（几乎都要 cgo，破坏单文件发布） |
| 包结构 | 单包 main | 拆 `agent/`、`tools/`（`conv` 归属变模糊，收益<成本） |
| 工具数量 | 9 个 | 20+ 通用工具（schema 变重，小模型选错率升） |
| 工具分发 | switch | 注册表（9 个分支不值得引入接口） |
| 参数解析 | 自写 `splitArgs` + 白名单 | `flag` 包直接用（遇到第一个位置参数就停止解析，`miniagent "任务" -dir x` 里 `-dir` 会被吃进任务文本） |
| 思考模式 | 默认关 | 默认开（实测 3k 档 20 题从 14.33 掉到 9/20，还慢 13 倍） |
| 上下文 | 只追加 | 每轮重建（前缀缓存全失效，首 token 0.2s → 3~17s） |
| 请求体 | map | struct + Extra 字段（厂商差异太多） |
| 配置文件 | JSON | TOML/YAML（标准库不支持，加依赖） |
| 批量安全 | 默认 DryRun | 默认执行（一次误删不可逆） |
| 行编辑 | Win32 API | readline 类库（Windows 下行为不一致） |

### 11.1 白名单解析器的副作用：`-h` 曾触发真实执行

`splitArgs`（`main.go:876`）的设计目标是「任务文本里可以出现 `--verbose` 这种词」，
所以它只认白名单里的 flag，其余 `-` 开头的一律当位置参数。代价是**任何新 flag 忘记登记，
就会被当成任务文本**。

这不是理论风险：`-h` 加进来之前，用户想看参数说明，程序会把 `-h` 当任务描述，
真的发一轮请求给模型（实测它先 `ls` 再 `read main.go`）。修法是 `-h`/`-help`
显式注册并在解析后 `flag.Usage(); os.Exit(0)`（commit `09a16d6`）。

一般规律：**自写重排 + 白名单的解析器，help/version 这类「元参数」必须显式登记**，
否则查用法反而触发副作用。同类风险点还有 `boolFlag` 表——漏登记会让 bool flag
把下一条参数当自己的值吞掉。

---

## 12. 实测数据

机器：AMD 3700X + Arc B580 11.8GB + Win11；模型 MiniCPM5-15B-A2.5B **Q4_K_M + 192K**
（llama.cpp b13043 SYCL，8080）；2026-12-07 实测。

### 12.1 单轮任务

| 任务 | 步数 | 耗时 | prompt | 生成 |
|---|---:|---:|---:|---:|
| 建 fizzbuzz.py 并运行 | 3 | 4.8s | 866 | 176 |
| 修 Python 三个 bug | 5 | 6.9s | 1090 | 273 |
| 写 word-count CLI | 5 | 7.1s | 933 | 305 |
| 修 Go 测试失败（fib 边界） | 5 | 7.6s | 1328 | 213 |
| 修 C 未初始化变量 | 7 | 9.0s | 1271 | 335 |
| 批量改名（6 txt→md，1 个同名） | 3 | 2.6s | 227 | 122 |
| 批量移动（2 log→archive） | 2 | 1.9s | 123 | 102 |
| 批量改 import（含目录改名） | 12 | 16.6s | 2499 | 531 |

decode 稳定 **75~77 tok/s**；首轮首 token 2.0~2.8s（system + 9 工具 schema + env card
约 1.6K token 的 prefill），之后每轮只补增量，**0.2s** 出首 token。

### 12.2 prefill 随上下文线性变慢（前缀缓存失效时）

| 上下文 | 首 token | prefill 速率 |
|---|---:|---:|
| 14K | 17.0s | 827 tok/s |
| 28K | — | 770 tok/s |
| 56K | — | 670 tok/s |

这组数字曾经被算错过一次：早期测得「14.2K → 9.8s / 1455 tok/s」，后来发现是
prompt 逐级包含、**前缀被复用了**，不是真的全量 prefill。改成互不包含的 prompt 重测后
才是上表。这类「看起来更快」的假象在本地推理里很常见，写数字时必须说明 prompt 是否包含关系。

### 12.3 压缩

| 项 | 值 |
|---|---|
| 40 轮模拟会话 | 22176 tok → 1440 tok |
| 压缩耗时 | 11.0s（摘要 96 字） |
| 压缩后第一轮 | 1913 tok / 3.95s |
| 之后每轮 | 0.17s |

### 12.4 体积

| 阶段 | 大小 |
|---|---|
| `go build`（无优化） | 7.49 MB |
| `-trimpath -ldflags="-s -w"` | 7.49 MB（本项目几乎无调试符号冗余） |
| `upx --best --lzma` | **2.27 MB（31.8%）** |

### 12.5 与外部端点

用本地假 OpenAI 兼容服务验证过（不是估计）：服务端实测收到
`Authorization: Bearer …`、**无** `chat_template_kwargs`、`stream_options.include_usage=true`、
`tools=9`；分片下发的 `write` 参数被正确拼接并落盘；第二轮 `done` 走通。
真实 DeepSeek 端点在没有 key 的情况下冒烟到 `HTTP 401 Authentication Fails`，说明鉴权头确实发出。

---

## 13. 已知限制与后续方向

| 限制 | 现状 | 可能的做法 |
|---|---|---|
| `batch` 只作用于文件 | 目录改名要靠 `run mv`（实测多花 9 步） | 加 `mode:"dir"`，但要处理「改名后 pattern 失效」 |
| `grep` 是 RE2 | 无 lookahead/反向引用 | 可选走 `run grep -P`（牺牲零依赖） |
| `read` 不分块 | 一次 200 行，>4MB 拒绝 | 加 `read --around` 按匹配行取窗口 |
| 无 git 集成 | 改动不自动 commit | `/diff`、`/commit` 两个命令（不改工具集） |
| 单轮串行 | 一次只跑一个工具 | 小模型并行调用质量差，暂不做 |
| 压缩丢细节 | 300 字纪要答不出「改了哪一行」 | 纪要里保留 `file:line` 索引 |
| 远程统计是近似 | usage + 墙钟反推 | 若能拿到 `x-ratelimit`/`usage.per_second` 再换 |

---

## 14. 扩展指南

**加一个工具**（三步）：

1. `toolsJSON`（`main.go:82`）加 schema——描述里写清「什么时候用」，小模型看的就是这段；
2. `doTool`（`main.go:589`）加分支，返回字符串（第一行就该是结论，错误也要可操作）；
3. 若涉及路径，先 `resolve(root, p)`；若输出可能很长，外面已有 `smartTrim`/`truncate` 兜底。

不必改 `parseTextCall` 的白名单（只有 5 个工具走正文兜底，新的走原生即可）。

**加一个端点**：往 `miniagent.json` 的 `providers` 加一项即可，字段见 README。
只有一种情况要写代码：该厂商的「关思考」参数不是三种口径之一——在 `buildBody`
（`llmconfig.go:369`）的 switch 里加一个分支，并在 `/thinking` 的提示里补一句。

**换模型量化**：改 `provider.model` 即可；`/models` 可以先确认服务端认不认这个名字。

---

## 15. 文件地图

| 文件 | 行数 | 职责 | 关键符号（行号） |
|---|---:|---|---|
| `main.go` | 1764 | 协议、循环、工具分发、REPL、命令 | `chatStream`(232) `doTool`(589) `agentTurn`(932) `doCommand`(1305) `repl`(1550) `main`(1641) |
| `tools_fs.go` | 552 | 零依赖文件层 | `globMatch`(38) `globWalk`(104) `doGrep`(179) `doBatch`(262) |
| `interactive.go` | 326 | Win32 行编辑 + 管道降级 | `consoleReadLine`(205) `redraw`(189) `stripEsc`(134) |
| `compact.go` | 194 | 摘要压缩 | `chatPlain`(50) `compactHistory`(140) `summaryMarker`(24) |
| `llmconfig.go` | 454 | 端点配置 | `Provider`(35) `loadLLM`(248) `buildBody`(369) `effThinkMode`(75) |
| `miniagent.json` | 41 | 端点配置本体 | 4 个模板：local / deepseek / deepseek-r1 / ollama |
| `layout_test.go` | 90 | Win32 结构体布局断言 | `unsafe.Offsetof` 钉死 4/10/16/20 |
| `llmconfig_test.go` | 197 | 配置/口径/请求体单测 | `TestConfigRoundTrip` `TestBuildBody` |
| `tools_fs_test.go` | 260 | glob 语义、batch 安全、grep | 表驱动 |
| `compact_bench_test.go` | 109 | 压缩代价基准（`-tags bench`） | 需 8080 在线 |

核对方式：

```bash
grep -n "func agentTurn" main.go          # 行号漂了就用函数名重新定位
go test ./...                            # 单测含布局断言与 batch 安全
go test -tags bench -run TestCompactBench -v   # 需要 8080 在跑
```
