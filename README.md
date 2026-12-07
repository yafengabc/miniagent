# miniagent

给 15B 级本地小模型用的极简 coding agent，针对 **Go / C** 项目调优。

零依赖、纯标准库，`go build` 出来就是一个 2.27MB 的 exe，拷到任何 Windows 机器都能跑（不需要 bash / python / grep）。**默认进交互模式**，工作目录就是当前目录。

LLM 端点是配置项：默认连本地 llama-server，也可以一个 `/provider` 切到 DeepSeek / OpenAI / OpenRouter / Ollama 这类 OpenAI 兼容端点。

实现细节（模块边界、流式解析、复读检测、压缩算法、每个坑的根因）见 **[DESIGN.md](DESIGN.md)**。本文只讲怎么用。

```
cd D:\Projects\goc
D:\llm-deploy\miniagent\miniagent.exe
```

## 为什么它比通用 agent 框架快

通用框架（WorkBuddy / Claude Code 这类）的首轮 prompt 是 1~2 万 token：几段系统提示 + 几十个工具定义 + MCP schema。小模型在这个体量下会慢、会选错工具、会迷路。

这里反着做：

| 项 | 通用框架 | miniagent |
|---|---|---|
| 系统提示 | 1~2 万 token | ~400 token（含环境卡片） |
| 工具数 | 几十个 | 9 个 |
| 思考模式 | 可能开启 | 默认关（实测省 60 倍 token） |
| 上下文 | 每轮重建/压缩 | 只 append，前缀缓存命中 |
| 工具输出 | 原样回填 | 编译错误按行裁剪后再回填 |

实测 decode 稳定在 **75~77 tok/s**（Q4_K_M，192K 上下文，Arc B580），和裸跑 API 的 77 tok/s 基本一致——agent 层几乎没有额外开销。

## 构建

```bash
cd D:\llm-deploy\miniagent
go build -trimpath -ldflags="-s -w" -o miniagent.exe .
upx --best --lzma miniagent.exe    # 7.49 MB -> 2.27 MB (31.8%)
```

跑测试（含 Win32 结构体布局校验、上下文裁剪、转义序列剥离）：

```bash
go test ./...
```

## 用法

### 交互模式（不带任务参数就进）

```bash
cd D:\Projects\goc
D:\llm-deploy\miniagent\miniagent.exe
```

```
miniagent  ·  小模型 coding agent（交互模式）
dir   D:\Projects\goc
llm   local · 127.0.0.1:8080
model minicpm5-q4km  |  steps 12  |  think false  |  工具 9 个
输入任务回车交给 agent；!命令 直接跑 shell；/help 看命令；exit 退出

goc > go test ./... 失败了，修好 let 表达式的边界判断
[step 1] 生成中...
[stats] 首token 0.21s | prefill 27 tok @ 165 tok/s | 生成 34 tok @ 77.1 tok/s | 0.5s
[tool] run {"cmd":"go test ./..."}
[out] [exit 1] ⏎ --- FAIL: TestLet (0.00s)
...
最终答复：
...
------------------------------------------------------------
本轮 13.6s | 步数 10 | prompt 1718 tok | 生成 502 tok | 平均 37.0 tok/s
------------------------------------------------------------

goc > 再给这个函数加个中文注释
[step 1] 生成中...
...
本轮 3.5s | 步数 4 | prompt 292 tok | 生成 155 tok | 平均 43.7 tok/s
```

关键行为：

- **上下文跨轮保留**，第二轮直接接着第一轮的文件内容、路径、报错继续，不用重复交代。实测第二轮 prompt 只有 292 tok（第一轮 1718），前缀缓存全命中。
- **工作目录 = 启动时的当前目录**，之后用 `/cd` 或 `cd` 切换。
- **Ctrl+C 中断当前轮**：撤回本轮追加的消息、回到提示符，进程不退出。这样不会留下「assistant 带 tool_calls 但缺 tool 结果」的残缺历史（那种历史会让下一轮请求直接被服务端拒绝）。
- **管道输入自动降级**：`printf '/help\nexit\n' | miniagent.exe` 也能跑，方便脚本化。
- 历史存 `%USERPROFILE%\.miniagent_history`（最多 200 条），方向键可翻。

