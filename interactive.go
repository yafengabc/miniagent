// interactive.go —— 交互式输入行编辑
//
// 目标：在 Windows 控制台里像 shell 一样好用（方向键翻历史、左右移动、Ctrl+U 清行），
// 同时在 stdin 被重定向（管道/脚本）时自动降级为普通按行读取，
// 这样 `echo "/help" | miniagent.exe` 也能跑。
package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

const (
	vkBack   = 0x08
	vkReturn = 0x0D
	vkEscape = 0x1B
	vkEnd    = 0x23
	vkHome   = 0x24
	vkLeft   = 0x25
	vkUp     = 0x26
	vkRight  = 0x27
	vkDown   = 0x28
	vkDelete = 0x2E
)

var procReadConsoleInputW = kernel32.NewProc("ReadConsoleInputW")

// keyRecord 对应 Win32 KEY_EVENT_RECORD（x64 布局，共 16 字节）
type keyRecord struct {
	KeyDown         int32
	RepeatCount     uint16
	VirtualKeyCode  uint16
	VirtualScanCode uint16
	UnicodeChar     uint16
	ControlKeyState uint32
}

// inputRecord 对应 Win32 INPUT_RECORD：2 字节事件类型 + 2 字节对齐 + 16 字节联合体。
// 末尾补 4 字节只为把结构体对齐到 4，保证 Event 落在 4 的倍数地址上
// （Win32 里 sizeof(INPUT_RECORD) == 20，内核只写 20 字节，多的 4 字节不会被碰）。
type inputRecord struct {
	EventType uint16
	_         uint16
	Event     [16]byte
	_         uint32
}

var (
	lineHistory []string
	histFile    string
	stdinReader *bufio.Reader
	consoleIn   syscall.Handle
	consoleOK   bool
)

func consoleMode(h syscall.Handle) (uint32, bool) {
	var m uint32
	r, _, _ := procGetConsoleMode.Call(uintptr(h), uintptr(unsafe.Pointer(&m)))
	return m, r != 0
}

func setConsoleMode(h syscall.Handle, m uint32) {
	procSetConsoleMode.Call(uintptr(h), uintptr(m))
}

func initInteractive() {
	stdinReader = bufio.NewReader(os.Stdin)
	// GetConsoleMode 只对真正的控制台句柄成功；管道/重定向会失败 → 走降级路径
	if h, err := syscall.GetStdHandle(syscall.STD_INPUT_HANDLE); err == nil {
		if _, ok := consoleMode(h); ok {
			consoleIn = h
			consoleOK = true
		}
	}

	if home, err := os.UserHomeDir(); err == nil {
		histFile = filepath.Join(home, ".miniagent_history")
		if data, err := os.ReadFile(histFile); err == nil {
			text := strings.ReplaceAll(string(data), "\r\n", "\n")
			for _, l := range strings.Split(text, "\n") {
				if strings.TrimSpace(l) != "" {
					lineHistory = append(lineHistory, l)
				}
			}
		}
	}
	if len(lineHistory) > 200 {
		lineHistory = lineHistory[len(lineHistory)-200:]
	}
}

func addHistory(s string) {
	if s == "" {
		return
	}
	if n := len(lineHistory); n > 0 && lineHistory[n-1] == s {
		return
	}
	lineHistory = append(lineHistory, s)
}

func saveHistory() {
	if histFile == "" || len(lineHistory) == 0 {
		return
	}
	if len(lineHistory) > 200 {
		lineHistory = lineHistory[len(lineHistory)-200:]
	}
	f, err := os.OpenFile(histFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	w := bufio.NewWriter(f)
	for _, l := range lineHistory {
		fmt.Fprintln(w, l)
	}
	w.Flush()
}

func readLinePrompt(prompt string) (string, bool) {
	if consoleOK {
		return consoleReadLine(prompt)
	}
	return plainReadLine(prompt)
}

// stripEsc 去掉管道输入里混进来的终端控制序列（方向键会变成 ESC [ A 这种）
func stripEsc(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != 0x1b {
			b.WriteByte(s[i])
			continue
		}
		i++
		if i < len(s) && (s[i] == '[' || s[i] == 'O') {
			i++
			for i < len(s) && ((s[i] >= '0' && s[i] <= '9') || s[i] == ';') {
				i++
			}
		}
	}
	return b.String()
}

func plainReadLine(prompt string) (string, bool) {
	fmt.Print(prompt)
	s, err := stdinReader.ReadString('\n')
	if err != nil && s == "" {
		fmt.Println()
		return "", false
	}
	s = strings.TrimRight(s, "\r\n")
	clean := stripEsc(s)
	// 管道模式下按方向键只会送来 ESC 序列，此时回显上一条历史
	if strings.TrimSpace(clean) == "" && len(lineHistory) > 0 && strings.Contains(s, "\x1b[A") {
		last := lineHistory[len(lineHistory)-1]
		fmt.Println(last)
		return last, true
	}
	return clean, true
}

