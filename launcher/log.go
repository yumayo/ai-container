package main

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const (
	colorRed     = "\033[0;31m"
	colorGreen   = "\033[0;32m"
	colorYellow  = "\033[1;33m"
	colorBlue    = "\033[0;34m"
	colorMagenta = "\033[0;35m"
	colorCyan    = "\033[0;36m"
	colorBold    = "\033[1m"
	colorReset   = "\033[0m"
)

// 項目の字下げは、行頭の時刻 "[HH:MM:SS] " の幅にそろえる。
const detailIndent = "           "

// ログは標準エラーに出し、dump の標準出力をスクリプトだけにする。
// 設定値を含むログがスクリプトに混ざると、実行時にコマンドとして解釈されるため。
var logOutput = os.Stderr

// 直前のステップに属する項目は、最後の項目だけを └─ で閉じるため1行ずつ遅らせて出力する。
var pendingDetail string
var hasPendingDetail bool

// sanitize は、ロケールに依存せずバイト単位で C0/DEL と UTF-8 の C1（U+0080〜U+009F）を ? に置き換える。
// 設定値やパスに含まれる制御文字で、端末のタイトルや表示を書き換えさせない。
func sanitize(message string) string {
	var builder strings.Builder
	builder.Grow(len(message))
	for index := 0; index < len(message); index++ {
		value := message[index]
		switch {
		case value < 0x20 || value == 0x7f:
			builder.WriteByte('?')
		case value == 0xc2 && index+1 < len(message) && message[index+1] >= 0x80 && message[index+1] <= 0x9f:
			builder.WriteByte('?')
			index++
		default:
			builder.WriteByte(value)
		}
	}
	return builder.String()
}

func clock() string {
	return time.Now().Format("15:04:05")
}

func formatElapsed(started time.Time) string {
	milliseconds := time.Since(started).Milliseconds()
	return fmt.Sprintf("%d.%03ds", milliseconds/1000, milliseconds%1000)
}

func logLine(color, symbol, message string) {
	flushDetails()
	fmt.Fprintf(logOutput, "%s[%s] %s %s%s\n", color, clock(), symbol, sanitize(message), colorReset)
}

func logStep(format string, args ...any) {
	logLine(colorBlue+colorBold, "▶", fmt.Sprintf(format, args...))
}

func logSuccess(format string, args ...any) {
	logLine(colorGreen, "✓", fmt.Sprintf(format, args...))
}

func logInfo(format string, args ...any) {
	logLine(colorMagenta, "ℹ", fmt.Sprintf(format, args...))
}

func logWarning(format string, args ...any) {
	logLine(colorYellow, "⚠", fmt.Sprintf(format, args...))
}

func logError(format string, args ...any) {
	logLine(colorRed, "✗", fmt.Sprintf(format, args...))
}

func printDetail(branch string) {
	if !hasPendingDetail {
		return
	}
	fmt.Fprintf(logOutput, "%s%s%s%s %s\n", detailIndent, colorCyan, branch, colorReset, pendingDetail)
	pendingDetail = ""
	hasPendingDetail = false
}

func logDetail(format string, args ...any) {
	message := sanitize(fmt.Sprintf(format, args...))
	printDetail("├─")
	pendingDetail = message
	hasPendingDetail = true
}

// flushDetails は保留中の最後の項目を └─ で出力し、項目の一覧を閉じる。
func flushDetails() {
	printDetail("└─")
}

// isTerminal は、ファイル記述子が端末かを ioctl(TCGETS) で確かめる。
func isTerminal(file *os.File) bool {
	var termios syscall.Termios
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, file.Fd(), uintptr(syscall.TCGETS), uintptr(unsafe.Pointer(&termios)))
	return errno == 0
}
