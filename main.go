// miniagent —— 给 15B 级小模型用的极简本地 coding agent
//
// 为什么它能跑得快（对比通用 agent 框架）：
//  1. 系统提示 ~250 token，通用框架是 1~2 万（系统提示 + 几十个工具定义）
//  2. 只有 9 个工具、参数基本是字符串，schema 极简，小模型不容易选错
//  3. 默认 enable_thinking=false，实测可省 60 倍 token
//  4. 上下文只 append 不改写 → llama-server 前缀缓存命中，每轮只 prefill 增量
//  5. 工具输出硬截断，防止一次 read 把 20K token 灌进上下文
//
// 用法：
//
//	miniagent                                  交互模式，工作目录 = 当前目录
//	miniagent "在这个目录建一个 fizzbuzz.py 并运行验证"   一次性任务
//	miniagent "修复 test.py 里的 bug" -dir ./proj -steps 16
//
// 交互模式下：直接输任务回车 → agent 跑一轮；!cmd 直接跑 shell；/help 看命令。
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	// 单条工具回填上限（约 1.5K token）
	toolOutMax = 6000
	// 单步生成上限（provider 未配置时的兜底）
	stepMaxTokens = 900
	// shell 命令超时
	cmdTimeout = 180 * time.Second
)

const systemPrompt = `你是 Go / C 语言项目的编码助手，工作目录 %s。
%s

工具（每一步只调一个）：
- ls(path=".")                   列目录
- read(path, start, end)         读文件行段
- edit(path, old, new)           局部替换，old 必须唯一匹配
- write(path, content)           整篇写入（新建文件用）
- glob(pattern)                  按通配符找文件，例 **/*.go
- grep(pattern, glob)            按正则搜内容，返回 路径:行号: 内容
- batch(op, pattern, ...)        批量改名/移动/复制/删除/改内容
- run(cmd)                       执行外部命令（go/gcc/git 等）
- done(answer)                   任务完成时调用

验证方式：
- Go：go build ./... / go test ./... / go vet ./...
- C ：gcc -Wall -Wextra -o out src.c（多文件把 .c 全列上）

规则（务必遵守）：
1. 找文件用 glob，搜内容用 grep，看目录用 ls。这三个都是内建的，
   不要用 run 调 ls / cat / find / grep / sed —— 目标机器上未必有这些命令。
2. 批量操作（改名、移动、替换）用 batch，不要拼 shell 循环。
   batch 返回的清单一栏一项，那就是执行结果，不需要再 ls 或 run 复查，直接 done。
   batch 若只返回计划（DryRun），确认无误后传 dry_run=false 再执行一次。
3. 命令已经在工作目录里执行，不要写 cd。
4. 改已有文件用 edit，不要整篇 write 覆盖。
5. 编译报错先看第一条 error，一次改一处，不要连改一堆。
6. 命令失败时读报错再修，不要原样重试同一条命令。
7. 任务完成立刻调 done；同一个事实不要验证两次。
8. 不要在正文里写工具调用，只通过工具做。`

var toolsJSON = json.RawMessage(`[
{"type":"function","function":{"name":"ls","description":"列出目录内容","parameters":{"type":"object","properties":{"path":{"type":"string","description":"目录路径，默认 ."}},"required":[]}}},
{"type":"function","function":{"name":"read","description":"读取文件的指定行段","parameters":{"type":"object","properties":{"path":{"type":"string"},"start":{"type":"integer","description":"起始行，从 1 开始"},"end":{"type":"integer","description":"结束行（含）"}},"required":["path"]}}},
{"type":"function","function":{"name":"edit","description":"局部替换文件中的一段文本","parameters":{"type":"object","properties":{"path":{"type":"string"},"old":{"type":"string","description":"要被替换的原文，必须唯一匹配"},"new":{"type":"string","description":"替换后的文本"}},"required":["path","old","new"]}}},
{"type":"function","function":{"name":"write","description":"写入文件（整体覆盖，新建文件用）","parameters":{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"}},"required":["path","content"]}}},
{"type":"function","function":{"name":"glob","description":"按通配符查找文件（支持 **），返回相对路径","parameters":{"type":"object","properties":{"pattern":{"type":"string","description":"例 **/*.go、**/*_test.go、src/**/*.c"},"limit":{"type":"integer","description":"最多返回多少个，默认 200"}},"required":["pattern"]}}},
{"type":"function","function":{"name":"grep","description":"按正则搜索文件内容，返回 路径:行号: 内容","parameters":{"type":"object","properties":{"pattern":{"type":"string","description":"Go RE2 正则，不支持 lookahead"},"glob":{"type":"string","description":"限定文件范围，默认 **/*"},"ignore_case":{"type":"boolean"},"limit":{"type":"integer","description":"最多多少处，默认 80"}},"required":["pattern"]}}},
{"type":"function","function":{"name":"batch","description":"批量操作文件（只作用于文件，不改目录名；目录改名用 run）。默认 dry_run 只返回计划","parameters":{"type":"object","properties":{"op":{"type":"string","description":"rename（改文件名）| move（移动）| copy（复制）| delete（删除）| replace（改内容）"},"pattern":{"type":"string","description":"glob，例 **/*.txt"},"find":{"type":"string","description":"rename/replace 用：要查找的内容"},"replace":{"type":"string","description":"rename/replace 用：替换成什么"},"to":{"type":"string","description":"move/copy 用：目标目录"},"regex":{"type":"boolean","description":"replace 是否按正则匹配，默认 false（字面量）"},"dry_run":{"type":"boolean","description":"默认 true 只列计划；确认无误后传 false 才真正执行"},"limit":{"type":"integer","description":"最多处理多少个，默认 1000"}},"required":["op","pattern"]}}},
{"type":"function","function":{"name":"run","description":"执行外部命令（go/gcc/git 等工具链），走本机 shell","parameters":{"type":"object","properties":{"cmd":{"type":"string"}},"required":["cmd"]}}},
{"type":"function","function":{"name":"done","description":"任务完成","parameters":{"type":"object","properties":{"answer":{"type":"string","description":"给用户的最终说明"}},"required":["answer"]}}}
]`)

// ---------------------------------------------------------------- 终端颜色

var (
	kernel32           = syscall.NewLazyDLL("kernel32.dll")
	procGetConsoleMode = kernel32.NewProc("GetConsoleMode")
	procSetConsoleMode = kernel32.NewProc("SetConsoleMode")
)

type palette struct{ dim, cyan, green, yellow, red, bold, off string }

var clr palette

func enableANSI() {
	h, err := syscall.GetStdHandle(syscall.STD_OUTPUT_HANDLE)
	if err != nil {
		return
	}
	var mode uint32
	if r, _, _ := procGetConsoleMode.Call(uintptr(h), uintptr(unsafe.Pointer(&mode))); r == 0 {
		return
	}
	procSetConsoleMode.Call(uintptr(h), uintptr(mode|0x0004)) // ENABLE_VIRTUAL_TERMINAL_PROCESSING
}

func initPalette() {
	isTTY := false
	if fi, err := os.Stdout.Stat(); err == nil {
		isTTY = fi.Mode()&os.ModeCharDevice != 0
	}
	if !isTTY {
		clr = palette{}
		return
	}
	// 光标控制（行编辑重绘）依赖 VT 序列，所以即使 NO_COLOR 也要打开
	enableANSI()
	if os.Getenv("NO_COLOR") != "" {
		clr = palette{}
		return
	}
	clr = palette{"\033[2m", "\033[36m", "\033[32m", "\033[33m", "\033[31m", "\033[1m", "\033[0m"}
}