| 命令 | 说明 |
|---|---|
| `/help` | 帮助 |
| `/clear` `/new` | 清空对话上下文与纪要 |
| `/compact` | 把早期对话压成纪要（省上下文，保住结论） |
| `/auto on\|off` | 超过阈值时是否自动压缩（默认开，60K tok） |
| `/cd <path>` / `cd <path>` | 切工作目录；不带参数显示当前 |
| `/provider` | 列出所有 LLM 端点（`*` 为当前） |
| `/provider <n>` | 切端点，如 `/provider deepseek`；上下文保留 |
| `/url <url>` | 改当前端点 URL |
| `/key <key\|env:VAR>` | 改 API key；不带参数显示掩码 |
| `/model [name]` | 切模型名 |
| `/thinking on\|off`（`/think`） | 思考模式 |
| `/models` | 拉端点的 `/models` 列表，顺便验证密钥 |
| `/test` | 发一条最小请求验证连通性 |
| `/config [path]` | 显示当前端点配置；带 path 则落盘 |
| `/steps <n>` | 单轮最大步数 |
| `/quiet on\|off` | 是否打印模型流式正文 |
| `/stats` | 上下文条数、轮数、估算 token、纪要字数 |
| `!<cmd>` | 直接跑 shell，不经过模型（`!ls`、`!git status`） |
| `exit` `/quit` | 退出 |

编辑按键：`←/→` 移动、`Home/End`、`↑/↓` 翻历史、`Ctrl+U` 清行、`Ctrl+L` 清屏、`Esc` 清空当前行、`Ctrl+D` 退出。
上下文管理是三级：工具输出截断 → 60K 时摘要压缩 → 90K 时整轮丢弃兜底（详见下一节）。

> 行编辑依赖 Win32 `ReadConsoleInputW`。在 Git Bash/mintty 里 stdin 不是真控制台，会走降级路径（没有方向键历史），要完整体验请用 Windows Terminal 或 cmd。

### 一次性模式

```bash
# 修 bug
miniagent "go test ./... 失败了，修复让测试通过，不要改测试文件" -dir ./proj

# 写新东西
miniagent "写个 count.py 统计单词频率，支持 --top N，用 sample.txt 验证" -dir ./tmp

# C 项目
miniagent "编译并运行（gcc -Wall -Wextra -o t.exe t.c sum.c），输出应该是 10" -dir ./tmp
```

| 参数 | 说明 |
|---|---|
| `-dir` | 工作目录，默认当前目录；agent 的所有路径操作被限制在此目录内 |
| `-provider` | 端点名（配置里 `providers` 的键），如 `-provider deepseek` |
| `-config` | 配置文件路径；默认按 exe 同目录 → 当前目录 → `~/.miniagent/config.json` 查找 |
| `-steps` | 最大步数，默认 12 |
| `-model` | 覆盖模型名（默认取端点配置） |
| `-url` | 覆盖端点 URL（默认取端点配置） |
| `-api-key` | 覆盖 API key（建议改用环境变量，避免留在命令行历史里） |
| `-max-tokens` | 单步生成上限，`0` 表示取端点配置（默认 900） |
| `-temp` | temperature，负值表示取端点配置（默认 0.2） |
| `-think` | 开启思考（仅对支持思考参数的端点生效） |
| `-quiet` | 不打印模型流式正文 |
| `-auto-compact` | 上下文超阈值时自动摘要压缩，默认 true |
| `-compact-at` | 自动压缩的估算 token 阈值，默认 60000 |
| `-keep-turns` | 压缩时保留最近几轮原文，默认 2 |
| `-h` / `-help` | 打印参数说明 |

## 接入外部模型（DeepSeek 等）

端点写在 exe 同目录的 `miniagent.json` 里（和 exe 一起拷走就是一份可带走的配置）：

```json
{
  "default": "local",
  "providers": {
    "local": {
      "url": "http://127.0.0.1:8080/v1/chat/completions",
      "model": "minicpm5-q4km"
    },
    "deepseek": {
      "url": "https://api.deepseek.com/v1/chat/completions",
      "model": "deepseek-chat",
      "api_key": "env:DEEPSEEK_API_KEY",
      "max_tokens": 4096,
      "think_mode": "none",
      "stream_usage": true,
      "timeout_sec": 120
    },
    "deepseek-r1": {
      "url": "https://api.deepseek.com/v1/chat/completions",
      "model": "deepseek-reasoner",
      "api_key": "env:DEEPSEEK_API_KEY",
      "max_tokens": 8192,
      "timeout_sec": 300
    }
  }
}
```

