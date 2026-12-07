package main

// 内建文件系统工具：glob / grep / batch。
//
// 设计目标：**不依赖任何外部程序**。
// 之前的批量操作要靠 `run` 拼 shell 循环或写 Python 脚本，一旦目标机器上没有
// bash / python / grep / sed，agent 就直接废掉。这三个工具全部用标准库实现，
// 单 exe 拷到任何 Windows 机器都能用。
//
// 与 shell 的取舍：
//   - 遍历、匹配、读写、改名 —— 内建，不经过 shell
//   - 编译、测试、git、以及本机特有的工具链 —— 仍走 run（那是真的需要外部程序）

import (
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
)

// 遍历时跳过的目录名。node_modules 这类动辄几万文件，
// 小模型拿到一屏路径只会浪费上下文。
var globSkipDirs = map[string]bool{
	".git": true, "node_modules": true, ".svn": true,
	"__pycache__": true, ".venv": true, "target": true,
}

// ---------------------------------------------------------------- glob 匹配

// globMatch 判断相对路径（用 / 分隔）是否匹配 pattern。
// 支持 `**` 跨目录、`*` 段内任意字符、`?` 单字符。大小写敏感。
func globMatch(pattern, path string) bool {
	pattern = filepath.ToSlash(strings.TrimPrefix(pattern, "./"))
	path = filepath.ToSlash(strings.TrimPrefix(path, "./"))
	return matchSegs(strings.Split(pattern, "/"), strings.Split(path, "/"))
}

func matchSegs(pat, name []string) bool {
	for len(pat) > 0 {
		if pat[0] == "**" {
			// `**` 吃掉 0 到 n 段；末尾的 `**` 直接匹配剩余全部
			if len(pat) == 1 {
				return true
			}
			for i := 0; i <= len(name); i++ {
				if matchSegs(pat[1:], name[i:]) {
					return true
				}
			}
			return false
		}
		if len(name) == 0 {
			return false
		}
		if !segMatch(pat[0], name[0]) {
			return false
		}
		pat, name = pat[1:], name[1:]
	}
	return len(name) == 0
}

// segMatch 段内通配。按 rune 处理，避免 `?` 只吃掉半个 UTF-8 字符。
func segMatch(pat, s string) bool {
	return segRec([]rune(pat), []rune(s))
}

func segRec(pat, s []rune) bool {
	for len(pat) > 0 {
		switch pat[0] {
		case '*':
			if len(pat) == 1 {
				return true
			}
			for i := 0; i <= len(s); i++ {
				if segRec(pat[1:], s[i:]) {
					return true
				}
			}
			return false
		case '?':
			if len(s) == 0 {
				return false
			}
			pat, s = pat[1:], s[1:]
		default:
			if len(s) == 0 || pat[0] != s[0] {
				return false
			}
			pat, s = pat[1:], s[1:]
		}
	}
	return len(s) == 0
}

// globWalk 遍历 root 下匹配 pattern 的普通文件，返回相对路径（/ 分隔）。
// 返回 (前 limit 个, 总匹配数)。符号链接不跟随，权限错误静默跳过。
func globWalk(root, pattern string, limit int) ([]string, int, error) {
	var out []string
	total := 0
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // 权限/占用问题不该让整次遍历失败
		}
		if d.IsDir() {
			if p != root && globSkipDirs[d.Name()] {
				return filepath.SkipDir
			}
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if globMatch(pattern, rel) {
			total++
			if len(out) < limit {
				out = append(out, rel)
			}
		}
		return nil
	})
	sort.Strings(out)
	return out, total, err
}

// toBool 兼容 JSON 布尔与 "true"/"false" 字符串
func toBool(v any, def bool) bool {
	switch b := v.(type) {
	case bool:
		return b
	case string:
		switch strings.ToLower(strings.TrimSpace(b)) {
		case "true", "1", "yes", "on":
			return true
		case "false", "0", "no", "off":
			return false
		}
	}
	return def
}

// ---------------------------------------------------------------- glob 工具