func say(tag, text, color string) {
	fmt.Printf("%s[%s]%s %s\n", color, tag, clr.off, text)
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	// 回填超限时按字符边界截断，避免切坏 UTF-8
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + fmt.Sprintf("\n... (已截断，原文 %d 字符)", len(r))
}

// ---------------------------------------------------------------- 协议结构

type message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []toolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type toolCall struct {
	ID       string `json:"id,omitempty"`
	Type     string `json:"type,omitempty"`
	Function fnCall `json:"function"`
}

type fnCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type timings struct {
	PromptN            int     `json:"prompt_n"`
	PredictedN         int     `json:"predicted_n"`
	PromptPerSecond    float64 `json:"prompt_per_second"`
	PredictedPerSecond float64 `json:"predicted_per_second"`
}

type usageInfo struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type streamChunk struct {
	Choices []struct {
		Delta struct {
			Content   string `json:"content"`
			ToolCalls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
	} `json:"choices"`
	Usage   *usageInfo `json:"usage"`
	Timings *timings   `json:"timings"`
}

type turn struct {
	Content string
	Calls   []toolCall
	Timings *timings
	Usage   *usageInfo
	TTFT    time.Duration
	Wall    time.Duration
	// timings 是本地 llama-server 专有字段；远程端点只能拿 usage，
	// 速率是按墙钟时间反推的近似值，展示时要区分口径。
	StatsFromUsage bool
}

// ---------------------------------------------------------------- HTTP 流式

var httpClient = &http.Client{Timeout: 10 * time.Minute}

// cancelTurn 保存当前轮次的取消函数，Ctrl+C 时由信号协程调用
var cancelTurn atomic.Value

func retryableStatus(code int) bool {
	switch code {
	case 408, 409, 425, 429, 500, 502, 503, 504:
		return true
	}
	return false
}

// chatStream 发一次流式请求。maxTokens<=0 时取 provider 的配置值。
// 遇 429/5xx 且尚未读到内容时重试一次——外部 API 偶发限流很常见。
func chatStream(ctx context.Context, p *Provider, msgs []message, maxTokens int, show bool) (*turn, error) {
	if maxTokens <= 0 {
		maxTokens = p.effMaxTokens()
	}
	body, err := buildBody(p, msgs, maxTokens, true, true)
	if err != nil {
		return nil, err
	}
	hdrs := headersFor(p)

	if d := p.effTimeout(); d > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, d)
		defer cancel()
	}

	t0 := time.Now()
	var resp *http.Response
	for attempt := 1; ; attempt++ {
		req, rerr := http.NewRequestWithContext(ctx, "POST", p.URL, bytes.NewReader(body))
		if rerr != nil {
			return nil, rerr
		}
		for k, v := range hdrs {
			req.Header.Set(k, v)
		}
		resp, err = httpClient.Do(req)
		if err != nil {
			if attempt < 2 && ctx.Err() == nil {
				say("retry", "网络错误，1.5s 后重试："+err.Error(), clr.yellow)
				if !sleepCtx(ctx, 1500*time.Millisecond) {
					return nil, ctx.Err()
				}
				continue
			}
			return nil, err
		}
		if resp.StatusCode == 200 {
			break
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2000))
		resp.Body.Close()
		msg := fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
		if attempt < 2 && retryableStatus(resp.StatusCode) && ctx.Err() == nil {
			say("retry", fmt.Sprintf("HTTP %d，1.5s 后重试", resp.StatusCode), clr.yellow)
			if !sleepCtx(ctx, 1500*time.Millisecond) {
				return nil, ctx.Err()
			}
			continue
		}
		return nil, msg
	}
	defer resp.Body.Close()

	tr := &turn{Wall: -1}
	var contentBuf strings.Builder
	type slot struct {
		idx  int
		call *toolCall
	}
	var order []*slot
	byIdx := map[int]*toolCall{}

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), "\r\n")
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(line[5:])
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var ch streamChunk
		if json.Unmarshal([]byte(payload), &ch) != nil {
			continue
		}
		if ch.Timings != nil {
			tr.Timings = ch.Timings
		}
		// OpenAI 风格的 usage 在最后一个 chunk 里（choices 通常为空）
		if ch.Usage != nil && (ch.Usage.PromptTokens > 0 || ch.Usage.CompletionTokens > 0) {
			tr.Usage = ch.Usage
		}
		for _, c := range ch.Choices {
			if c.Delta.Content != "" {
				if tr.TTFT == 0 {
					tr.TTFT = time.Since(t0)
				}
				contentBuf.WriteString(c.Delta.Content)
				if show {
					fmt.Print(c.Delta.Content)
				}
			}
			for _, tc := range c.Delta.ToolCalls {
				if tr.TTFT == 0 {
					tr.TTFT = time.Since(t0)
				}
				call := byIdx[tc.Index]
				if call == nil {
					call = &toolCall{Type: "function"}
					byIdx[tc.Index] = call
					order = append(order, &slot{idx: tc.Index, call: call})
				}
				if tc.ID != "" {
					call.ID = tc.ID
				}
				if tc.Function.Name != "" {
					call.Function.Name = tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					call.Function.Arguments += tc.Function.Arguments
				}
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("读取流失败: %w", err)
	}
	if show && contentBuf.Len() > 0 {
		fmt.Println()
	}

	sort.Slice(order, func(i, j int) bool { return order[i].idx < order[j].idx })
	for _, s := range order {
		tr.Calls = append(tr.Calls, *s.call)
	}
	tr.Content = contentBuf.String()
	tr.Wall = time.Since(t0)

	// 远程端点没有 timings，用 usage 与墙钟时间合成一份，保证统计行不留空
	if tr.Timings == nil && tr.Usage != nil {
		u := tr.Usage
		gen := tr.Wall - tr.TTFT
		if gen <= 0 {
			gen = tr.Wall // 极快响应时 gen 可能算出非正数，退回整段耗时
		}
		tm := &timings{PromptN: u.PromptTokens, PredictedN: u.CompletionTokens}
		if tr.TTFT > 0 && u.PromptTokens > 0 {
			tm.PromptPerSecond = float64(u.PromptTokens) / tr.TTFT.Seconds()
		}
		if gen > 0 && u.CompletionTokens > 0 {
			tm.PredictedPerSecond = float64(u.CompletionTokens) / gen.Seconds()
		}
		tr.Timings = tm
		tr.StatsFromUsage = true
	}
	return tr, nil
}

// sleepCtx 可被取消打断的等待。
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// ---------------------------------------------------------------- 工具实现

var dangerRe = regexp.MustCompile(`(?i)(rm\s+-[a-z]*r[a-z]*f?\s+(/|~|\$HOME|[a-z]:\\))|rmdir\s+/s|rd\s+/s|mkfs|format\s+[a-z]:|shutdown|diskpart|del\s+/[sq]\s+[a-z]:\\|:\(\)\s*\{.*\};:`)

// normPath 把 Git Bash 风格 /d/foo 转成 D:/foo
func normPath(p string) string {
	p = strings.TrimSpace(p)
	p = strings.Trim(p, `"'`)
	if len(p) >= 3 && p[0] == '/' && p[1] != '/' && p[2] == '/' {
		if p[1] >= 'a' && p[1] <= 'z' || p[1] >= 'A' && p[1] <= 'Z' {
			return strings.ToUpper(p[1:2]) + ":/" + p[3:]
		}
	}
	return p
}

