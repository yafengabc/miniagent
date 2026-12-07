//go:build bench

// compact_bench_test.go —— 只量「压缩对首 token 延迟的影响」，不进常规测试。
//
// 背景：正常运行时历史只追加，llama-server 前缀缓存命中，每轮首 token 约 0.2s。
// 压缩会改写 system 提示 → 缓存从第一个 token 起就失效 → 下一轮要重算整段 prefill。
// 这个测试就是用真实 K 线量出这笔账，而不是拍脑袋估算。
//
// 跑法：MINIAGENT_BENCH=1 go test -tags bench -run TestCompactBench -v -timeout 900s
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func benchConv(root string, turns, fillerLen int) []message {
	filler := strings.Repeat("    if err != nil {\n        return fmt.Errorf(\"open: %w\", err)\n    }\n", fillerLen/100)
	m := []message{{Role: "system", Content: buildSystem(root)}}
	for i := 0; i < turns; i++ {
		id := fmt.Sprintf("c%d", i)
		m = append(m,
			message{Role: "user", Content: fmt.Sprintf("第 %d 轮：把 handler_%d.go 里的边界判断修好，跑测试确认", i+1, i+1)},
			message{Role: "assistant", Content: "先读文件确认现状。", ToolCalls: []toolCall{{
				ID: id, Type: "function",
				Function: fnCall{Name: "read", Arguments: fmt.Sprintf(`{"path":"handler_%d.go"}`, i+1)},
			}}},
			message{Role: "tool", ToolCallID: id, Content: fmt.Sprintf("(%d 行)\n%s", fillerLen/50, filler)},
			message{Role: "assistant", Content: fmt.Sprintf("已修好 handler_%d.go 的边界判断，测试通过。", i+1)},
		)
	}
	return m
}

func TestCompactBench(t *testing.T) {
	if os.Getenv("MINIAGENT_BENCH") == "" {
		t.Skip("设置 MINIAGENT_BENCH=1 才跑（需要 8080 上的 llama-server）")
	}
	root, _ := filepath.Abs(".")
	initPalette()
	pyCmd = detectPython(root)

	llm := builtinSettings()
	c := &config{
		llm: llm, steps: 8, autoCompact: true, compactAt: 60000, keepTurns: 2,
	}

	conv := benchConv(root, 40, 1800)
	t.Logf("构造 %d 轮，估算 %d tok", 40, estimateTokens(conv))

	// 1) 预热：第一次请求必然全量 prefill
	ctx := context.Background()
	probe := append(append([]message{}, conv...), message{Role: "user", Content: "继续"})
	t0 := time.Now()
	tr, err := chatStream(ctx, c.prov(), probe, 60, false)
	if err != nil {
		t.Fatalf("预热请求失败: %v", err)
	}
	t.Logf("预热（全量 prefill）: prompt=%d tok, prefill=%.0f tok/s, 首token=%.2fs, 总 %.1fs",
		tr.Timings.PromptN, tr.Timings.PromptPerSecond, tr.TTFT.Seconds(), time.Since(t0).Seconds())

	// 2) 增量：历史不变、只追加一条，前缀缓存应命中
	probe2 := append(append([]message{}, probe...),
		message{Role: "assistant", Content: "好"},
		message{Role: "user", Content: "再看一个文件"})
	tr2, err := chatStream(ctx, c.prov(), probe2, 60, false)
	if err != nil {
		t.Fatalf("增量请求失败: %v", err)
	}
	t.Logf("增量（缓存命中）: prompt=%d tok, prefill=%.0f tok/s, 首token=%.2fs",
		tr2.Timings.PromptN, tr2.Timings.PromptPerSecond, tr2.TTFT.Seconds())

	// 3) 压缩
	before, after, dt, err := compactHistory(root, &conv, c)
	if err != nil {
		t.Fatalf("压缩失败: %v", err)
	}
	t.Logf("压缩: %d tok -> %d tok，耗时 %.1fs（摘要 %d 字）",
		before, after, dt.Seconds(), len([]rune(baseSummary(conv))))
	t.Logf("纪要内容：\n%s", baseSummary(conv))

	// 4) 压缩后第一轮：system 变了，必须全量重算
	probe3 := append(append([]message{}, conv...), message{Role: "user", Content: "继续"})
	t3 := time.Now()
	tr3, err := chatStream(ctx, c.prov(), probe3, 60, false)
	if err != nil {
		t.Fatalf("压缩后请求失败: %v", err)
	}
	t.Logf("压缩后首轮: prompt=%d tok, prefill=%.0f tok/s, 首token=%.2fs, 总 %.1fs",
		tr3.Timings.PromptN, tr3.Timings.PromptPerSecond, tr3.TTFT.Seconds(), time.Since(t3).Seconds())

	t.Logf("结论：压缩省下 %d tok，代价是下一轮首 token %.2fs（增量为 %.2fs）",
		before-after, tr3.TTFT.Seconds(), tr2.TTFT.Seconds())

	// 5) 压缩后再追加一轮，应恢复增量命中
	probe4 := append(append([]message{}, probe3...),
		message{Role: "assistant", Content: "好"},
		message{Role: "user", Content: "继续"})
	tr4, err := chatStream(ctx, c.prov(), probe4, 60, false)
	if err == nil {
		t.Logf("压缩后增量: prompt=%d tok, 首token=%.2fs（应恢复到亚秒级）",
			tr4.Timings.PromptN, tr4.TTFT.Seconds())
	}
}