// runeWidth 估算显示宽度，用于把光标移到正确位置（CJK 占两列）
func runeWidth(r rune) int {
	switch {
	case r < 0x1100:
		return 1
	case r >= 0x1100 && r <= 0x115F,
		r >= 0x2E80 && r <= 0xA4CF,
		r >= 0xAC00 && r <= 0xD7A3,
		r >= 0xF900 && r <= 0xFAFF,
		r >= 0xFE30 && r <= 0xFE6F,
		r >= 0xFF00 && r <= 0xFF60,
		r >= 0xFFE0 && r <= 0xFFE6,
		r >= 0x1F300 && r <= 0x1F64F,
		r >= 0x1F900 && r <= 0x1F9FF:
		return 2
	}
	return 1
}

func redraw(prompt string, buf []rune, pos int) {
	fmt.Print("\r\x1b[K")
	fmt.Print(prompt)
	fmt.Print(string(buf))
	back := 0
	for _, r := range buf[pos:] {
		back += runeWidth(r)
	}
	if back > 0 {
		fmt.Printf("\x1b[%dD", back)
	}
}

// consoleReadLine 用 ReadConsoleInputW 自己实现行编辑。
// 关键点：必须临时关掉 ENABLE_PROCESSED_INPUT，否则 Ctrl+C 会直接
// 触发 CTRL_C_EVENT 结束进程，收不到按键事件。
func consoleReadLine(prompt string) (string, bool) {
	old, ok := consoleMode(consoleIn)
	if ok {
		setConsoleMode(consoleIn, old&^0x0001)
		defer setConsoleMode(consoleIn, old)
	}

	var buf []rune
	pos := 0
	histIdx := len(lineHistory)
	draft := ""

	redraw(prompt, buf, pos)

	var rec inputRecord
	for {
		var n uint32
		r, _, _ := procReadConsoleInputW.Call(uintptr(consoleIn),
			uintptr(unsafe.Pointer(&rec)), 1, uintptr(unsafe.Pointer(&n)))
		if r == 0 {
			fmt.Print("\r\n")
			return "", false
		}
		// 只处理键盘事件（1），忽略鼠标、窗口缩放等
		if n == 0 || rec.EventType != 1 {
			continue
		}
		k := (*keyRecord)(unsafe.Pointer(&rec.Event[0]))
		if k.KeyDown == 0 {
			continue
		}
		rc := int(k.RepeatCount)
		if rc < 1 {
			rc = 1
		}

		switch k.VirtualKeyCode {
		case vkReturn:
			fmt.Print("\r\n")
			return string(buf), true

		case vkBack:
			for i := 0; i < rc && pos > 0; i++ {
				buf = append(buf[:pos-1], buf[pos:]...)
				pos--
			}
		case vkDelete:
			for i := 0; i < rc && pos < len(buf); i++ {
				buf = append(buf[:pos], buf[pos+1:]...)
			}
		case vkLeft:
			pos -= rc
			if pos < 0 {
				pos = 0
			}
		case vkRight:
			pos += rc
			if pos > len(buf) {
				pos = len(buf)
			}
		case vkHome:
			pos = 0
		case vkEnd:
			pos = len(buf)

		case vkUp:
			if len(lineHistory) > 0 && histIdx > 0 {
				if histIdx == len(lineHistory) {
					draft = string(buf)
				}
				histIdx--
				buf = []rune(lineHistory[histIdx])
				pos = len(buf)
			}
		case vkDown:
			if histIdx < len(lineHistory) {
				histIdx++
				if histIdx == len(lineHistory) {
					buf = []rune(draft)
				} else {
					buf = []rune(lineHistory[histIdx])
				}
				pos = len(buf)
			}

		case vkEscape:
			buf = buf[:0]
			pos = 0
			histIdx = len(lineHistory)
			draft = ""

		default:
			ch := rune(k.UnicodeChar)
			switch {
			case ch == 3: // Ctrl+C：放弃当前行，不退出
				fmt.Print("^C\r\n")
				buf = buf[:0]
				pos = 0
				histIdx = len(lineHistory)
				draft = ""
			case ch == 4: // Ctrl+D：空行时退出
				if len(buf) == 0 {
					fmt.Print("\r\n")
					return "", false
				}
			case ch == 12: // Ctrl+L：清屏
				fmt.Print("\x1b[2J\x1b[H")
			case ch == 21: // Ctrl+U：清空当前行
				buf = buf[:0]
				pos = 0
			case ch >= 32 && ch != 127:
				for i := 0; i < rc; i++ {
					buf = append(buf, 0)
					copy(buf[pos+1:], buf[pos:])
					buf[pos] = ch
					pos++
				}
			}
		}
		redraw(prompt, buf, pos)
	}
}