func resolve(root, p string) (string, error) {
	p = normPath(p)
	if p == "" {
		p = "."
	}
	var full string
	if filepath.IsAbs(p) {
		full = filepath.Clean(p)
	} else {
		full = filepath.Clean(filepath.Join(root, p))
	}
	rel, err := filepath.Rel(root, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("路径超出工作目录: %s", p)
	}
	return full, nil
}

func toInt(v any, def int) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case string:
		if i, err := strconv.Atoi(strings.TrimSpace(n)); err == nil {
			return i
		}
	}
	return def
}

func toStr(v any) string {
	switch s := v.(type) {
	case string:
		return s
	case nil:
		return ""
	default:
		return fmt.Sprint(s)
	}
}

// sanitizedEnv 去掉会污染子进程解释器的环境变量。
// WorkBuddy 会给自己的 shell 注入 PYTHONPATH，指向它的 shim 目录，
// 子进程一旦继承就会出现 "Failed to import encodings module"。
func sanitizedEnv() []string {
	drop := map[string]bool{
		"PYTHONPATH": true, "PYTHONHOME": true, "PYTHONSTARTUP": true,
		"PYTHONEXECUTABLE": true, "VIRTUAL_ENV": false,
	}
	var out []string
	for _, kv := range os.Environ() {
		name := kv
		if i := strings.IndexByte(kv, '='); i > 0 {
			name = kv[:i]
		}
		if drop[strings.ToUpper(name)] {
			continue
		}
		out = append(out, kv)
	}
	return out
}

var (
	// pyCmd 探测到的可用 Python 命令，如 "py -3"；空表示未探测/不需要
	pyCmd    string
	rePyTok  = regexp.MustCompile(`(^|[\s|;&(])python(\s|$)`)
	rePyPath = regexp.MustCompile(`(?:[A-Za-z]:)?/[^\s"'|;&]*?/python(?:\.exe)?(?:\s|$)`)
)

// rewritePython 把命令里不可用的 python 调用换成探测到的可用命令
func rewritePython(cmd string) string {
	if pyCmd == "" {
		return cmd
	}
	out := rePyTok.ReplaceAllString(cmd, "${1}"+pyCmd+"${2}")
	out = rePyPath.ReplaceAllStringFunc(out, func(m string) string {
		return pyCmd + " "
	})
	return out
}

// runShell 执行命令，并在踩到「python 是坏 shim」时自动纠正重跑一次。
// 小模型不会读长长的报错，让它自己发现问题基本不可能，所以这里兜住。
func runShell(root, cmd string) string {
	out := rawRun(root, cmd)
	if pyCmd == "" || !strings.Contains(out, "No module named 'encodings'") {
		return out
	}
	fixed := rewritePython(cmd)
	if fixed == cmd {
		return out + "\n[提示] 本机 `python` 不可用，请改用 `" + pyCmd + "` 重试"
	}
	out2 := rawRun(root, fixed)
	if strings.Contains(out2, "No module named 'encodings'") {
		return out
	}
	return "[已自动修正：python -> " + pyCmd + "]\n" + out2
}

func rawRun(root, cmd string) string {
	ctx, cancel := context.WithTimeout(context.Background(), cmdTimeout)
	defer cancel()

	var c *exec.Cmd
	switch {
	case os.PathSeparator == '\\':
		// 非登录 shell：-lc 会加载 /etc/profile，把 MSYS2 的路径和
		// PYTHONHOME 之类一起带进来，反而破坏子进程环境
		if bash, err := exec.LookPath("bash"); err == nil {
			c = exec.CommandContext(ctx, bash, "-c", cmd)
		} else {
			c = exec.CommandContext(ctx, "cmd.exe", "/c", cmd)
		}
	default:
		c = exec.CommandContext(ctx, "/bin/sh", "-c", cmd)
	}
	c.Dir = root
	c.Env = sanitizedEnv()

	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr
	err := c.Run()

	if ctx.Err() == context.DeadlineExceeded {
		return "[超时] 命令 180 秒未结束"
	}
	code := 0
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else {
			return "[执行失败] " + err.Error()
		}
	}
	out := stdout.String()
	if s := strings.TrimSpace(stderr.String()); s != "" {
		out += "\n[stderr] " + s
	}
	if strings.TrimSpace(out) == "" {
		out = "(无输出)"
	}
	return fmt.Sprintf("[exit %d]\n%s", code, strings.TrimRight(out, "\n"))
}

// reErrLine 命中编译器/测试的关键行。gcc 的模板或宏错误会刷出几百行，
// 但真正有用的就那么几条，全塞进上下文会把小模型淹掉。
var reErrLine = regexp.MustCompile(`(?i)(error|错误|undefined|cannot|declared|failed|--- fail|^fail|fatal|panic|warning:|note:)`)

// smartTrim 按行裁剪长输出，优先保留报错行
func smartTrim(s string, maxLines int) string {
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	if len(lines) <= maxLines {
		return s
	}
	head := lines[:8]
	var key []string
	for _, l := range lines[8:] {
		if reErrLine.MatchString(l) {
			key = append(key, l)
		}
	}
	if len(key) > maxLines-12 {
		key = key[:maxLines-12]
	}
	tail := lines[len(lines)-3:]

	out := append([]string{}, head...)
	if len(key) > 0 {
		out = append(out, "  ...（省略无关输出，只保留报错行）")
		out = append(out, key...)
	}
	out = append(out, "  ...（末尾）")
	out = append(out, tail...)
	return strings.Join(out, "\n") + fmt.Sprintf("\n[原始 %d 行，已按报错行裁剪]", len(lines))
}

func doTool(name string, args map[string]any, root string) string {
	switch name {
	case "glob":
		return doGlob(args, root)
	case "grep":
		return doGrep(args, root)
	case "batch":
		return doBatch(args, root)

	case "ls":
		p, err := resolve(root, toStr(args["path"]))
		if err != nil {
			return err.Error()
		}
		entries, err := os.ReadDir(p)
		if err != nil {
			return err.Error()
		}
		if len(entries) == 0 {
			return "(空目录)"
		}
		var names []string
		for _, e := range entries {
			n := e.Name()
			if e.IsDir() {
				n += "/"
			}
			names = append(names, n)
		}
		sort.Strings(names)
		return strings.Join(names, "\n")

	case "read":
		p, err := resolve(root, toStr(args["path"]))
		if err != nil {
			return err.Error()
		}
		fi, err := os.Stat(p)
		if err != nil {
			return "文件不存在: " + p
		}
		if fi.Size() > 4<<20 {
			return fmt.Sprintf("文件过大 (%d 字节)，请用 run 配合 grep/head 查看", fi.Size())
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err.Error()
		}
		lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
		if len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		start := toInt(args["start"], 1)
		if start < 1 {
			start = 1
		}
		end := toInt(args["end"], start+199)
		if end > len(lines) {
			end = len(lines)
		}
		if start > len(lines) {
			return fmt.Sprintf("文件只有 %d 行", len(lines))
		}
		var b strings.Builder
		fmt.Fprintf(&b, "(%d 行，显示 %d-%d)\n", len(lines), start, end)
		for i := start; i <= end; i++ {
			fmt.Fprintf(&b, "%4d| %s\n", i, lines[i-1])
		}
		return b.String()

	case "edit":
		p, err := resolve(root, toStr(args["path"]))
		if err != nil {
			return err.Error()
		}
		old := toStr(args["old"])
		new := toStr(args["new"])
		if old == "" {
			return "缺少 old 参数（要替换的原文）"
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return "读取失败: " + err.Error()
		}
		content := string(data)
		n := strings.Count(content, old)
		if n == 0 {
			return "未找到这���原文。请先 read 确认内容和缩进（注意 Windows 换行和空格）"
		}
		if n > 1 {
			return fmt.Sprintf("原文匹配到 %d 处，需要唯一匹配。请在 old 里多带几行上下文", n)
		}
		content = strings.Replace(content, old, new, 1)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			return err.Error()
		}
		return fmt.Sprintf("已替换 1 处（%s）", filepath.Base(p))

	case "write":
		p, err := resolve(root, toStr(args["path"]))
		if err != nil {
			return err.Error()
		}
		content := toStr(args["content"])
		if content == "" {
			if raw, ok := args["content"]; !ok || raw == nil {
				return "缺少 content 参数"
			}
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err.Error()
		}
		if !strings.HasSuffix(content, "\n") {
			content += "\n"
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			return err.Error()
		}
		return fmt.Sprintf("已写入 %s（%d 字节）", filepath.Base(p), len(content))

	case "run":
		cmd := toStr(args["cmd"])
		if cmd == "" {
			cmd = toStr(args["command"])
		}
		if cmd == "" {
			return "缺少 cmd 参数"
		}
		if dangerRe.MatchString(cmd) {
			return "[拒绝] 命令涉及递归删除/格式化，请改用更精确的路径"
		}
		return smartTrim(runShell(root, cmd), 80)
	}
	return "未知工具: " + name
}