func doGlob(args map[string]any, root string) string {
	pattern := toStr(args["pattern"])
	if pattern == "" {
		return "缺少 pattern，例：**/*.go 或 **/*_test.go"
	}
	limit := toInt(args["limit"], 200)
	files, total, err := globWalk(root, pattern, limit)
	if err != nil {
		return err.Error()
	}
	if total == 0 {
		return "无匹配（pattern=" + pattern + "）"
	}
	s := strings.Join(files, "\n")
	if total > len(files) {
		s += fmt.Sprintf("\n[共 %d 个，只显示前 %d 个]", total, len(files))
	} else {
		s += fmt.Sprintf("\n[共 %d 个]", total)
	}
	return s
}

// ---------------------------------------------------------------- grep 工具

// grepMaxFile 单文件最大扫描字节数，超过直接跳过（源码不会这么大）
const grepMaxFile = 4 << 20

func doGrep(args map[string]any, root string) string {
	pat := toStr(args["pattern"])
	if pat == "" {
		return "缺少 pattern（Go 正则）"
	}
	fg := toStr(args["glob"])
	if fg == "" {
		fg = "**/*"
	}
	if toBool(args["ignore_case"], false) {
		pat = "(?i)" + pat
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return "正则不合法（Go RE2，不支持 lookahead/lookbehind）: " + err.Error()
	}

	limit := toInt(args["limit"], 80)
	files, total, err := globWalk(root, fg, 20000)
	if err != nil {
		return err.Error()
	}
	if total == 0 {
		return "无文件匹配 glob=" + fg
	}

	var out []string
	hits := 0
	for _, rel := range files {
		full := filepath.Join(root, filepath.FromSlash(rel))
		fi, statErr := os.Stat(full)
		if statErr != nil || fi.Size() > grepMaxFile {
			continue
		}
		data, readErr := os.ReadFile(full)
		if readErr != nil {
			continue
		}
		if bytes.IndexByte(data, 0) >= 0 {
			continue // 二进制
		}
		for i, ln := range strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n") {
			if !re.MatchString(ln) {
				continue
			}
			hits++
			if len(out) < limit {
				text := strings.TrimSpace(ln)
				if len([]rune(text)) > 200 {
					text = string([]rune(text)[:200]) + "…"
				}
				out = append(out, fmt.Sprintf("%s:%d: %s", rel, i+1, text))
			}
		}
	}
	if hits == 0 {
		return "无匹配（pattern=" + pat + "，扫了 " + fmt.Sprint(total) + " 个文件）"
	}
	s := strings.Join(out, "\n")
	if hits > len(out) {
		s += fmt.Sprintf("\n[共 %d 处，只显示前 %d 处]", hits, len(out))
	} else {
		s += fmt.Sprintf("\n[共 %d 处]", hits)
	}
	return s
}

// ---------------------------------------------------------------- batch 工具

// batch 的 delete 首次必须确认清单，用这张表记住哪些 pattern 已经给过清单
var (
	batchMu        sync.Mutex
	batchConfirmed = map[string]bool{}
)

// batchOp 一条待执行的计划。to 为空表示删除；content 非 nil 表示内容替换。
type batchOp struct {
	from    string // 相对路径
	to      string // 相对路径，空=删除
	isWrite bool   // 内容替换：写回 from 而不是重命名
	note    string // 跳过原因
}