用法：

```bash
# 环境变量里放 key，配置里只写 env:VAR，避免明文
export DEEPSEEK_API_KEY=sk-xxxx

miniagent.exe -provider deepseek            # 直接用远程端点
miniagent.exe                               # 进交互后 /provider deepseek 也能切
```

`/provider` 打印的列表里会显示 host、模型、思考参数口径和密钥状态：

```
[llm] 可用端点（* 为当前）：
    deepseek     api.deepseek.com    deepseek-chat      think=none     key=sk-a...f9c2
  * local        127.0.0.1:8080      minicpm5-q4km      think=template key=(未配置)
```

### 字段

| 字段 | 默认 | 说明 |
|---|---|---|
| `url` | — | OpenAI 兼容的 chat/completions 端点 |
| `model` | — | 模型名 |
| `api_key` | — | 裸值，或 `env:VAR` / `${VAR}` / `$VAR` 引用环境变量 |
| `temperature` | 0.2 | |
| `max_tokens` | 900 | 单步生成上限 |
| `think` | false | 思考开关 |
| `think_mode` | 本地 `template`、远程 `none` | 见下 |
| `stream_usage` | 远程 true、本地 false | 请求 `stream_options.include_usage`，用 usage 出统计 |
| `timeout_sec` | 600 | 单次请求超时 |
| `headers` | — | 额外 HTTP 头（Azure 的 `api-key`、代理鉴权等） |
| `body` | — | 原样并入请求体的 JSON，兜底用 |

密钥解析顺序：配置里的 `api_key` → 按域名猜的环境变量（`api.deepseek.com` → `DEEPSEEK_API_KEY`，另有 `OPENAI_API_KEY`/`OPENROUTER_API_KEY`/`MOONSHOT_API_KEY`/`DASHSCOPE_API_KEY`/`ARK_API_KEY` 等）→ `MINIAGENT_API_KEY`。

### 思考参数口径（think_mode）

不同厂商的关思考方式不一样，这是接外部模型最容易踩的坑：

| 值 | 发出的参数 | 适用 |
|---|---|---|
| `template` | `chat_template_kwargs: {"enable_thinking": bool}` | llama.cpp（本地默认） |
| `effort` | `reasoning_effort: "high"` / `"low"` | 支持该字段的网关 |
| `none` | 不发任何思考参数 | OpenAI 系（对未知字段会 400） |

远程端点默认 `none`，所以 `/thinking` 对它们只是记录状态、不改请求（会打一行提示）。需要发 `reasoning_effort` 的网关把 `think_mode` 设成 `effort`。

### 统计口径的差别

本地 llama-server 在流里带 `timings`（真实的 prefill / decode 速率）。远程端点只有 `usage`，所以统计行会退化成用 usage + 墙钟时间反推的近似值，并标注「usage 口径」：

```
[stats] 首token 1.02s | prefill 1533 tok @ 1500 tok/s | 生成 214 tok @ 46.8 tok/s | 4.7s（usage 口径，速率为近似值）
```

### 换端点时要注意的

- **上下文不用清**。消息格式与端点无关，`/provider` 之后直接接着聊；但换模型后原有的工具调用习惯未必还成立，踩坑就 `/clear`。
- **`deepseek-reasoner` 不支持 Function Calling**，接进来只会输出正文、调不动工具，做 agent 请用 `deepseek-chat`。
- **远程端点没有前缀缓存可依赖**（OpenAI/DeepSeek 自己会做上下文缓存但不保证），每轮 prompt 就是实打实的钱；`/compact` 的 60K 阈值按本地窗口定的，远程可以调小（`-compact-at 30000`）。
- 外部 API 偶发 429/5xx，`chatStream` 在还没读到内容时会自动重试一次（1.5s 后），重试信息以 `[retry]` 打出来。

## 上下文压缩

三级策略，从轻到重：

