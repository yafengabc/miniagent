package main

// LLM 端点配置：一个 JSON 文件 + 多个 provider，可切本地 llama.cpp，
// 也可接 DeepSeek / OpenAI / OpenRouter 这类远程 OpenAI 兼容端点。
//
// 配置文件查找顺序（先命中先用）：
//   1. -config 显式指定
//   2. 可执行文件同目录 miniagent.json   ← 便携优先：exe 和 json 一起拷走
//   3. 当前工作目录 miniagent.json
//   4. ~/.miniagent/config.json
// 都没有就用内置默认（本地 llama-server 8080 + 预置的 deepseek）。

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	builtinURL      = "http://127.0.0.1:8080/v1/chat/completions"
	builtinModel    = "minicpm5-q4km"
	configFileName  = "miniagent.json"
	defaultTemp     = 0.2
	defaultMaxToken = stepMaxTokens
	defaultTimeout  = 10 * time.Minute
)

// Provider 一个 OpenAI 兼容端点。字段均为零值可用（有默认值兜底）。
type Provider struct {
	URL         string            `json:"url"`
	Model       string            `json:"model"`
	APIKey      string            `json:"api_key,omitempty"`     // 支持 env:NAME / ${NAME} / 裸值
	Temperature *float64          `json:"temperature,omitempty"` // 缺省 0.2
	MaxTokens   int               `json:"max_tokens,omitempty"`  // 缺省 900
	Think       bool              `json:"think,omitempty"`       // 思考模式
	ThinkMode   string            `json:"think_mode,omitempty"`  // template | effort | none
	StreamUsage *bool             `json:"stream_usage,omitempty"` // 请求 stream_options.include_usage
	TimeoutSec  int               `json:"timeout_sec,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Body        map[string]any    `json:"body,omitempty"` // 原样并入请求体，兜底用

	dirty bool // 运行期改动过，/save 时提示
}

// effTemp / effMaxTokens / effTimeout 给出有效值，避免零值语义歧义。
func (p *Provider) effTemp() float64 {
	if p.Temperature == nil {
		return defaultTemp
	}
	return *p.Temperature
}

func (p *Provider) effMaxTokens() int {
	if p.MaxTokens <= 0 {
		return defaultMaxToken
	}
	return p.MaxTokens
}

func (p *Provider) effTimeout() time.Duration {
	if p.TimeoutSec <= 0 {
		return defaultTimeout
	}
	return time.Duration(p.TimeoutSec) * time.Second
}

// effThinkMode：本地回环默认用 llama.cpp 的 chat_template_kwargs，
// 远程默认不发（OpenAI 对未知参数会 400），显式配置优先。
func (p *Provider) effThinkMode() string {
	if m := strings.ToLower(strings.TrimSpace(p.ThinkMode)); m != "" {
		return m
	}
	if isLoopback(p.URL) {
		return "template"
	}
	return "none"
}

func (p *Provider) effStreamUsage() bool {
	if p.StreamUsage != nil {
		return *p.StreamUsage
	}
	return !isLoopback(p.URL) // 远程靠 usage 出统计，本地有 timings
}

func (p *Provider) host() string {
	u, err := url.Parse(p.URL)
	if err != nil || u.Host == "" {
		return p.URL
	}
	return u.Host
}

func isLoopback(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "localhost" || h == "127.0.0.1" || h == "::1" || h == "0.0.0.0" || strings.HasSuffix(h, ".local")
}

// ---------------------------------------------------------------- 密钥

var envRefRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)`)

// expandEnv 把 env:NAME / ${NAME} / $NAME 展开成实际值；裸值原样返回。
func expandEnv(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if name, ok := strings.CutPrefix(s, "env:"); ok {
		return os.Getenv(strings.TrimSpace(name))
	}
	return envRefRe.ReplaceAllStringFunc(s, func(m string) string {
		name := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(m, "$"), "{"), "}")
		return os.Getenv(name)
	})
}