// ---------------------------------------------------------------- 兜底解析

var (
	reFence = regexp.MustCompile("(?s)```(?:json)?\\s*(\\{.*?\\})\\s*```")
	reBrace = regexp.MustCompile(`(?s)\{[^{}]*"(?:tool|name)"\s*:[^{}]*\}`)
	valid   = map[string]bool{"ls": true, "read": true, "write": true, "run": true, "done": true}
)

// parseTextCall 处理模型把工具调用写进正文、而不是走原生 tool_calls 的情况
func parseTextCall(text string) *toolCall {
	if text == "" {
		return nil
	}
	raw := ""
	if m := reFence.FindStringSubmatch(text); m != nil {
		raw = m[1]
	} else if m := reBrace.FindString(text); m != "" {
		raw = m
	}
	if raw == "" {
		return nil
	}
	var obj map[string]any
	if json.Unmarshal([]byte(raw), &obj) != nil {
		return nil
	}
	name := toStr(obj["tool"])
	if name == "" {
		name = toStr(obj["name"])
	}
	if fn, ok := obj["function"].(map[string]any); ok {
		name = toStr(fn["name"])
	}
	if !valid[name] {
		return nil
	}
	args := obj["args"]
	if args == nil {
		args = obj["arguments"]
	}
	if args == nil {
		args = obj["parameters"]
	}
	argStr := ""
	switch v := args.(type) {
	case string:
		var probe map[string]any
		if json.Unmarshal([]byte(v), &probe) == nil {
			argStr = v
		} else {
			b, _ := json.Marshal(map[string]any{"content": v})
			argStr = string(b)
		}
	default:
		b, _ := json.Marshal(v)
		argStr = string(b)
	}
	if argStr == "" {
		argStr = "{}"
	}
	return &toolCall{ID: fmt.Sprintf("txt_%d", time.Now().UnixMilli()),
		Type: "function", Function: fnCall{Name: name, Arguments: argStr}}
}

// detectPython 探测本机能用的 Python 命令。
// 这台机器上 `python` 指向一个坏的 shim，会报 "Failed to import encodings"，
// 只有 `py -3` 是好的。探测结果会写进系统提示，免得模型拿错命令反复试。
func detectPython(root string) string {
	for _, c := range []string{"py -3", "python3", "python"} {
		out := runShell(root, c+` -c "import sys;print(sys.version_info[0])"`)
		if strings.HasPrefix(out, "[exit 0]") && strings.Contains(out, "\n3") {
			return c
		}
	}
	return ""
}

// cmdOut 跑一条命令并剥掉 "[exit N]" 前缀，只取正文
func cmdOut(root, cmd string) string {
	out := rawRun(root, cmd)
	if i := strings.IndexByte(out, '\n'); i >= 0 {
		return strings.TrimSpace(out[i+1:])
	}
	return ""
}

var reSemver = regexp.MustCompile(`\d+\.\d+\.\d+`)

// envCard 探出本机 Go/C 工具链，写成一行提示。
// 小模型最爱在这里瞎猜（比如硬写 make 而本机只有 mingw32-make），
// 直接把真实情况告诉它比让它试错便宜得多。
func envCard(root string) string {
	var parts []string

	// shell 类型决定命令语法，必须最先告诉模型：
	// 在只有 cmd.exe 的机器上写 bash 语法（ls / && / $(...)）会全军覆没
	if _, err := exec.LookPath("bash"); err == nil {
		parts = append(parts, "shell=bash")
	} else {
		parts = append(parts, "shell=cmd.exe（用 Windows 命令语法）")
	}

	if _, err := exec.LookPath("go"); err == nil {
		v := strings.TrimPrefix(cmdOut(root, "go version"), "go version ")
		if i := strings.IndexByte(v, ' '); i > 0 {
			v = v[:i]
		}
		parts = append(parts, "Go "+v)
	}
	if _, err := exec.LookPath("gcc"); err == nil {
		if v := reSemver.FindString(cmdOut(root, "gcc --version")); v != "" {
			parts = append(parts, "gcc "+v+" (ucrt64)")
		}
	}
	if _, err := exec.LookPath("clang"); err == nil {
		if v := reSemver.FindString(cmdOut(root, "clang --version")); v != "" {
			parts = append(parts, "clang "+v)
		}
	}
	if _, err := exec.LookPath("make"); err != nil {
		if _, err := exec.LookPath("mingw32-make"); err == nil {
			parts = append(parts, "无 make，要用 mingw32-make")
		}
	}
	if len(parts) == 0 {
		return ""
	}

	// Python 现在是纯可选：有就不用踩 shim 坑，没有也不影响任何核心能力
	if pyCmd != "" {
		parts = append(parts, "Python="+pyCmd)
	} else {
		parts = append(parts, "无 Python（不要写 python 脚本来干活）")
	}

	return "环境：" + strings.Join(parts, " | ")
}

func buildSystem(root string) string {
	env := envCard(root)
	if env != "" {
		env = " " + env
	}
	return fmt.Sprintf(systemPrompt, root, env)
}

// ---------------------------------------------------------------- 配置与一轮任务

// splitArgs 把位置参数和 flag 分开。
// Go 的 flag 包遇到第一个位置参数就停止解析，所以 `agent "任务" -dir x`
// 会让 -dir 变成任务文本的一部分；这里先重排再交给 flag。
func splitArgs(args []string) (pos, flags []string) {
	known := map[string]bool{
		"task": true, "dir": true, "url": true, "model": true,
		"provider": true, "config": true, "api-key": true,
		"steps": true, "max-tokens": true, "temp": true, "think": true, "quiet": true,
		"auto-compact": true, "compact-at": true, "keep-turns": true,
		"help": true, "h": true,
	}
	boolFlag := map[string]bool{"think": true, "quiet": true, "auto-compact": true, "help": true, "h": true}
	for i := 0; i < len(args); i++ {
		a := args[i]
		name := strings.TrimLeft(a, "-")
		if i2 := strings.IndexByte(name, '='); i2 >= 0 {
			name = name[:i2]
		}
		// 只认已知 flag，其余以 - 开头的当任务文本（任务里可能有 --verbose 这种）
		if !strings.HasPrefix(a, "-") || a == "-" || !known[name] {
			pos = append(pos, a)
			continue
		}
		flags = append(flags, a)
		if strings.Contains(a, "=") || boolFlag[name] {
			continue
		}
		if i+1 < len(args) {
			flags = append(flags, args[i+1])
			i++
		}
	}
	return
}

