package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// glob 匹配是这批工具里最容易写错的地方（`**` 的 0 段匹配、`*` 不跨目录），
// 一旦错了 batch 就会静默改错文件，所以用表驱动钉死语义。
func TestGlobMatch(t *testing.T) {
	cases := []struct {
		pattern, path string
		want          bool
	}{
		// ** 匹配 0 段
		{"**/*.go", "main.go", true},
		{"**/*.go", "a/b/c.go", true},
		{"**/*.go", "a/b/c.txt", false},
		// 单 * 不跨目录
		{"*.go", "main.go", true},
		{"*.go", "a/main.go", false},
		// ** 在中间
		{"a/**/b.go", "a/b.go", true},
		{"a/**/b.go", "a/x/y/b.go", true},
		{"a/**/b.go", "c/b.go", false},
		// ** 在末尾
		{"src/**", "src/a/b.c", true},
		{"src/**", "src/a.c", true},
		{"src/**", "other/a.c", false},
		// 只有 **
		{"**", "anything/at/all.txt", true},
		// 前缀目录固定
		{"src/**/*.c", "src/x.c", true},
		{"src/**/*.c", "lib/x.c", false},
		// ? 单字符（按 rune，不是字节）
		{"?.go", "a.go", true},
		{"?.go", "ab.go", false},
		{"?.txt", "中.txt", true},
		{"??.txt", "中文字.txt", false},
		{"???.txt", "中文字.txt", true},
		// 大小写敏感
		{"*.GO", "a.go", false},
		// 多级精确
		{"cmd/**/*_test.go", "cmd/tool/x_test.go", true},
		{"cmd/**/*_test.go", "pkg/tool/x_test.go", false},
	}
	for _, c := range cases {
		if got := globMatch(c.pattern, c.path); got != c.want {
			t.Errorf("globMatch(%q, %q) = %v, want %v", c.pattern, c.path, got, c.want)
		}
	}
}

// makeTree 造一棵测试目录树
func makeTree(t *testing.T, root string, files ...string) {
	t.Helper()
	for _, f := range files {
		p := filepath.Join(root, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("hello\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGlobWalkSkipsNoisyDirs(t *testing.T) {
	root := t.TempDir()
	makeTree(t, root, "a.go", "x/b.go", ".git/c.go", "node_modules/d.go")

	files, total, err := globWalk(root, "**/*.go", 100)
	if err != nil {
		t.Fatal(err)
	}
	if total != 2 {
		t.Fatalf("total = %d, want 2 (跳过 .git 与 node_modules)，得到 %v", total, files)
	}
	joined := strings.Join(files, ",")
	if strings.Contains(joined, ".git") || strings.Contains(joined, "node_modules") {
		t.Fatalf("不该包含忽略目录: %v", files)
	}
}

// dry_run 是这批工具的安全底线：默认调用必须**不产生任何副作用**
func TestBatchDryRunNoSideEffect(t *testing.T) {
	root := t.TempDir()
	makeTree(t, root, "a.txt", "b.txt")

	out := doBatch(map[string]any{
		"op": "rename", "pattern": "**/*.txt",
		"find": ".txt", "replace": ".md",
	}, root)

	if !strings.Contains(out, "DryRun") {
		t.Fatalf("默认应返回 DryRun 计划，实际输出:\n%s", out)
	}
	for _, f := range []string{"a.txt", "b.txt"} {
		if _, err := os.Stat(filepath.Join(root, f)); err != nil {
			t.Fatalf("dry_run 后文件不该消失: %s", f)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "a.md")); err == nil {
		t.Fatal("dry_run 不该真的改名")
	}
}

func TestBatchRenameExecute(t *testing.T) {
	root := t.TempDir()
	makeTree(t, root, "a.txt", "sub/b.txt")

	out := doBatch(map[string]any{
		"op": "rename", "pattern": "**/*.txt",
		"find": ".txt", "replace": ".md", "dry_run": false,
	}, root)
	if !strings.Contains(out, "成功 2") {
		t.Fatalf("期望成功 2 项，实际:\n%s", out)
	}
	for _, f := range []string{"a.md", "sub/b.md"} {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(f))); err != nil {
			t.Fatalf("缺文件 %s", f)
		}
	}
}

// 目标已存在时必须跳过，不能覆盖 —— 覆盖是不可逆的
func TestBatchRenameSkipsExisting(t *testing.T) {
	root := t.TempDir()
	makeTree(t, root, "a.txt", "a.md")
	orig, _ := os.ReadFile(filepath.Join(root, "a.md"))

	out := doBatch(map[string]any{
		"op": "rename", "pattern": "*.txt",
		"find": ".txt", "replace": ".md", "dry_run": false,
	}, root)
	if !strings.Contains(out, "跳过") {
		t.Fatalf("应跳过已存在的目标，实际:\n%s", out)
	}
	now, _ := os.ReadFile(filepath.Join(root, "a.md"))
	if string(now) != string(orig) {
		t.Fatal("已存在的目标文件被覆盖了")
	}
	if _, err := os.Stat(filepath.Join(root, "a.txt")); err != nil {
		t.Fatal("源文件不该消失")
	}
}

func TestBatchReplaceLiteralAndRegex(t *testing.T) {
	root := t.TempDir()
	makeTree(t, root, "a.go")
	os.WriteFile(filepath.Join(root, "a.go"), []byte("foo(1)\nfoo(2)\nbar\n"), 0o644)

	// 字面量
	doBatch(map[string]any{
		"op": "replace", "pattern": "*.go",
		"find": "foo", "replace": "baz", "dry_run": false,
	}, root)
	got, _ := os.ReadFile(filepath.Join(root, "a.go"))
	if string(got) != "baz(1)\nbaz(2)\nbar\n" {
		t.Fatalf("字面量替换结果错: %q", got)
	}

	// 正则 + 捕获组
	doBatch(map[string]any{
		"op": "replace", "pattern": "*.go",
		"find": `baz\((\d)\)`, "replace": "qux[$1]", "regex": true, "dry_run": false,
	}, root)
	got, _ = os.ReadFile(filepath.Join(root, "a.go"))
	if string(got) != "qux[1]\nqux[2]\nbar\n" {
		t.Fatalf("正则替换结果错: %q", got)
	}
}

func TestBatchMoveCreatesDir(t *testing.T) {
	root := t.TempDir()
	makeTree(t, root, "a.log", "b.log")

	out := doBatch(map[string]any{
		"op": "move", "pattern": "*.log", "to": "logs", "dry_run": false,
	}, root)
	if !strings.Contains(out, "成功 2") {
		t.Fatalf("期望成功 2 项:\n%s", out)
	}
	for _, f := range []string{"logs/a.log", "logs/b.log"} {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(f))); err != nil {
			t.Fatalf("缺文件 %s", f)
		}
	}
}

