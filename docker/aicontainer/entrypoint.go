package main

// コンテナ起動・CLI の直接起動・起動プロファイルを、このファイルで扱う。
// claude / codex はビルドしたバイナリへのシンボリックリンク。
import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

var promptFile = "/etc/aicontainer/system-prompt.md"
var toolDirectory = "/usr/local/lib/aicontainer/bin"
var unquotedArgument = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

func fail(message string, code int) {
	fmt.Fprintln(os.Stderr, "aicontainer: "+message)
	os.Exit(code)
}

func initializeFirewall() {
	mode := os.Getenv("FIREWALL_MODE")
	if mode == "" {
		mode = "claude"
	}
	now := func() string { return time.Now().Format("15:04:05") }
	fmt.Printf("\033[0;34m\033[1m[%s] ▶ Initializing firewall (mode: %s)...\033[0m\n", now(), mode)
	command := exec.Command("sudo", "/usr/local/bin/init-firewall.sh", mode)
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := command.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "\033[0;31m[%s] ✗ Firewall initialization failed\033[0m\n", now())
		os.Exit(1)
	}
	fmt.Printf("\033[0;32m[%s] ✓ Firewall initialization complete\033[0m\n", now())
}

type launchProfile struct {
	Arguments   []string
	Environment map[string]string
}

func readProfile(filename, tool string) (launchProfile, error) {
	invalid := errors.New("起動プロファイルが無効か、読み込めません。")
	profile := launchProfile{Environment: make(map[string]string)}
	if tool != "claude" && tool != "codex" {
		return profile, invalid
	}
	file, err := os.Open(filename)
	if err != nil {
		return profile, invalid
	}
	defer file.Close()
	const sizeLimit = 1 << 20
	contents, err := io.ReadAll(io.LimitReader(file, sizeLimit+1))
	if err != nil || len(contents) > sizeLimit {
		return profile, invalid
	}
	// 型付き構造体へのデコードで許容される null や大小文字違いのキーも拒否する。
	var fields map[string]any
	if json.Unmarshal(contents, &fields) != nil || len(fields) != 2 {
		return profile, invalid
	}
	arguments, validArguments := fields["arguments"].([]any)
	environment, validEnvironment := fields["environment"].(map[string]any)
	if !validArguments || !validEnvironment || len(arguments) > 1000 || len(environment) > 1000 {
		return profile, invalid
	}
	for _, argument := range arguments {
		value, ok := argument.(string)
		if !ok || strings.ContainsRune(value, 0) {
			return profile, invalid
		}
		profile.Arguments = append(profile.Arguments, value)
	}
	namePattern := regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	for name, entry := range environment {
		value, ok := entry.(string)
		if !namePattern.MatchString(name) || !ok || strings.ContainsRune(value, 0) {
			return profile, invalid
		}
		profile.Environment[name] = value
	}
	return profile, nil
}

func readPrompt() string {
	info, err := os.Stat(promptFile)
	if err == nil && info.Mode().IsRegular() {
		if contents, err := os.ReadFile(promptFile); err == nil {
			return string(contents)
		}
	}
	fmt.Fprintf(os.Stderr, "aicontainer: 共通システムプロンプトを読み込めません: %s\n", promptFile)
	// 親ディレクトリの通過権限不足も確認できるようにする。
	command := exec.Command("ls", "-ld", "--", filepath.Dir(promptFile), promptFile)
	command.Stdout, command.Stderr = os.Stderr, os.Stderr
	_ = command.Run()
	fmt.Fprintln(os.Stderr, "aicontainer: ホスト側で bash install.sh main を実行し、AIコンテナを起動し直してください。")
	fail(".aimount で上書きしている場合は、マウント元のファイルと親ディレクトリの権限も確認してください。", 1)
	return ""
}