type config struct {
	llm   *llmSettings
	steps int
	quiet bool
	// 上下文压缩：超过 compactAt（估算 token）就把早期轮次压成纪要
	autoCompact bool
	compactAt   int
	keepTurns   int
}

// prov 当前生效的端点；所有 url/model/temp/think 都从它读。
func (c *config) prov() *Provider { return c.llm.provider() }

type runResult struct {
	final     string
	steps     int
	promptTok int
	predTok   int
	elapsed   time.Duration
	aborted   bool
}

// agentTurn 跑一轮完整任务：把 task 追加进 conv，然后反复调用模型直到它调 done。
// conv 是跨轮复用的，所以上一轮读过的文件、踩过的报错都还在上下文里。
func agentTurn(root, task string, conv *[]message, c *config) runResult {
	var res runResult
	base := len(*conv)
	*conv = append(*conv, message{Role: "user", Content: task})
	t0 := time.Now()
	// 跨 step 记录上一次的工具调用签名，用于检测重复调用
	lastSig, repeat := "", 0

	ctx, cancel := context.WithCancel(context.Background())
	cancelTurn.Store(cancel)
	defer func() {
		cancel()
		cancelTurn.Store(context.CancelFunc(nil))
	}()

	for step := 1; step <= c.steps; step++ {
		res.steps = step
		say(fmt.Sprintf("step %d", step), "生成中...", clr.dim)
		tr, err := chatStream(ctx, c.prov(), *conv, 0, !c.quiet)
		if err != nil {
			// 中断或出错时把本轮追加的消息全部撤掉。
			// 否则可能留下「assistant 带 tool_calls 但没有对应 tool 消息」的残缺历史，
			// 下一轮请求会被服务端直接拒绝。
			*conv = (*conv)[:base]
			if ctx.Err() != nil {
				say("interrupt", "本轮已中断，上下文已回滚", clr.yellow)
			} else {
				say("error", err.Error(), clr.red)
			}
			res.aborted = true
			res.steps = step
			res.elapsed = time.Since(t0)
			return res
		}

		if tm := tr.Timings; tm != nil {
			res.promptTok += tm.PromptN
			res.predTok += tm.PredictedN
			ttft := "-"
			if tr.TTFT > 0 {
				ttft = fmt.Sprintf("%.2fs", tr.TTFT.Seconds())
			}
			note := ""
			if tr.StatsFromUsage {
				note = "（usage 口径，速率为近似值）"
			}
			say("stats", fmt.Sprintf("首token %s | prefill %d tok @ %.0f tok/s | 生成 %d tok @ %.1f tok/s | %.1fs%s",
				ttft, tm.PromptN, tm.PromptPerSecond, tm.PredictedN, tm.PredictedPerSecond, tr.Wall.Seconds(), note), clr.dim)
		} else {
			say("stats", fmt.Sprintf("%.1fs（无 timings/usage 字段）", tr.Wall.Seconds()), clr.dim)
		}

		calls := tr.Calls
		if len(calls) == 0 {
			if fb := parseTextCall(tr.Content); fb != nil {
				calls = []toolCall{*fb}
				say("warn", "模型没走原生 tool_calls，已从正文兜底解析", clr.yellow)
			}
		}
		if len(calls) == 0 {
			res.final = strings.TrimSpace(tr.Content)
			say("done", "模型直接给出答案（未调用工具）", clr.yellow)
			break
		}

		asst := message{Role: "assistant", Content: tr.Content}
		for i, cl := range calls {
			if cl.ID == "" {
				calls[i].ID = fmt.Sprintf("call_%d_%d", step, i)
			}
			calls[i].Type = "function"
			asst.ToolCalls = append(asst.ToolCalls, calls[i])
		}
		*conv = append(*conv, asst)

		finished := false
		stuck := false
		for _, cl := range calls {
			var args map[string]any
			if err := json.Unmarshal([]byte(cl.Function.Arguments), &args); err != nil || args == nil {
				out := fmt.Sprintf("[参数解析失败] arguments 不是合法 JSON: %s\n请重新调用，参数必须是 JSON 对象",
					truncate(cl.Function.Arguments, 300))
				*conv = append(*conv, message{Role: "tool", ToolCallID: cl.ID, Content: out})
				say("tool", cl.Function.Name+" -> 参数非法", clr.red)
				continue
			}

			shown, _ := json.Marshal(previewArgs(args))
			say("tool", cl.Function.Name+" "+string(shown), clr.cyan)

			if cl.Function.Name == "done" {
				res.final = strings.TrimSpace(toStr(args["answer"]))
				finished = true
				break
			}

			// 复读防护：小模型会对着同一份参数反复调用同一个工具把步数烧光。
			// 实测在一次批量改名里连续重复了 10 次同一个 batch 调用。
			// 用规范化后的 JSON 做签名，避免空白差异导致漏判。
			norm, _ := json.Marshal(args)
			sig := cl.Function.Name + "|" + string(norm)
			if sig == lastSig {
				repeat++
			} else {
				lastSig, repeat = sig, 1
			}

			var out string
			switch {
			case repeat >= 5:
				out = fmt.Sprintf("[已中止] 连续 %d 次完全相同的调用，结果不会改变。", repeat)
				*conv = append(*conv, message{Role: "tool", ToolCallID: cl.ID, Content: out})
				stuck = true
			case repeat >= 3:
				out = fmt.Sprintf("[拦截] 这是你第 %d 次用完全相同的参数调用 %s，结果不会变。"+
					"请直接调 done 给出结论，或换一种做法。", repeat, cl.Function.Name)
				*conv = append(*conv, message{Role: "tool", ToolCallID: cl.ID, Content: out})
				say("warn", fmt.Sprintf("重复调用已拦截（第 %d 次）", repeat), clr.yellow)
			default:
				func() {
					defer func() {
						if r := recover(); r != nil {
							out = fmt.Sprintf("[工具异常] %v", r)
						}
					}()
					out = doTool(cl.Function.Name, args, root)
				}()
				oneLine := strings.ReplaceAll(truncate(out, 300), "\n", " ⏎ ")
				say("out", oneLine, clr.dim)
				*conv = append(*conv, message{Role: "tool", ToolCallID: cl.ID, Content: truncate(out, toolOutMax)})
			}
			if stuck {
				break
			}
		}
		if stuck {
			say("warn", "模型陷入重复调用，本轮已中止", clr.yellow)
			break
		}
		if finished {
			break
		}
	}

	res.elapsed = time.Since(t0)
	return res
}

func printTurnResult(res runResult) {
	if res.final != "" {
		fmt.Println()
		fmt.Println(clr.green + clr.bold + "最终答复：" + clr.off)
		fmt.Println(res.final)
	} else if !res.aborted {
		fmt.Println()
		say("warn", "未收到 done（步数用尽或出错）", clr.yellow)
	}
	avg := 0.0
	if res.elapsed > 0 {
		avg = float64(res.predTok) / res.elapsed.Seconds()
	}
	fmt.Println(clr.dim + strings.Repeat("-", 60) + clr.off)
	fmt.Printf("本轮 %.1fs | 步数 %d | prompt %d tok | 生成 %d tok | 平均 %.1f tok/s\n",
		res.elapsed.Seconds(), res.steps, res.promptTok, res.predTok, avg)
	fmt.Println(clr.dim + strings.Repeat("-", 60) + clr.off)
}