// envKeyFor 按域名猜一个约定俗成的环境变量，省得每次手填 key。
func envKeyFor(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "MINIAGENT_API_KEY"
	}
	h := strings.ToLower(u.Hostname())
	switch {
	case strings.Contains(h, "deepseek"):
		return "DEEPSEEK_API_KEY"
	case strings.Contains(h, "openrouter"):
		return "OPENROUTER_API_KEY"
	case strings.Contains(h, "moonshot"), strings.Contains(h, "kimi"):
		return "MOONSHOT_API_KEY"
	case strings.Contains(h, "siliconflow"):
		return "SILICONFLOW_API_KEY"
	case strings.Contains(h, "dashscope"), strings.Contains(h, "aliyuncs"):
		return "DASHSCOPE_API_KEY"
	case strings.Contains(h, "bigmodel"), strings.Contains(h, "zhipu"):
		return "ZHIPU_API_KEY"
	case strings.Contains(h, "volces"), strings.Contains(h, "volcengine"):
		return "ARK_API_KEY"
	case strings.Contains(h, "mistral"):
		return "MISTRAL_API_KEY"
	case strings.Contains(h, "groq"):
		return "GROQ_API_KEY"
	case strings.Contains(h, "openai"):
		return "OPENAI_API_KEY"
	}
	return "MINIAGENT_API_KEY"
}

// resolvedKey 取最终密钥：provider 配置 > 域名对应环境变量 > 通用环境变量。
func (p *Provider) resolvedKey() string {
	if k := expandEnv(p.APIKey); k != "" {
		return k
	}
	if k := os.Getenv(envKeyFor(p.URL)); k != "" {
		return k
	}
	return os.Getenv("MINIAGENT_API_KEY")
}

// ---------------------------------------------------------------- 配置集合

type llmSettings struct {
	Default   string               `json:"default,omitempty"`
	Providers map[string]*Provider `json:"providers"`

	path    string // 已加载的文件路径；空表示用内置默认
	current string
	raw     map[string]any // 原始 JSON，保存时保留未知顶层字段
}

func boolPtr(b bool) *bool       { return &b }
func floatPtr(f float64) *float64 { return &f }

func builtinSettings() *llmSettings {
	return &llmSettings{
		Default: "local",
		Providers: map[string]*Provider{
			"local": {
				URL:   builtinURL,
				Model: builtinModel,
			},
			// 预置一个外部模型，填好 DEEPSEEK_API_KEY 就能 /provider deepseek
			"deepseek": {
				URL:         "https://api.deepseek.com/v1/chat/completions",
				Model:       "deepseek-chat",
				APIKey:      "env:DEEPSEEK_API_KEY",
				MaxTokens:   4096,
				ThinkMode:   "none",
				StreamUsage: boolPtr(true),
				TimeoutSec:  120,
			},
			"deepseek-r1": {
				URL:         "https://api.deepseek.com/v1/chat/completions",
				Model:       "deepseek-reasoner",
				APIKey:      "env:DEEPSEEK_API_KEY",
				MaxTokens:   8192,
				ThinkMode:   "none",
				StreamUsage: boolPtr(true),
				TimeoutSec:  300,
			},
		},
		current: "local",
	}
}

// findConfigPath 返回第一个存在的配置文件；都不存在时返回 path==""。
func findConfigPath(explicit string) string {
	if explicit != "" {
		return explicit
	}
	var cands []string
	if exe, err := os.Executable(); err == nil {
		cands = append(cands, filepath.Join(filepath.Dir(exe), configFileName))
	}
	if wd, err := os.Getwd(); err == nil {
		cands = append(cands, filepath.Join(wd, configFileName))
	}
	if home, err := os.UserHomeDir(); err == nil {
		cands = append(cands, filepath.Join(home, ".miniagent", "config.json"))
	}
	for _, c := range cands {
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return c
		}
	}
	return ""
}

// defaultSavePath 用户没指定路径时，配置写在 exe 旁边（便携）。
func defaultSavePath() string {
	if exe, err := os.Executable(); err == nil {
		return filepath.Join(filepath.Dir(exe), configFileName)
	}
	return configFileName
}

func loadLLM(explicit string) (*llmSettings, error) {
	path := findConfigPath(explicit)
	if path == "" {
		s := builtinSettings()
		if explicit != "" {
			// 显式指定但不存在：不报错，按内置默认跑，保存时再落到该路径
			s.path = explicit
		}
		return s, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取配置 %s: %w", path, err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("解析配置 %s: %w（应为 JSON）", path, err)
	}
	s := builtinSettings()
	s.path = path
	s.raw = raw
	if v, ok := raw["default"].(string); ok && v != "" {
		s.Default = v
	}
	// providers 与内置合并：文件里没写的字段沿用内置同名 provider 的值
	if pm, ok := raw["providers"].(map[string]any); ok {
		for name, v := range pm {
			b, err := json.Marshal(v)
			if err != nil {
				continue
			}
			p := &Provider{}
			if base, ok := s.Providers[name]; ok {
				cp := *base
				p = &cp
			}
			if err := json.Unmarshal(b, p); err != nil {
				return nil, fmt.Errorf("provider %q 配置有误: %w", name, err)
			}
			s.Providers[name] = p
		}
	}
	if _, ok := s.Providers[s.Default]; !ok {
		names := s.names()
		if len(names) > 0 {
			s.Default = names[0]
		}
	}
	s.current = s.Default
	return s, nil
}