func doBatch(args map[string]any, root string) string {
	op := strings.ToLower(strings.TrimSpace(toStr(args["op"])))
	pattern := toStr(args["pattern"])
	if op == "" {
		return "缺少 op，可选：rename / move / copy / delete / replace"
	}
	if pattern == "" {
		return "缺少 pattern，例：**/*.txt"
	}
	if strings.Contains(pattern, "..") {
		return "pattern 不允许包含 .."
	}

	// dry_run 默认 true：先给清单，模型确认后再传 false 真正执行。
	// 这是唯一一处「默认不做事」的设计，因为批量操作一旦搞错就是不可逆的。
	dry := toBool(args["dry_run"], true)
	maxOps := toInt(args["limit"], 1000)

	files, total, err := globWalk(root, pattern, maxOps)
	if err != nil {
		return err.Error()
	}
	if total == 0 {
		return "无匹配（pattern=" + pattern + "）"
	}

	var plan []batchOp
	var skip []string
	forcedDry := false

	switch op {
	case "rename":
		find := toStr(args["find"])
		repl := toStr(args["replace"])
		if find == "" {
			return `rename 需要 find 和 replace。正确写法：{"op":"rename","pattern":"**/*.txt","find":".txt","replace":".md"}`
		}
		seen := map[string]bool{}
		for _, rel := range files {
			base := filepath.Base(rel)
			newBase := strings.ReplaceAll(base, find, repl)
			if newBase == base {
				continue // 不受影响，不列为 skip
			}
			dst := rel
			if dir := filepath.Dir(rel); dir != "." {
				dst = filepath.ToSlash(filepath.Join(dir, newBase))
			} else {
				dst = newBase
			}
			if seen[dst] {
				skip = append(skip, rel+" -> "+dst+"（批次内重名）")
				continue
			}
			if _, e := os.Lstat(filepath.Join(root, filepath.FromSlash(dst))); e == nil {
				skip = append(skip, rel+" -> "+dst+"（目标已存在）")
				continue
			}
			seen[dst] = true
			plan = append(plan, batchOp{from: rel, to: dst})
		}

	case "move", "copy":
		toDir := toStr(args["to"])
		if toDir == "" {
			return op + " 需要 to（目标目录，相对工作目录）"
		}
		if _, e := resolve(root, toDir); e != nil {
			return e.Error()
		}
		for _, rel := range files {
			dst := filepath.ToSlash(filepath.Join(filepath.ToSlash(toDir), filepath.Base(rel)))
			if !dry {
				if mkErr := os.MkdirAll(filepath.Join(root, filepath.FromSlash(toDir)), 0o755); mkErr != nil {
					return "建目录失败: " + mkErr.Error()
				}
			}
			if _, e := os.Lstat(filepath.Join(root, filepath.FromSlash(dst))); e == nil {
				skip = append(skip, rel+" -> "+dst+"（目标已存在）")
				continue
			}
			plan = append(plan, batchOp{from: rel, to: dst})
		}

	case "delete":
		// delete 的不可逆性最高，首次调用强制只给清单：
		// 小模型经常跳过 dry_run 直接传 false，这条兜底能挡住误删
		if !dry && !batchConfirmed[pattern] {
			dry = true
			forcedDry = true
		}
		for _, rel := range files {
			plan = append(plan, batchOp{from: rel, to: ""})
		}

	case "replace":
		find := toStr(args["find"])
		if find == "" {
			return "replace 需要 find（要查找的文本或正则）"
		}
		repl := toStr(args["replace"])
		useRe := toBool(args["regex"], false)
		var re *regexp.Regexp
		if useRe {
			var cerr error
			re, cerr = regexp.Compile(find)
			if cerr != nil {
				return "正则不合法（Go RE2）: " + cerr.Error()
			}
		}
		for _, rel := range files {
			full := filepath.Join(root, filepath.FromSlash(rel))
			fi, statErr := os.Stat(full)
			if statErr != nil || fi.Size() > grepMaxFile {
				skip = append(skip, rel+"（过大或不可读）")
				continue
			}
			data, readErr := os.ReadFile(full)
			if readErr != nil {
				skip = append(skip, rel+"（读取失败）")
				continue
			}
			if bytes.IndexByte(data, 0) >= 0 {
				skip = append(skip, rel+"（二进制）")
				continue
			}
			src := string(data)
			var dst string
			var n int
			if useRe {
				n = len(re.FindAllStringIndex(src, -1))
				dst = re.ReplaceAllString(src, repl)
			} else {
				n = strings.Count(src, find)
				dst = strings.ReplaceAll(src, find, repl)
			}
			if n == 0 || dst == src {
				continue
			}
			plan = append(plan, batchOp{from: rel, isWrite: true, note: fmt.Sprintf("%d 处", n)})
		}

	default:
		return "不支持的 op: " + op + "，可选 rename / move / copy / delete / replace"
	}

	// ---- 输出计划（dry_run）或执行
	var b strings.Builder

	// 没有任何待办时必须明确说「已完成」。
	// 只报「成功 0 项」会让模型以为没做成，然后反复重试同一批操作，
	// 一直到把步数烧光——这是实测中真实发生过的死循环。
	if len(plan) == 0 {
		if len(skip) > 0 {
			fmt.Fprintf(&b, "无需操作：%d 个文件匹配 pattern，但全部被跳过（%s）。",
				len(skip), strings.Join(skip[:min(5, len(skip))], "; "))
			if len(skip) > 5 {
				b.WriteString(" …")
			}
			b.WriteString("\n目标状态已经达成，本任务结束，直接调 done 给出结论。")
		} else {
			fmt.Fprintf(&b, "无需操作：%d 个文件匹配 pattern，但都不满足变更条件。直接调 done。", total)
		}
		return b.String()
	}

	shown := 0
	for _, p := range plan {
		if shown >= 40 {
			fmt.Fprintf(&b, "…另有 %d 个\n", len(plan)-shown)
			break
		}
		switch {
		case p.isWrite:
			fmt.Fprintf(&b, "改 %s（%s）\n", p.from, p.note)
		case p.to == "":
			fmt.Fprintf(&b, "删 %s\n", p.from)
		default:
			fmt.Fprintf(&b, "%s -> %s\n", p.from, p.to)
		}
		shown++
	}
	if len(skip) > 0 {
		fmt.Fprintf(&b, "跳过 %d 个：%s", len(skip), strings.Join(skip[:min(5, len(skip))], "; "))
		if len(skip) > 5 {
			fmt.Fprintf(&b, " …")
		}
		b.WriteString("\n")
	}

	if dry {
		if forcedDry {
			fmt.Fprintf(&b, "\n[已强制 DryRun] delete 首次只给清单（共 %d 项）。确认无误后用同样参数再调一次、并把 dry_run 设为 false，届时才会真正删除。", len(plan))
		} else {
			fmt.Fprintf(&b, "\n[DryRun] 以上是计划，共 %d 项。确认无误后传 dry_run=false 执行。", len(plan))
		}
		batchMu.Lock()
		batchConfirmed[pattern] = true
		batchMu.Unlock()
		return strings.TrimRight(b.String(), "\n")
	}

	// 真执行
	done, failed := 0, 0
	var errs []string
	for _, p := range plan {
		src := filepath.Join(root, filepath.FromSlash(p.from))
		var e error
		switch {
		case p.isWrite:
			// 重新走一遍替换逻辑，避免把整段内容塞进计划结构里
			e = applyReplace(root, p.from, toStr(args["find"]), toStr(args["replace"]), toBool(args["regex"], false))
		case p.to == "":
			e = os.Remove(src)
		case op == "copy":
			e = copyFile(src, filepath.Join(root, filepath.FromSlash(p.to)))
		default:
			e = os.Rename(src, filepath.Join(root, filepath.FromSlash(p.to)))
		}
		if e != nil {
			failed++
			if len(errs) < 5 {
				errs = append(errs, p.from+": "+e.Error())
			}
		} else {
			done++
		}
	}
	fmt.Fprintf(&b, "\n[已执行] 成功 %d 项，失败 %d 项", done, failed)
	if len(errs) > 0 {
		fmt.Fprintf(&b, "\n失败明细：%s", strings.Join(errs, "; "))
	} else {
		// 上面这份清单就是执行结果。小模型很容易在这里再 ls 三五轮确认，
		// 白烧步数，所以直接告诉它「不用再验」。
		b.WriteString("（以上已实际生效，无需再用 ls/run 复查）")
	}
	return b.String()
}

// applyReplace 对单个文件做内容替换并写回（保留原文件权限）
func applyReplace(root, rel, find, repl string, useRe bool) error {
	full := filepath.Join(root, filepath.FromSlash(rel))
	fi, err := os.Stat(full)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return err
	}
	src := string(data)
	var dst string
	if useRe {
		re, cerr := regexp.Compile(find)
		if cerr != nil {
			return cerr
		}
		dst = re.ReplaceAllString(src, repl)
	} else {
		dst = strings.ReplaceAll(src, find, repl)
	}
	return os.WriteFile(full, []byte(dst), fi.Mode().Perm())
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, fi.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