// ---------------------------------------------------------------- 上下文裁剪

// estimateTokens 粗估 token 数：中英混排约 2.5 字符/token
func estimateTokens(msgs []message) int {
	n := 0
	for _, m := range msgs {
		n += len([]rune(m.Content)) + 4
		for _, tc := range m.ToolCalls {
			n += len([]rune(tc.Function.Arguments)) + len(tc.Function.Name)
		}
	}
	return n * 2 / 5
}

// trimHistory 超预算时整轮丢弃最早的对话，保留 system 与最近几轮
func trimHistory(conv *[]message, budget int) {
	m := *conv
	dropped := 0
	for len(m) > 4 && estimateTokens(m) > budget {
		// 找到第二轮 user 消息的位置，把它之前的内容（含第一轮）整段丢掉
		st := 2
		for st < len(m) && m[st].Role != "user" {
			st++
		}
		if st >= len(m) {
			break
		}
		m = append([]message{m[0]}, m[st:]...)
		dropped++
	}
	if dropped > 0 {
		say("ctx", fmt.Sprintf("上下文超预算，已丢弃最早 %d 轮", dropped), clr.yellow)
	}
	*conv = m
}

// ---------------------------------------------------------------- 交互模式

func promptFor(root string) string {
	base := filepath.Base(root)
	if clr.green == "" {
		return base + " > "
	}
	return clr.dim + base + clr.off + clr.green + " > " + clr.off
}

func printBanner(root string, c *config) {
	p := c.prov()
	fmt.Println()
	fmt.Println(clr.bold + "miniagent" + clr.off + clr.dim + "  ·  小模型 coding agent（交互模式）" + clr.off)
	fmt.Printf("%sdir   %s\n", clr.dim, root)
	fmt.Printf("%sllm   %s%s · %s%s%s\n", clr.dim, clr.cyan, c.llm.current, p.host(), clr.dim, clr.off)
	fmt.Printf("%smodel %s%s  |  steps %d  |  think %v  |  工具 9 个%s\n",
		clr.dim, p.Model, clr.off, c.steps, p.Think, clr.off)
	fmt.Println(clr.dim + "输入任务回车交给 agent；!命令 直接跑 shell；/help 看命令；exit 退出" + clr.off)
	if c.llm.path == "" {
		fmt.Println(clr.dim + "（未找到配置文件，使用内置默认；/save 可生成默认配置）" + clr.off)
	}
	fmt.Println()
}

func printHelp() {
	rows := [][2]string{
		{"/help", "显示这份帮助"},
		{"/clear  (/new)", "清空对话上下文与纪要"},
		{"/compact", "把早期对话压成一段纪要（省上下文，保住结论）"},
		{"/auto on|off", "超过阈值时是否自动压缩"},
		{"/cd <path>", "切换工作目录；不带参数显示当前目录"},
		{"/provider", "列出所有 LLM 端点（* 为当前）"},
		{"/provider <n>", "切换端点，如 /provider deepseek"},
		{"/url <url>", "改当前端点的 URL"},
		{"/key <key|env:VAR>", "改 API key；不带参数显示掩码"},
		{"/model [name]", "切换模型名（不带参数显示当前）"},
		{"/thinking on|off", "思考模式开关（别名 /think）"},
		{"/models", "拉取端点支持的模型列表"},
		{"/test", "发一条最小请求，验证端点与密钥是否可用"},
		{"/config [path]", "显示当前端点配置；带 path 则保存配置文件"},
		{"/steps <n>", "单轮最大步数（默认 12）"},
		{"/quiet on|off", "是否打印模型流式正文（默认打印）"},
		{"/stats", "当前上下文规模、纪要字数与配置"},
		{"exit  (/quit)", "退出"},
		{"!<cmd>", "直接执行 shell 命令，不经过模型"},
	}
	fmt.Println(clr.bold + "命令：" + clr.off)
	for _, r := range rows {
		fmt.Printf("  %s%-19s%s %s\n", clr.cyan, r[0], clr.off, r[1])
	}
	fmt.Println()
}

func isQuit(line string) bool {
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "exit", "quit", ":q", ":quit", "/exit", "/quit", "/q":
		return true
	}
	return false
}

// ---------------------------------------------------------------- 端点探测

func orDefault(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

func envSet(name string) string {
	if os.Getenv(name) != "" {
		return "已设置"
	}
	return "未设置"
}

// listModels 拉 GET /models，用于确认密钥有效并看可选模型名。
func listModels(p *Provider) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "GET", modelsURL(p.URL), nil)
	if err != nil {
		return nil, err
	}
	for k, v := range headersFor(p) {
		if k == "Content-Type" {
			continue // GET 不带 body，某些网关会因此 400
		}
		req.Header.Set(k, v)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("解析 %s 失败: %w", modelsURL(p.URL), err)
	}
	names := make([]string, 0, len(out.Data))
	for _, d := range out.Data {
		if d.ID != "" {
			names = append(names, d.ID)
		}
	}
	sort.Strings(names)
	return names, nil
}

