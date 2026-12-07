package main

import (
	"testing"
	"unsafe"
)

// TestWin32RecordLayout 固定 INPUT_RECORD / KEY_EVENT_RECORD 的内存布局。
// 这两个结构体是手写的（没有 cgo），一旦字段顺序或对齐出错，
// consoleReadLine 读到的虚拟键码就是垃圾值，行编辑会整体失灵，
// 而且在没有真实控制台的 CI 里很难发现。所以用测试把偏移钉死。
func TestWin32RecordLayout(t *testing.T) {
	if got := unsafe.Offsetof(inputRecord{}.Event); got != 4 {
		t.Errorf("inputRecord.Event 偏移 = %d，应为 4", got)
	}
	// sizeof(INPUT_RECORD) == 20，末尾的 uint32 只是为了让 Event 对齐到 4
	if got := unsafe.Offsetof(inputRecord{}.Event) + 16; got != 20 {
		t.Errorf("内核写入的 INPUT_RECORD 大小 = %d，应为 20", got)
	}
	if unsafe.Sizeof(inputRecord{}) < 20 {
		t.Errorf("inputRecord 太小，装不下 20 字节的 INPUT_RECORD")
	}

	if got := unsafe.Sizeof(keyRecord{}); got != 16 {
		t.Errorf("keyRecord 大小 = %d，应为 16", got)
	}
	checks := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"KeyDown", unsafe.Offsetof(keyRecord{}.KeyDown), 0},
		{"RepeatCount", unsafe.Offsetof(keyRecord{}.RepeatCount), 4},
		{"VirtualKeyCode", unsafe.Offsetof(keyRecord{}.VirtualKeyCode), 6},
		{"VirtualScanCode", unsafe.Offsetof(keyRecord{}.VirtualScanCode), 8},
		{"UnicodeChar", unsafe.Offsetof(keyRecord{}.UnicodeChar), 10},
		{"ControlKeyState", unsafe.Offsetof(keyRecord{}.ControlKeyState), 12},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("keyRecord.%s 偏移 = %d，应为 %d", c.name, c.got, c.want)
		}
	}
}

func TestStripEsc(t *testing.T) {
	cases := map[string]string{
		"\x1b[A":            "",
		"ls\x1b[A":          "ls",
		"\x1b[1;5Cgo test":  "go test",
		"普通文本":             "普通文本",
	}
	for in, want := range cases {
		if got := stripEsc(in); got != want {
			t.Errorf("stripEsc(%q) = %q，应为 %q", in, got, want)
		}
	}
}

func TestRuneWidth(t *testing.T) {
	if runeWidth('a') != 1 || runeWidth('你') != 2 {
		t.Errorf("runeWidth 偏差：a=%d 你=%d", runeWidth('a'), runeWidth('你'))
	}
}

func TestTrimHistory(t *testing.T) {
	msgs := []message{{Role: "system", Content: "sys"}}
	const turn = 4
	for i := 0; i < 50; i++ {
		msgs = append(msgs,
			message{Role: "user", Content: "任务描述任务描述任务描述任务描述"},
			message{Role: "assistant", Content: "好的"},
			message{Role: "assistant", ToolCalls: []toolCall{{Function: fnCall{Name: "run", Arguments: `{"cmd":"x"}`}}}},
			message{Role: "tool", Content: "输出输出输出"},
		)
	}
	trimHistory(&msgs, 300)
	if msgs[0].Role != "system" {
		t.Fatalf("system 消息被丢了")
	}
	if msgs[1].Role != "user" {
		t.Fatalf("裁剪后第一条不是 user，会留下孤立的 assistant/tool 消息")
	}
	if estimateTokens(msgs) > 300 {
		t.Errorf("裁剪后仍超预算：%d", estimateTokens(msgs))
	}
	if len(msgs) >= 1+50*turn {
		t.Errorf("没有真正丢弃任何轮次")
	}
}