| 层 | 触发 | 做什么 | 代价 |
|---|---|---|---|
| 工具输出截断 | 每次工具返回 | `run` 输出按报错行裁到 80 行、单条回填 ≤6000 字符、`read` 一次 200 行 | 无 |
| **摘要压缩** `/compact` | 手动，或估算 >60K tok 自动 | 早期轮次交给模型压成 ≤300 字纪要塞回 system，最近 2 轮保留原文 | 一次性 ~15s + 下一轮重算 prefill |
| 整轮丢弃 | 估算 >90K tok 兜底 | 直接扔掉最早对话 | **信息不可恢复** |

实测（40 轮模拟会话，Q4_K_M + 192K @8080，`go test -tags bench -run TestCompactBench`）：

```
构造 40 轮，估算 22176 tok
预热（全量 prefill）: prompt=19716 tok | 485 tok/s | 首 token 40.8s
增量（缓存命中）    : prompt=18 tok    | 首 token 0.21s
压缩               : 22176 tok → 1440 tok | 耗时 11.0s | 摘要 96 字
压缩后首轮         : prompt=1913 tok  | 首 token 3.95s
压缩后增量         : prompt=16 tok    | 首 token 0.17s
```

摘要长这样（同一套会话，模型自己压的）：

> 已依次修好 handler_1.go 至 handler_38.go 的边界判断，每轮均先读取文件确认现状，再修改并跑测试确认通过。文件路径均为相对路径，未提供完整目录。未发现其他未完成事项。

**保住了**：改过哪些文件、每轮干了什么、结论。**丢掉了**：具体代码、报错原文、每步工具返回。

**代价的真相**：压缩改写了 system 提示 → 前缀缓存从第一个 token 起失效，紧接着那一轮要重算整段 prefill（本例 1.9K → 3.95s，保留轮次越大越贵），之后恢复 0.2s 增量。压缩请求本身的成本被 `maxTranscriptChars = 26000` 卡住（每条消息限 300 字、工具结果限 200 字），所以哪怕 200 轮也稳定在 10~15s，不会线性恶化。

会话不长时根本到不了 60K，可以 `/auto off` 关掉自动压缩，只在需要时手打 `/compact`。

## 零依赖：单 exe 拷着就能走

核心能力全部用标准库实现，**不依赖 bash / grep / sed / find / python**：

| 能力 | 工具 | 外部依赖 |
|---|---|---|
| 找文件（支持 `**` 递归） | `glob` | 无 |
| 搜文件内容 | `grep`（Go RE2 正则） | 无 |
| 批量改名/移动/复制/删除/改内容 | `batch` | 无 |
| 读 / 写 / 局部改 | `read` / `write` / `edit` | 无 |
| 列目录 | `ls` | 无 |
| 编译、跑测试、git | `run` | 本机工具链（go/gcc/git） |

`run` 是**唯一**需要外部程序的通道——它存在的意义就是调 `go build` / `gcc` / `git`，不是拿来拼 shell 循环的。启动时会探测 shell 类型写进提示词：有 bash 就说 `shell=bash`，只有 `cmd.exe` 就说「用 Windows 命令语法」，避免模型在 cmd 上写 `ls && $(...)`。

实测把 `PATH` 砍到只剩 `C:\Windows\System32`（等价于没装 Git Bash、没装 Python 的机器）：

| 任务 | 步数 | 耗时 | 结果 |
|---|---:|---:|---|
| 4 个 `.txt` 改 `.md`（含 1 个同名 `.md` 陷阱） | 6 | 7.5s | 改名 4 个，`5.md` 原样未覆盖 |
| grep 找含 `TODO` 的文件 | 2 | 1.1s | 4 处全中 |

这就是「能直接拷着走」的实际含义：把 `miniagent.exe` 扔到一台干净的 Windows 上，改文件名、批量替换、搜代码都能用；只有编译要装编译器。

## 工具集（9 个）

| 工具 | 作用 |
|---|---|
| `ls(path)` | 列目录 |
| `read(path, start, end)` | 读文件行段，带行号 |
| `edit(path, old, new)` | 局部替换，`old` 必须唯一匹配 |
| `write(path, content)` | 整篇写入（新建文件用） |
| `glob(pattern)` | 按通配符找文件，`**` 跨目录 |
| `grep(pattern, glob)` | 按正则搜内容，返回 `路径:行号: 内容` |
| `batch(op, pattern, ...)` | 批量：rename / move / copy / delete / replace |
| `run(cmd)` | 执行外部命令（go/gcc/git） |
| `done(answer)` | 任务完成 |