// pingProvider 用最小请求验证端点/密钥，不带 tools，不流式。
func pingProvider(p *Provider) (string, time.Duration, error) {
	timeout := p.effTimeout()
	if timeout > 60*time.Second {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	msgs := []message{{Role: "user", Content: "只回复两个字符：ok"}}
	body, err := buildBody(p, msgs, 32, false, false)
	if err != nil {
		return "", 0, err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", p.URL, bytes.NewReader(body))
	if err != nil {
		return "", 0, err
	}
	for k, v := range headersFor(p) {
		req.Header.Set(k, v)
	}
	t0 := time.Now()
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	dt := time.Since(t0)
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode != 200 {
		return "", dt, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", dt, fmt.Errorf("响应不是 JSON: %w", err)
	}
	text := ""
	if len(out.Choices) > 0 {
		text = strings.TrimSpace(out.Choices[0].Message.Content)
	}
	return orDefault(text, "(空回复)"), dt, nil
}

// doCommand 处理斜杠命令，返回是否退出以及（可能变更的）工作目录
func doCommand(line, root string, conv *[]message, c *config) (bool, string) {
	f := strings.Fields(line)
	cmd := strings.ToLower(f[0])
	arg := ""
	if len(f) > 1 {
		arg = strings.Join(f[1:], " ")
	}

	switch cmd {
	case "/help", "/?", "/h":
		printHelp()

	case "/clear", "/new":
		*conv = []message{{Role: "system", Content: buildSystem(root)}}
		say("ctx", "上下文已清空", clr.dim)

	case "/cd", "/dir":
		if arg == "" {
			say("dir", root, clr.dim)
			return false, root
		}
		p := normPath(arg)
		if !filepath.IsAbs(p) {
			p = filepath.Join(root, p)
		}
		abs, err := filepath.Abs(p)
		if err != nil {
			say("error", err.Error(), clr.red)
			return false, root
		}
		fi, err := os.Stat(abs)
		if err != nil || !fi.IsDir() {
			say("error", "目录不存在: "+abs, clr.red)
			return false, root
		}
		root = abs
		pyCmd = detectPython(root)
		// 系统提示里带着工作目录，切目录必须重建，否则模型还在按旧路径想
		if len(*conv) > 0 {
			(*conv)[0] = message{Role: "system", Content: buildSystem(root)}
		}
		say("dir", root, clr.dim)

	case "/provider", "/providers":
		if arg == "" {
			cur := c.llm.current
			say("llm", "可用端点（* 为当前）：", clr.dim)
			for _, name := range c.llm.names() {
				p := c.llm.Providers[name]
				mark := "  "
				if name == cur {
					mark = clr.green + "* " + clr.off
				}
				fmt.Printf("  %s%-12s%s %-28s %-24s think=%-8s key=%s\n",
					mark, name, clr.off, p.host(), p.Model, p.effThinkMode(), maskKey(p.resolvedKey()))
			}
			say("llm", "切换：/provider <名字>；配置文件 "+orDefault(c.llm.path, defaultSavePath()), clr.dim)
			return false, root
		}
		if err := c.llm.switchTo(arg); err != nil {
			say("error", err.Error(), clr.red)
			return false, root
		}
		p := c.prov()
		say("llm", fmt.Sprintf("端点 = %s  (%s, %s)", c.llm.current, p.host(), p.Model), clr.dim)
		if p.resolvedKey() == "" && !isLoopback(p.URL) {
			say("warn", "该端点没有可用 API key：/key env:DEEPSEEK_API_KEY 或直接 /key sk-xxx", clr.yellow)
		}
		say("llm", "上下文保留（消息格式与端点无关）", clr.dim)

	case "/url", "/endpoint":
		p := c.prov()
		if arg == "" {
			say("llm", p.URL, clr.dim)
			return false, root
		}
		p.URL = arg
		p.dirty = true
		say("llm", "url = "+p.URL+"（/save 落盘）", clr.dim)

	case "/key", "/apikey":
		p := c.prov()
		if arg == "" {
			hint := envKeyFor(p.URL)
			say("llm", fmt.Sprintf("key = %s（裸配置=%q，环境变量 %s %s）",
				maskKey(p.resolvedKey()), p.APIKey, hint, envSet(hint)), clr.dim)
			return false, root
		}
		p.APIKey = arg
		p.dirty = true
		say("llm", "key = "+maskKey(p.resolvedKey())+"（/save 落盘；建议用 env:VAR 避免明文）", clr.dim)

	case "/model":
		p := c.prov()
		if arg == "" {
			say("llm", "模型 = "+p.Model, clr.dim)
			return false, root
		}
		p.Model = arg
		p.dirty = true
		say("llm", "模型 = "+p.Model, clr.dim)

	case "/think", "/thinking":
		p := c.prov()
		switch strings.ToLower(arg) {
		case "on", "1", "true":
			p.Think = true
		case "off", "0", "false", "":
			p.Think = false
		default:
			say("error", "/thinking on|off", clr.red)
			return false, root
		}
		p.dirty = true
		say("llm", fmt.Sprintf("思考 = %v（参数口径 %s）", p.Think, p.effThinkMode()), clr.dim)
		if p.effThinkMode() == "none" {
			say("warn", "该端点 think_mode=none，开关不会改变请求；需要时在配置里设 think_mode=effort", clr.yellow)
		}

	case "/models":
		models, err := listModels(c.prov())
		if err != nil {
			say("error", err.Error(), clr.red)
			return false, root
		}
		cur := c.prov().Model
		say("llm", fmt.Sprintf("%s 返回 %d 个模型：", c.prov().host(), len(models)), clr.dim)
		for _, m := range models {
			mark := "  "
			if m == cur {
				mark = "* "
			}
			fmt.Printf("  %s%s%s%s\n", clr.cyan, mark, clr.off, m)
		}

	case "/test":
		reply, dt, err := pingProvider(c.prov())
		if err != nil {
			say("error", "连通失败："+err.Error(), clr.red)
			return false, root
		}
		say("llm", fmt.Sprintf("OK %.2fs 回复：%s", dt.Seconds(), truncate(reply, 120)), clr.green)

	case "/config":
		if arg == "" {
			p := c.prov()
			say("llm", fmt.Sprintf("provider %s  file %s", c.llm.current, orDefault(c.llm.path, "(未保存)")), clr.dim)
			say("llm", fmt.Sprintf("url %s", p.URL), clr.dim)
			say("llm", fmt.Sprintf("model %s  temp %.2f  max_tokens %d  think %v(%s)",
				p.Model, p.effTemp(), p.effMaxTokens(), p.Think, p.effThinkMode()), clr.dim)
			say("llm", fmt.Sprintf("key %s  timeout %s  stream_usage %v",
				maskKey(p.resolvedKey()), p.effTimeout(), p.effStreamUsage()), clr.dim)
			if p.dirty {
				say("warn", "有未保存的改动，/config <path> 落盘", clr.yellow)
			}
			return false, root
		}
		if err := c.llm.save(arg); err != nil {
			say("error", err.Error(), clr.red)
			return false, root
		}
		say("llm", "配置已写入 "+c.llm.path, clr.green)

	case "/steps":
		n, err := strconv.Atoi(arg)
		if err != nil || n < 1 || n > 200 {
			say("error", "/steps 需要 1~200 的整数", clr.red)
			return false, root
		}
		c.steps = n
		say("cfg", fmt.Sprintf("步数上限 = %d", n), clr.dim)

	case "/quiet":
		switch strings.ToLower(arg) {
		case "on", "1", "true":
			c.quiet = true
		case "off", "0", "false", "":
			c.quiet = false
		default:
			say("error", "/quiet on|off", clr.red)
			return false, root
		}
		say("cfg", fmt.Sprintf("quiet = %v", c.quiet), clr.dim)

	case "/compact":
		before, after, dt, err := compactHistory(root, conv, c)
		if err != nil {
			say("error", err.Error(), clr.red)
			return false, root
		}
		say("compact", fmt.Sprintf("%d tok → %d tok（%.1fs，保留最近 %d 轮）",
			before, after, dt.Seconds(), c.keepTurns), clr.cyan)
		say("compact", "system 提示已变，下一轮要重算整段 prefill", clr.dim)

	case "/auto":
		switch strings.ToLower(arg) {
		case "on", "1", "true":
			c.autoCompact = true
		case "off", "0", "false", "":
			c.autoCompact = false
		default:
			say("error", "/auto on|off", clr.red)
			return false, root
		}
		say("cfg", fmt.Sprintf("自动压缩 = %v（阈值 %d tok）", c.autoCompact, c.compactAt), clr.dim)

	case "/stats":
		userTurns := 0
		for _, m := range *conv {
			if m.Role == "user" {
				userTurns++
			}
		}
		sum := baseSummary(*conv)
		p := c.prov()
		say("ctx", fmt.Sprintf("消息 %d 条 | 累计 %d 轮 | 约 %d tok | %s · %s | steps %d",
			len(*conv), userTurns, estimateTokens(*conv), c.llm.current, p.Model, c.steps), clr.dim)
		say("ctx", fmt.Sprintf("纪要 %d 字 | 自动压缩 %v @ %d tok | 保留最近 %d 轮",
			len([]rune(sum)), c.autoCompact, c.compactAt, c.keepTurns), clr.dim)

	case "/exit", "/quit", "/q":
		return true, root

	default:
		say("error", "未知命令 "+cmd+"，输入 /help 查看", clr.red)
	}
	return false, root
}

// initSignals 让 Ctrl+C 在生成过程中只中断当前轮，而不是杀掉进程。
// Go 运行时接管 CTRL_C_EVENT 后进程不会退出，我们把它转成取消当前请求；
// 行编辑阶段 Ctrl+C 走的是按键路径（interactive.go），不受这里影响。
func initSignals() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, os.Interrupt)
	go func() {
		for range ch {
			if f, ok := cancelTurn.Load().(context.CancelFunc); ok && f != nil {
				f()
			}
		}
	}()
}