func TestGrep(t *testing.T) {
	root := t.TempDir()
	makeTree(t, root, "a.go", "sub/b.go", "c.bin")
	os.WriteFile(filepath.Join(root, "a.go"), []byte("package demo\n\nfunc Hello() {}\n"), 0o644)
	os.WriteFile(filepath.Join(root, "sub/b.go"), []byte("func helper() {} // Hello\n"), 0o644)
	os.WriteFile(filepath.Join(root, "c.bin"), []byte("Hello\x00\x01"), 0o644)

	out := doGrep(map[string]any{"pattern": `func \w+\(`}, root)
	if !strings.Contains(out, "a.go:3:") || !strings.Contains(out, "sub/b.go:1:") {
		t.Fatalf("grep 结果不对:\n%s", out)
	}
	if strings.Contains(out, "c.bin") {
		t.Fatal("二进制文件不该被搜")
	}

	// glob 限定范围
	out = doGrep(map[string]any{"pattern": "Hello", "glob": "**/b.go"}, root)
	if !strings.Contains(out, "sub/b.go") || strings.Contains(out, "a.go") {
		t.Fatalf("glob 限定失效:\n%s", out)
	}

	// 非法正则要给可读错误，而不是 panic
	out = doGrep(map[string]any{"pattern": "(?=look)"}, root)
	if !strings.Contains(out, "不支持") {
		t.Fatalf("非法正则应给出提示:\n%s", out)
	}
}

// delete 的不可逆性最高：首次即使传 dry_run=false 也必须只给清单
func TestBatchDeleteRequiresConfirm(t *testing.T) {
	batchMu.Lock()
	batchConfirmed = map[string]bool{}
	batchMu.Unlock()

	root := t.TempDir()
	makeTree(t, root, "x.log", "y.log")

	args := map[string]any{"op": "delete", "pattern": "**/*.log", "dry_run": false}
	out := doBatch(args, root)
	if !strings.Contains(out, "强制 DryRun") {
		t.Fatalf("首次 delete 应被降级为 DryRun，实际:\n%s", out)
	}
	for _, f := range []string{"x.log", "y.log"} {
		if _, err := os.Stat(filepath.Join(root, f)); err != nil {
			t.Fatalf("首次调用不该真的删除: %s", f)
		}
	}

	// 第二次（已确认过清单）才真正执行
	out = doBatch(args, root)
	if !strings.Contains(out, "成功 2") {
		t.Fatalf("确认后应真正删除:\n%s", out)
	}
	for _, f := range []string{"x.log", "y.log"} {
		if _, err := os.Stat(filepath.Join(root, f)); err == nil {
			t.Fatalf("文件应已删除: %s", f)
		}
	}
}

// batch 的 pattern 里出现 .. 必须拒绝，否则可穿越工作目录
func TestBatchRejectsDotDot(t *testing.T) {
	root := t.TempDir()
	out := doBatch(map[string]any{"op": "delete", "pattern": "../**/*"}, root)
	if !strings.Contains(out, "不允许") {
		t.Fatalf("含 .. 的 pattern 应被拒绝:\n%s", out)
	}
}