`edit` 是给 Go/C 项目加的关键一个：`goc` 那种几百行的文件不可能整篇 read 再整篇 write，局部替换才现实。匹配不到或多处匹配会明确报错让模型补上下文。

### batch 的三条安全设计

1. **`dry_run` 默认 true**，第一次调用只返回计划清单，模型看过之后再传 `false` 才真正动手。
2. **`delete` 首次强制 DryRun**——即使模型直接传 `dry_run=false`，第一次也只给清单，第二次才删。实测小模型确实会跳过 dry_run，这条兜底挡的就是这个。
3. **目标已存在一律跳过，不覆盖**。改名时 `a.txt -> a.md` 若 `a.md` 已存在，就跳过并报告；没有「覆盖」选项，要覆盖得显式先 delete。

`pattern` 里出现 `..` 直接拒绝；遍历自动跳过 `.git` / `node_modules` / `__pycache__` / `target`。

## 针对 Go / C 的几处设计

**1. 环境卡片写进系统提示。** 启动时探测本机工具链，生成一行：

```
环境：shell=bash | Go go1.27.1 | gcc 16.2.0 (ucrt64) | clang 21.1.0 | 无 make，要用 mingw32-make | Python=py -3
```

小模型最爱在这上面试错——本机没有 `make` 只有 `mingw32-make`，不告诉它就会连试三次。探测成本约 1 秒（每次启动一次），换来的是整轮不跑偏。

**2. 编译错误按行裁剪。** gcc 的宏/模板错误能刷几百行，全塞进去会把 15B 模型淹掉。`smartTrim` 保留前 8 行 + 所有命中 `error|undefined|cannot|FAIL|fatal` 的行 + 末 3 行：

```
[exit 1]
src.c:12:9: error: 's' undeclared (first use in this function)
  ...（省略无关输出，只保留报错行）
```

**3. Python 从「必需」降级为「可选」。** 早先批量操作靠 Python 脚本，于是提示词里专门有一条「运行 Python 必须用 `py -3`」。现在批量走 `batch`，Python 只作为「有就用」的增强：探测到就写进环境卡片，没有就明确写「无 Python（不要写 python 脚本来干活）」。

**4. 命令环境隔离。** 子进程环境里剔掉 `PYTHONPATH`/`PYTHONHOME`（WorkBuddy 会把自己的 shim 路径注进去），并用 `bash -c` 而不是 `bash -lc`——登录 shell 会加载 `/etc/profile`，把 MSYS2 的路径再污染一遍。

**5. 复读防护。** 小模型会把同一个工具调用原样重复到步数烧光——实测在一次批量改名里连续重复了 10 次完全相同的 `batch`。按「工具名 + 规范化参数」算签名，连续 3 次拦截并提示「结果不会变，直接 done」，连续 5 次中止本轮。

## 实测（Q4_K_M + 192K @8080）

| 任务 | 步数 | 耗时 | prompt | 生成 | 平均 |
|---|---:|---:|---:|---:|---:|
| 建 fizzbuzz.py 并运行 | 3 | 4.8s | 866 | 176 | 36.4 tok/s |
| 修 Python 三个 bug | 5 | 6.9s | 1090 | 273 | 39.7 tok/s |
| 写 word-count CLI（argparse） | 5 | 7.1s | 933 | 305 | 42.9 tok/s |
| **修 Go 测试失败**（fib 边界） | 5 | 7.6s | 1328 | 213 | 27.9 tok/s |
| **修 C 未初始化变量** | 7 | 9.0s | 1271 | 335 | 37.1 tok/s |
| **批量改名**（6 个 `.txt`→`.md`，1 个已存在） | 3 | 2.6s | 227 | 122 | 47.7 tok/s |
| **批量移动**（2 个 `.log` 到 archive） | 2 | 1.9s | 123 | 102 | 53.5 tok/s |
| **批量改 import**（`oldpkg`→`newpkg` + 目录改名） | 12 | 16.6s | 2499 | 531 | 32.0 tok/s |

单步 decode 稳定 75~77 tok/s。首 token 2.0~2.8s（系统提示 + 工具定义约 1300 token 的 prefill），之后每轮只补增量，0.2s 就能出首 token。

