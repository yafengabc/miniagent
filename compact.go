// compact.go —— 上下文压缩（把早期对话摘要成一段纪要）
//
// 为什么需要它：llama-server 的前缀缓存只有在「历史只追加」时才命中。
// 一旦轮数多了，光靠 trimHistory 整轮丢弃，早先的结论（改过哪些文件、
// 哪个方案已经试过不行）就永久消失了，模型会重新踩同一个坑。
//
// 做法：把最早那批对话交给模型自己压成一段 ≤300 字纪要，塞回 system 提示，
// 后面接最近若干轮的原文。代价是 system 变了 → 前缀缓存全失效，
// 压缩后的第一轮要重算整段 prefill（实测数字见 README）。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// summaryMarker 是 system 提示里纪要块的分隔标记，也是复压时取回旧纪要的依据
const summaryMarker = "\n\n## 此前工作纪要\n"

const summaryPrompt = `你是工作记录压缩器。把下面的助手工作记录压成一段中文纪要，供后续继续干活用。

要求：
- 不超过 300 字
- 只保留：改过哪些文件（写清文件名/路径）、确认的事实与结论、没做完的事、用户明确提出的要求
- 不要写流水账（"用户要求…助手执行了…"这类不要），直接写事实
- 不要编造记录里没有的内容
- 如果已经给了「已有纪要」，要把它的信息合并进来，不能丢

只输出纪要正文，不要标题，不要解释。`

const maxTranscriptChars = 26000

type plainResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Timings *timings `json:"timings"`
}

// chatPlain 不带 tools 的一次性请求，用于摘要这类内部小活。
// 摘要是纯文本活，强制关思考——否则小模型会把预算全花在推理上返回空。
func chatPlain(ctx context.Context, c *config, msgs []message, maxTokens int, temp float64) (string, *timings, error) {
	p := *c.prov()
	p.Think = false
	p.StreamUsage = boolPtr(false)
	body, err := buildBody(&p, msgs, maxTokens, false, false)
	if err != nil {
		return "", nil, err
	}
	// 摘要要低温度、稳定输出，允许调用方覆盖
	body = withTemp(body, temp)

	req, err := http.NewRequestWithContext(ctx, "POST", p.URL, bytes.NewReader(body))
	if err != nil {
		return "", nil, err
	}
	for k, v := range headersFor(&p) {
		req.Header.Set(k, v)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2000))
		return "", nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}

	var r plainResponse
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return "", nil, err
	}
	if len(r.Choices) == 0 {
		return "", r.Timings, fmt.Errorf("响应没有 choices")
	}
	return r.Choices[0].Message.Content, r.Timings, nil
}

func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// transcriptOf 把消息序列摊平成给压缩器看的文本。
// 每条都限长：压缩是「丢掉细节」的活儿，没必要把整段 stdout 再喂一遍。
func transcriptOf(msgs []message, perMsg int) string {
	var b strings.Builder
	for _, m := range msgs {
		switch m.Role {
		case "user":
			fmt.Fprintf(&b, "\n【用户】%s\n", clipRunes(strings.TrimSpace(m.Content), perMsg))
		case "assistant":
			if s := strings.TrimSpace(m.Content); s != "" {
				fmt.Fprintf(&b, "【助手】%s\n", clipRunes(s, perMsg))
			}
			for _, tc := range m.ToolCalls {
				fmt.Fprintf(&b, "【调用】%s %s\n", tc.Function.Name, clipRunes(tc.Function.Arguments, 120))
			}
		case "tool":
			fmt.Fprintf(&b, "【结果】%s\n", clipRunes(strings.TrimSpace(m.Content), 200))
		}
	}
	return b.String()
}

// baseSummary 取出 system 提示里已有的纪要（没有则空串）
func baseSummary(conv []message) string {
	if len(conv) == 0 {
		return ""
	}
	i := strings.Index(conv[0].Content, summaryMarker)
	if i < 0 {
		return ""
	}
	return strings.TrimSpace(conv[0].Content[i+len(summaryMarker):])
}

func withSummary(root, summary string) string {
	if summary == "" {
		return buildSystem(root)
	}
	return buildSystem(root) + summaryMarker + summary
}

// compactHistory 把最早的若干轮压成纪要，保留最近 keepTurns 轮原文。
// 返回压缩前后的 token 估算值。
func compactHistory(root string, conv *[]message, c *config) (int, int, time.Duration, error) {
	t0 := time.Now()
	m := *conv
	before := estimateTokens(m)

	keep := c.keepTurns
	if keep < 1 {
		keep = 1
	}
	var starts []int
	for i, x := range m {
		if x.Role == "user" {
			starts = append(starts, i)
		}
	}
	if len(starts) <= keep {
		return before, before, 0, fmt.Errorf("只有 %d 轮对话，没有可压缩的部分（保留轮数 %d）", len(starts), keep)
	}

	cut := starts[len(starts)-keep]
	dropped := m[1:cut]
	kept := m[cut:]

	var b strings.Builder
	if prev := baseSummary(m); prev != "" {
		b.WriteString("已有纪要（必须合并）：\n")
		b.WriteString(prev)
		b.WriteString("\n\n待压缩的记录：\n")
	}
	b.WriteString(transcriptOf(dropped, 300))
	tr := b.String()
	if len([]rune(tr)) > maxTranscriptChars {
		tr = string([]rune(tr)[:maxTranscriptChars]) + "\n…（后略）"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Second)
	defer cancel()
	sum, _, err := chatPlain(ctx, c, []message{
		{Role: "system", Content: summaryPrompt},
		{Role: "user", Content: tr},
	}, 700, 0.2)
	if err != nil {
		return before, before, time.Since(t0), err
	}
	sum = strings.TrimSpace(sum)
	if sum == "" {
		return before, before, time.Since(t0), fmt.Errorf("模型返回空纪要（可能把预算耗在思考上）")
	}

	out := make([]message, 0, len(kept)+1)
	out = append(out, message{Role: "system", Content: withSummary(root, sum)})
	out = append(out, kept...)
	*conv = out
	return before, estimateTokens(out), time.Since(t0), nil
}