func (s *llmSettings) names() []string {
	out := make([]string, 0, len(s.Providers))
	for n := range s.Providers {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func (s *llmSettings) provider() *Provider {
	if p, ok := s.Providers[s.current]; ok {
		return p
	}
	// 兜底：绝不返回 nil，否则调用处到处要判空
	p := &Provider{URL: builtinURL, Model: builtinModel}
	s.Providers[s.current] = p
	return p
}

func (s *llmSettings) switchTo(name string) error {
	if _, ok := s.Providers[name]; !ok {
		return fmt.Errorf("没有 provider %q，可用：%s", name, strings.Join(s.names(), ", "))
	}
	s.current = name
	s.Default = name // 下次启动默认用它
	return nil
}

// save 把当前内存状态写回文件；未知顶层字段原样保留。
func (s *llmSettings) save(path string) error {
	if path == "" {
		path = s.path
	}
	if path == "" {
		path = defaultSavePath()
	}
	out := map[string]any{}
	for k, v := range s.raw {
		out[k] = v
	}
	out["default"] = s.Default
	out["providers"] = s.Providers
	buf, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	buf = append(buf, '\n')
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if _, err := os.Stat(dir); err != nil {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return err
			}
		}
	}
	if err := os.WriteFile(path, buf, 0o600); err != nil {
		return err
	}
	s.path = path
	s.raw = out
	for _, p := range s.Providers {
		p.dirty = false
	}
	return nil
}

// ---------------------------------------------------------------- 请求体构造

// buildBody 拼请求 JSON：基础字段 + 思考参数 + 流式 usage + 用户自定义 body。
// 用 map 而不是结构体，是为了让 body 里任意字段能覆盖/追加。
func buildBody(p *Provider, msgs []message, maxTokens int, stream, withTools bool) ([]byte, error) {
	body := map[string]any{
		"model":       p.Model,
		"messages":    msgs,
		"stream":      stream,
		"temperature": p.effTemp(),
	}
	if maxTokens > 0 {
		body["max_tokens"] = maxTokens
	}
	if withTools {
		body["tools"] = toolsJSON
		body["tool_choice"] = "auto"
	}
	switch p.effThinkMode() {
	case "template":
		body["chat_template_kwargs"] = map[string]any{"enable_thinking": p.Think}
	case "effort":
		if p.Think {
			body["reasoning_effort"] = "high"
		} else {
			body["reasoning_effort"] = "low"
		}
	}
	if stream && p.effStreamUsage() {
		body["stream_options"] = map[string]any{"include_usage": true}
	}
	for k, v := range p.Body {
		if k == "" {
			continue
		}
		body[k] = v
	}
	return json.Marshal(body)
}

// withTemp 覆盖已构造好的请求体里的 temperature（摘要这类内部请求要固定低温度）。
func withTemp(body []byte, temp float64) []byte {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return body
	}
	m["temperature"] = temp
	b, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return b
}

// headersFor 返回要挂的 HTTP 头。用户自定义 headers 优先（含 Authorization 覆盖）。
func headersFor(p *Provider) map[string]string {
	out := map[string]string{"Content-Type": "application/json"}
	if key := p.resolvedKey(); key != "" {
		out["Authorization"] = "Bearer " + key
	}
	for k, v := range p.Headers {
		if k == "" {
			continue
		}
		out[k] = expandEnv(v)
	}
	return out
}

// maskKey 日志/界面里只露头尾，避免整串贴到终端留下痕迹。
func maskKey(k string) string {
	if k == "" {
		return "(未配置)"
	}
	if len(k) <= 10 {
		return "****"
	}
	return k[:4] + "..." + k[len(k)-4:]
}

// modelsURL 从 chat/completions 推出 /models 端点，用于 /models 列表探测。
func modelsURL(raw string) string {
	s := strings.TrimRight(strings.TrimSpace(raw), "/")
	for _, suffix := range []string{"/chat/completions", "/completions", "/responses"} {
		if strings.HasSuffix(s, suffix) {
			return strings.TrimSuffix(s, suffix) + "/models"
		}
	}
	return s + "/models"
}