// repl 交互主循环：一轮一轮地收命令
func repl(root string, c *config) {
	conv := []message{{Role: "system", Content: buildSystem(root)}}
	initInteractive()
	initSignals()
	defer saveHistory()
	printBanner(root, c)

	for {
		line, ok := readLinePrompt(promptFor(root))
		if !ok {
			fmt.Println(clr.dim + "再见。" + clr.off)
			return
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		addHistory(line)

		if isQuit(line) {
			fmt.Println(clr.dim + "再见。" + clr.off)
			return
		}

		// ! 开头直接跑 shell，不花模型算力
		if strings.HasPrefix(line, "!") {
			cmd := strings.TrimSpace(line[1:])
			if cmd == "" {
				continue
			}
			fmt.Println(clr.dim + "[shell] " + cmd + clr.off)
			fmt.Println(smartTrim(runShell(root, cmd), 60))
			fmt.Println()
			continue
		}

		// 让 shell 习惯直接生效：cd / pwd 不用加斜杠
		if words := strings.Fields(line); len(words) <= 2 {
			switch words[0] {
			case "cd":
				arg := ""
				if len(words) == 2 {
					arg = words[1]
				}
				_, newRoot := doCommand("/cd "+arg, root, &conv, c)
				root = newRoot
				continue
			case "pwd":
				say("dir", root, clr.dim)
				continue
			}
		}

		if strings.HasPrefix(line, "/") {
			quit, newRoot := doCommand(line, root, &conv, c)
			if quit {
				fmt.Println(clr.dim + "再见。" + clr.off)
				return
			}
			root = newRoot
			continue
		}

		res := agentTurn(root, line, &conv, c)
		// 先尝试摘要压缩（保住结论），再退回粗暴裁剪（兜底，防撑爆窗口）
		if c.autoCompact && estimateTokens(conv) > c.compactAt {
			if before, after, dt, err := compactHistory(root, &conv, c); err == nil {
				say("compact", fmt.Sprintf("自动压缩 %d tok → %d tok（%.1fs），保住结论、丢弃过程",
					before, after, dt.Seconds()), clr.cyan)
			} else {
				say("warn", "自动压缩失败："+err.Error(), clr.yellow)
			}
		}
		trimHistory(&conv, historyBudget)
		printTurnResult(res)
		fmt.Println()
	}
}

func oneShot(root, task string, c *config) {
	conv := []message{{Role: "system", Content: buildSystem(root)}}
	initSignals()
	say("task", task, clr.bold)
	fmt.Println()
	res := agentTurn(root, task, &conv, c)
	printTurnResult(res)
	if res.final == "" {
		os.Exit(1)
	}
}

func main() {
	taskPtr := flag.String("task", "", "任务描述（也可作为第一个位置参数）")
	dirPtr := flag.String("dir", ".", "工作目录（默认当前目录；agent 被限制在此目录内）")
	providerPtr := flag.String("provider", "", "端点名（配置文件 providers 里的键，如 deepseek）")
	configPtr := flag.String("config", "", "配置文件路径（默认 exe 同目录、当前目录、~/.miniagent 依次查找）")
	urlPtr := flag.String("url", "", "覆盖当前端点的 URL")
	modelPtr := flag.String("model", "", "覆盖模型名")
	keyPtr := flag.String("api-key", "", "覆盖 API key（建议用环境变量）")
	stepsPtr := flag.Int("steps", 12, "单轮最大步数")
	maxTokPtr := flag.Int("max-tokens", 0, "单步生成上限（0 取端点配置）")
	tempPtr := flag.Float64("temp", -1, "temperature（负值取端点配置）")
	thinkPtr := flag.Bool("think", false, "开启思考（仅对支持思考参数的端点生效）")
	quietPtr := flag.Bool("quiet", false, "不打印模型流式正文")
	autoPtr := flag.Bool("auto-compact", true, "上下文超阈值时自动摘要压缩")
	atPtr := flag.Int("compact-at", 60000, "自动压缩的估算 token 阈值")
	keepPtr := flag.Int("keep-turns", 2, "压缩时保留最近几轮原文")
	// 没有它的话 `-h` 会被当成任务文本，真的去跑一轮 agent
	helpPtr := flag.Bool("help", false, "显示参数说明")
	flag.BoolVar(helpPtr, "h", false, "显示参数说明（同 -help）")

	pos, flags := splitArgs(os.Args[1:])
	if err := flag.CommandLine.Parse(flags); err != nil {
		os.Exit(2)
	}
	if *helpPtr {
		flag.CommandLine.SetOutput(os.Stdout)
		flag.Usage()
		os.Exit(0)
	}

	task := *taskPtr
	if task == "" && len(pos) > 0 {
		task = strings.Join(pos, " ")
	}

	root, err := filepath.Abs(*dirPtr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "工作目录无效:", err)
		os.Exit(2)
	}
	if fi, err := os.Stat(root); err != nil || !fi.IsDir() {
		fmt.Fprintf(os.Stderr, "工作目录不存在: %s\n", root)
		os.Exit(2)
	}

	initPalette()

	llm, err := loadLLM(*configPtr)
	if err != nil {
		say("error", err.Error(), clr.red)
		os.Exit(2)
	}
	// 优先级：配置文件 < 环境变量 < 命令行
	if *providerPtr != "" {
		if err := llm.switchTo(*providerPtr); err != nil {
			say("error", err.Error(), clr.red)
			os.Exit(2)
		}
	}
	p := llm.provider()
	if v := os.Getenv("MINIAGENT_URL"); v != "" {
		p.URL = v
	}
	if v := os.Getenv("MINIAGENT_MODEL"); v != "" {
		p.Model = v
	}
	if *urlPtr != "" {
		p.URL = *urlPtr
	}
	if *modelPtr != "" {
		p.Model = *modelPtr
	}
	if *keyPtr != "" {
		p.APIKey = *keyPtr
	}
	if *maxTokPtr > 0 {
		p.MaxTokens = *maxTokPtr
	}
	if *tempPtr >= 0 {
		p.Temperature = floatPtr(*tempPtr)
	}
	if *thinkPtr {
		p.Think = true
	}
	if p.URL == "" || p.Model == "" {
		say("error", "端点配置缺少 url 或 model", clr.red)
		os.Exit(2)
	}

	c := &config{
		llm: llm, steps: *stepsPtr, quiet: *quietPtr,
		autoCompact: *autoPtr, compactAt: *atPtr, keepTurns: *keepPtr,
	}

	// Python 探测只为「有就用、没有也不影响」：核心的文件遍历/批量操作
	// 全部由 glob / grep / batch 内建完成，不经过任何外部解释器
	pyCmd = detectPython(root)
	if pyCmd != "" && pyCmd != "python" {
		say("env", "可选 Python（非必需）： "+pyCmd, clr.dim)
	}

	if task != "" {
		say("dir", root, clr.dim)
		oneShot(root, task, c)
		return
	}
	repl(root, c)
}

// historyBudget 交互模式下允许占用的上下文估算值（token）
const historyBudget = 90000

// previewArgs 截断参数里的长字符串，只用于终端展示
func previewArgs(args map[string]any) map[string]any {
	out := make(map[string]any, len(args))
	for k, v := range args {
		if s, ok := v.(string); ok && len(s) > 60 {
			out[k] = s[:60] + "..."
			continue
		}
		out[k] = v
	}
	return out
}