**批量主线是 3 步 2.6 秒**——第一版这里跑崩了：12 步耗尽没给结论。三处修复才落地：`rename` 缺参数时返回完整示例（模型一次就学会）、「全部跳过」时明确说「无需操作，直接 done」（原来只说「成功 0 项」，模型误判没做成，连续重试 10 次）、以及复读防护兜底。

「改 import」那条 12 步偏多，原因值得记：`replace` 只改文件内容，`oldpkg` 这个**目录名**得靠 `run mv` 单独改；模型先 `go build` 撞了 `package demo/newpkg is not in std`，回头读了两个文件才想明白是目录名没改。`batch` 只作用于文件，这条在工具描述里已写明。

对比同一台机器上 WorkBuddy 接同一模型：工具定义 40+ 个、系统提示上万 token，单轮首 token 10s 起步。

## 已知限制

- **模型会先 `ls` 一遍**，哪怕任务里已经点名了文件。这是小模型的习惯，肉眼可见但改不掉，损失 1 步。
- **`batch` 只作用于文件**，改目录名要用 `run mv`（cmd 下是 `move`）。这是当前「零依赖」唯一漏掉的一环：没有 bash 的机器上要靠 cmd 内建 `move`，能用但不如 `batch` 稳。
- **`grep` 用的是 Go RE2 正则**，不支持 lookahead/lookbehind 和反向引用。要 PCRE 语义得走 `run` 调本机 grep。
- **不分 chunk 读大文件**：`read` 一次最多 200 行，文件超过 4MB 直接拒绝（提示改用 grep）。
- **没有 git 集成**，改动不会自动 commit。
- **步数上限就是上限**，跑满步数没 `done` 会报 warn，一次性模式下 exit 1。
- `run` 拦了明显的递归删除/格式化命令（`rm -rf /`、`format c:` 这类），但**不是沙箱**——工作目录内的命令放行，自己注意。
- **行编辑不支持多行输入 / 语法高亮 / Tab 补全**，长任务请拆成几句话分轮给。
- **压缩后细节会丢**：纪要只有 300 字，问「上一步你把哪一行改成了什么」这类问题答不出来，得让它重新 `read`。压缩过的会话也不能替代 `git diff`。
- **只认 OpenAI 兼容协议**（`/v1/chat/completions` + `tools`），Anthropic / Gemini 原生协议得走各自网关转换。
- **远程端点的 token 统计是近似值**：没有 `timings`，只能用 `usage` 和墙钟时间反推速率。

## 文件

| 文件 | 内容 |
|---|---|
| `DESIGN.md` | 实现文档：架构、协议解析、循环不变式、工具/上下文/配置设计、实测数据、扩展指南 |
| `main.go` | 协议结构、流式请求、read/write/edit/run/ls 实现、一轮任务的主循环、REPL 与斜杠命令 |
| `llmconfig.go` | 端点配置：JSON 读写、provider 切换、密钥/环境变量解析、请求体拼装（思考参数/usage/自定义 body） |
| `miniagent.json` | 端点配置本体（内置 `local` / `deepseek` / `deepseek-r1` / `ollama` 四个模板） |
| `tools_fs.go` | 零依赖文件层：`**` glob 匹配器、遍历器、`glob` / `grep` / `batch` 三个工具 |
| `interactive.go` | Win32 `ReadConsoleInputW` 行编辑器（方向键历史、行内编辑）+ 管道降级 |
| `compact.go` | 上下文摘要压缩：转写、限长、合并旧纪要、替换 system |
| `layout_test.go` | 结构体布局/裁剪/转义剥离的单元测试（`go test ./...`） |
| `llmconfig_test.go` | 配置解析/落盘往返、环境变量展开、思考参数口径、请求体字段的单元测试 |
| `tools_fs_test.go` | glob 语义表驱动测试、batch dry_run/跳过/强制确认、grep 与二进制跳过 |
| `compact_bench_test.go` | 压缩代价基准（`-tags bench`，需 8080 在线，不进常规测试） |

## 和 WorkBuddy 接入怎么配合用

两边不是替代关系：

- **WorkBuddy + 本地模型**：适合对话式、要读资料库/文档/多模态的活儿，代价是 prompt 重、首 token 10s+。
- **miniagent**：适合"改一个文件、跑一次测试、看一次编译"这种高频短回合，4~9 秒一件事。

同一个模型，两条链路，按任务挑。