func codexFeatures() []string {
	switch os.Getenv("AICONTAINER_CODEX_MODE") {
	case "restricted":
		// 許可リスト導入前と同じ制限。その他の機能は CLI・ユーザー設定に任せる。
		return []string{"-c", "features.apps=false", "-c", "features.worktrees=false"}
	case "", "minimal":
	default:
		fail("codex_mode は minimal または restricted を指定してください。", 1)
	}
	// ラッパー自身を呼ぶと再帰するため、実体の CLI から機能名を取得する。
	command := exec.Command(filepath.Join(toolDirectory, "codex"), "--no-daemon", "features", "list")
	command.Stdin, command.Stderr = os.Stdin, os.Stderr
	output, err := command.Output()
	if err != nil {
		fail("Codex の機能一覧を取得できないため、起動を中止します。", 1)
	}
	var args []string
	namePattern := regexp.MustCompile(`^[a-z][a-z0-9_.-]*$`)
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		// stage には "under development" のような空白があるため、最終列を読む。
		if len(fields) < 3 || !namePattern.MatchString(fields[0]) || (fields[len(fields)-1] != "true" && fields[len(fields)-1] != "false") {
			fail("Codex の機能一覧を解析できないため、起動を中止します。", 1)
		}
		if fields[1] == "removed" || fields[1] == "deprecated" {
			continue
		}
		option := "--disable"
		switch fields[0] {
		case "shell_tool", "unified_exec", "unified_exec_tty", "view_image", "hooks", "code_mode_host", "fast_mode", "sleep_tool":
			option = "--enable"
		}
		// 現在 false の機能も対象にし、プロファイル等による有効化を防ぐ。
		args = append(args, option, fields[0])
	}
	if len(args) == 0 {
		fail("Codex の機能一覧が空のため、起動を中止します。", 1)
	}
	return args
}

func quote(argument string) string {
	if unquotedArgument.MatchString(argument) {
		return argument
	}
	return "'" + strings.ReplaceAll(argument, "'", "'\\''") + "'"
}

func logLaunch(command []string, generatedCount int) {
	// 表示用のコピーを作り、stdout や引数自体を変更せずに記録する。
	displayed := make([]string, len(command))
	hideNext, hideRest := false, false
	for index, argument := range command {
		switch {
		case index < generatedCount:
			if strings.HasPrefix(argument, "developer_instructions=") {
				argument = "developer_instructions=<redacted>"
			}
		case hideNext || hideRest:
			argument = "<redacted>"
			hideNext = false
		default:
			switch argument {
			case "--":
				hideRest = true
			case "-c", "--config", "--enable", "--disable", "-m", "--model", "-s", "--sandbox", "-a", "--ask-for-approval", "-p", "--profile", "-C", "--cd", "-i", "--image", "--mcp-config":
				hideNext = true
			case "exec", "resume", "review", "features", "list", "--last", "--json", "--yolo", "--dangerously-bypass-approvals-and-sandbox", "--no-daemon", "--version", "--help", "-h", "--continue", "--print":
			default:
				argument = "<redacted>"
			}
		}
		displayed[index] = quote(argument)
	}
	fmt.Fprintln(os.Stderr, "aicontainer: exec: "+strings.Join(displayed, " "))
}

func execute(command []string) {
	if len(command) == 0 {
		return
	}
	executable, err := exec.LookPath(command[0])
	// Bash と同様に、PATH に明示されたカレントディレクトリも検索対象とする。
	if errors.Is(err, exec.ErrDot) {
		err = nil
	}
	if err == nil {
		// プロセスを置き換え、TTY・シグナル・終了コードを直接コマンドへ渡す。
		err = syscall.Exec(executable, command, os.Environ())
	}
	code := 126
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
		code = 127
	}
	// OS のエラー本文や引数・環境変数には秘密値が含まれ得るため出力しない。
	fail("コマンドを起動できません。", code)
}

func launchTool(tool string, args []string) {
	if tool != "claude" && tool != "codex" {
		fail("対応していない AI ツールです: "+tool, 2)
	}
	prompt := readPrompt()
	command := []string{filepath.Join(toolDirectory, tool)}
	if tool == "claude" {
		command = append(command, "--append-system-prompt-file", promptFile)
	} else {
		// JSON 文字列は TOML の基本文字列としても有効。本文を 1 引数で渡す。
		instructions, _ := json.Marshal(prompt)
		command = append(command, "-c", "developer_instructions="+string(instructions), "-c", `web_search="disabled"`)
		command = append(command, codexFeatures()...)
		command = append(command, "--no-daemon")
	}
	generatedCount := len(command)
	command = append(command, args...)
	logLaunch(command, generatedCount)
	execute(command)
}

func main() {
	invokedAs, args := filepath.Base(os.Args[0]), os.Args[1:]
	switch {
	case invokedAs == "claude" || invokedAs == "codex":
		launchTool(invokedAs, args)
	case len(args) > 0 && args[0] == "--launch-profile":
		if len(args) < 3 {
			fail("起動プロファイルが無効か、読み込めません。", 1)
		}
		profile, err := readProfile(args[1], args[2])
		if err != nil {
			fail(err.Error(), 1)
		}
		for name, value := range profile.Environment {
			if os.Setenv(name, value) != nil {
				fail("起動プロファイルが無効か、読み込めません。", 1)
			}
		}
		launchTool(args[2], append(args[3:], profile.Arguments...))
	default:
		initializeFirewall()
		execute(args)
	}
}
