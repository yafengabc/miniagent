package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExpandEnv(t *testing.T) {
	t.Setenv("MY_KEY", "sk-abc123")
	cases := map[string]string{
		"env:MY_KEY":      "sk-abc123",
		"${MY_KEY}":       "sk-abc123",
		"$MY_KEY":         "sk-abc123",
		"prefix-$MY_KEY!": "prefix-sk-abc123!",
		"sk-plain":        "sk-plain",
		"":                "",
	}
	for in, want := range cases {
		if got := expandEnv(in); got != want {
			t.Errorf("expandEnv(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIsLoopback(t *testing.T) {
	yes := []string{
		"http://127.0.0.1:8080/v1/chat/completions",
		"http://localhost:11434/v1/chat/completions",
		"http://[::1]:8080/v1",
	}
	no := []string{
		"https://api.deepseek.com/v1/chat/completions",
		"https://openrouter.ai/api/v1/chat/completions",
		"not a url",
	}
	for _, u := range yes {
		if !isLoopback(u) {
			t.Errorf("isLoopback(%q) 应为 true", u)
		}
	}
	for _, u := range no {
		if isLoopback(u) {
			t.Errorf("isLoopback(%q) 应为 false", u)
		}
	}
}

// 思考参数口径：本地默认 template（llama.cpp），远程默认 none
// —— OpenAI 系对未知字段会 400，不能默认塞 chat_template_kwargs。
func TestThinkModeDefault(t *testing.T) {
	local := &Provider{URL: "http://127.0.0.1:8080/v1/chat/completions"}
	remote := &Provider{URL: "https://api.deepseek.com/v1/chat/completions"}
	if got := local.effThinkMode(); got != "template" {
		t.Errorf("本地默认口径 = %q, want template", got)
	}
	if got := remote.effThinkMode(); got != "none" {
		t.Errorf("远程默认口径 = %q, want none", got)
	}
	remote.ThinkMode = "effort"
	if got := remote.effThinkMode(); got != "effort" {
		t.Errorf("显式配置应为 effort，得到 %q", got)
	}
}

func TestBuildBody(t *testing.T) {
	remote := &Provider{
		URL:   "https://api.deepseek.com/v1/chat/completions",
		Model: "deepseek-chat",
		Body:  map[string]any{"top_p": 0.9},
	}
	raw, err := buildBody(remote, []message{{Role: "user", Content: "hi"}}, 100, true, false)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m["model"] != "deepseek-chat" {
		t.Errorf("model = %v", m["model"])
	}
	if _, ok := m["tools"]; ok {
		t.Error("withTools=false 不应带 tools")
	}
	if _, ok := m["chat_template_kwargs"]; ok {
		t.Error("远程端点默认不应带 chat_template_kwargs")
	}
	if m["top_p"] != 0.9 {
		t.Errorf("body 自定义字段没并进去: %v", m["top_p"])
	}
	if _, ok := m["stream_options"]; !ok {
		t.Error("远程端点默认应请求 stream_options.include_usage")
	}

	local := &Provider{URL: "http://127.0.0.1:8080/v1/chat/completions", Model: "m", Think: true}
	raw, _ = buildBody(local, nil, 0, true, true)
	m = map[string]any{}
	json.Unmarshal(raw, &m)
	if _, ok := m["max_tokens"]; ok {
		t.Error("maxTokens=0 不应写 max_tokens")
	}
	kw, ok := m["chat_template_kwargs"].(map[string]any)
	if !ok || kw["enable_thinking"] != true {
		t.Errorf("本地 think=true 应带 enable_thinking=true: %v", m["chat_template_kwargs"])
	}
}

func TestModelsURL(t *testing.T) {
	cases := map[string]string{
		"http://127.0.0.1:8080/v1/chat/completions":  "http://127.0.0.1:8080/v1/models",
		"https://api.deepseek.com/v1/chat/completions": "https://api.deepseek.com/v1/models",
		"https://api.openai.com/v1/":                 "https://api.openai.com/v1/models",
	}
	for in, want := range cases {
		if got := modelsURL(in); got != want {
			t.Errorf("modelsURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestMaskKey(t *testing.T) {
	if got := maskKey(""); got != "(未配置)" {
		t.Errorf("空 key 展示 = %q", got)
	}
	if got := maskKey("sk-1234567890abcdef"); strings.Contains(got, "234567890") {
		t.Errorf("掩码泄露了中段: %q", got)
	}
	if got := maskKey("short"); got != "****" {
		t.Errorf("短 key 应全掩，得到 %q", got)
	}
}

// 配置文件读入/落盘往返：未知顶层字段要保留，provider 未写字段要沿用内置。
func TestConfigRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "miniagent.json")
	src := `{
  "default": "ds",
  "my_note": "keep me",
  "providers": {
    "ds": {"url": "https://api.deepseek.com/v1/chat/completions", "model": "deepseek-chat", "api_key": "env:DEEPSEEK_API_KEY"}
  }
}`
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	s, err := loadLLM(path)
	if err != nil {
		t.Fatal(err)
	}
	if s.current != "ds" {
		t.Fatalf("current = %q, want ds", s.current)
	}
	p := s.provider()
	if p.effMaxTokens() != defaultMaxToken {
		t.Errorf("未配置 max_tokens 应回落到默认 %d，得到 %d", defaultMaxToken, p.effMaxTokens())
	}
	if p.ThinkMode != "" {
		t.Errorf("内置 ds 不应继承内置 deepseek 的字段，ThinkMode=%q", p.ThinkMode)
	}

	p.Model = "deepseek-reasoner"
	p.Think = true
	if err := s.save(path); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "keep me") {
		t.Error("未知顶层字段 my_note 没保留")
	}
	s2, err := loadLLM(path)
	if err != nil {
		t.Fatal(err)
	}
	if s2.provider().Model != "deepseek-reasoner" || !s2.provider().Think {
		t.Error("落盘后重新加载没拿到修改")
	}
}

func TestProviderFallbackWhenMissing(t *testing.T) {
	s := builtinSettings()
	if err := s.switchTo("nope"); err == nil {
		t.Fatal("不存在的 provider 应报错")
	}
	// provider() 绝不能返回 nil，否则调用处到处要判空
	if p := s.provider(); p == nil {
		t.Fatal("provider() 返回 nil")
	}
}
