package main

// コンテナ起動・ファイアウォール・CLI の直接起動・起動プロファイルを、このファイルで扱う。
// claude / codex はビルドしたバイナリへのシンボリックリンク。
import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var promptFile = "/etc/aicontainer/system-prompt.md"
var toolDirectory = "/usr/local/lib/aicontainer/bin"
var firewallDNSFile = "/etc/aicontainer/dns"
var firewallIPsFile = "/etc/aicontainer/ips"
var firewallHostsFile = "/etc/hosts"
var hiddenPathsFile = "/etc/aicontainer/hidden-paths"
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
	started := time.Now()
	fmt.Printf("\033[0;34m\033[1m[%s] ▶ ファイアウォールを初期化します（モード: %s）\033[0m\n", now(), mode)
	// sudoers はこの固定パスの --init-firewall claude / codex だけを許可する。
	command := exec.Command("sudo", "/usr/local/lib/aicontainer/entrypoint", "--init-firewall", mode)
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := command.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "\033[0;31m[%s] ✗ ファイアウォールを初期化できませんでした。AIコンテナの起動を中止します\033[0m\n", now())
		os.Exit(1)
	}
	fmt.Printf("\033[0;32m[%s] ✓ ファイアウォールを初期化しました (%.3fs)\033[0m\n", now(), time.Since(started).Seconds())
}

// ファイアウォールの進行状況は、開始行の下に時刻の幅だけ字下げした枠線で表示する。
// 表示する値は検証済みのドメイン名・IPv4アドレスだけにする。
const firewallIndent = "           "

func firewallTree(branch, format string, args ...any) {
	fmt.Printf("%s\033[0;36m%s\033[0m %s\n", firewallIndent, branch, fmt.Sprintf(format, args...))
}

func firewallItem(format string, args ...any) { firewallTree("├─", format, args...) }

func firewallSubItem(format string, args ...any) { firewallTree("│   ", format, args...) }

func firewallLast(format string, args ...any) { firewallTree("└─", format, args...) }

func firewallCheck(format string, args ...any) {
	firewallSubItem("\033[0;32m✓\033[0m "+format, args...)
}

func readFirewallList(filename string) ([]string, error) {
	contents, err := os.ReadFile(filename)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(contents) == 0 {
		return nil, nil
	}
	return strings.Split(strings.TrimSuffix(string(contents), "\n"), "\n"), nil
}

func validIPv4Range(value string) bool {
	if strings.Contains(value, "/") {
		prefix, err := netip.ParsePrefix(value)
		// プレフィックス長の先頭ゼロも拒否し、ホスト側と同じ形式に限定する。
		return err == nil && prefix.Addr().Is4() && strings.HasSuffix(value, "/"+strconv.Itoa(prefix.Bits()))
	}
	address, err := netip.ParseAddr(value)
	return err == nil && address.Is4()
}

func firewallConfiguration(mode string) ([]string, []string, error) {
	var domains []string
	switch mode {
	case "claude":
		domains = []string{"api.anthropic.com", "platform.claude.com"}
	case "codex":
		domains = []string{"api.openai.com", "chatgpt.com", "auth0.openai.com", "auth.openai.com"}
	default:
		return nil, nil, fmt.Errorf("Unknown mode '%s'. Use 'claude' or 'codex'", mode)
	}
	// 許可先はホストがマウントした読み取り専用ファイルだけから追加する。
	// sudo で再実行しても、引数や環境変数から許可先を増やせない。
	names, err := readFirewallList(firewallDNSFile)
	if err != nil {
		return nil, nil, err
	}
	seen := make(map[string]bool)
	for _, domain := range domains {
		seen[domain] = true
	}
	namePattern := regexp.MustCompile(`^[a-z0-9_][a-z0-9_.-]*$`)
	for _, name := range names {
		name = strings.ToLower(name)
		if len(name) > 253 || !namePattern.MatchString(name) {
			return nil, nil, fmt.Errorf("Invalid DNS name: %q", name)
		}
		if !seen[name] {
			domains = append(domains, name)
			seen[name] = true
		}
	}
	ranges, err := readFirewallList(firewallIPsFile)
	if err != nil {
		return nil, nil, err
	}
	for _, value := range ranges {
		if !validIPv4Range(value) {
			return nil, nil, fmt.Errorf("allow-ip にはIPv4アドレスまたはCIDR（プレフィックス長0〜32）を指定してください: %s", value)
		}
	}
	return domains, ranges, nil
}

func resolveFirewallDomain(domain string) ([]string, error) {
	// 静的リンクした Go のリゾルバーではなく、/etc/hosts も参照する NSS を使う。
	command := exec.Command("getent", "ahostsv4", domain)
	command.Stderr = os.Stderr
	output, err := command.Output()
	if err != nil {
		return nil, fmt.Errorf("Failed to resolve %s: %w", domain, err)
	}
	seen := make(map[string]bool)
	var addresses []string
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		address, err := netip.ParseAddr(fields[0])
		if err != nil || !address.Is4() {
			return nil, fmt.Errorf("Invalid IP from name resolution for %s: %q", domain, fields[0])
		}
		if !seen[fields[0]] {
			addresses = append(addresses, fields[0])
			seen[fields[0]] = true
		}
	}
	if len(addresses) == 0 {
		return nil, fmt.Errorf("Failed to resolve %s", domain)
	}
	sort.Strings(addresses)
	return addresses, nil
}

func saveFirewallHosts(domains []string, addresses map[string][]string) error {
	const begin, end = "# BEGIN ai-container firewall", "# END ai-container firewall"
	contents, err := os.ReadFile(firewallHostsFile)
	if err != nil {
		return err
	}
	var hosts strings.Builder
	managed := false
	for _, line := range strings.SplitAfter(string(contents), "\n") {
		if line == "" {
			continue
		}
		line = strings.TrimSuffix(line, "\n")
		switch line {
		case begin:
			managed = true
		case end:
			managed = false
		default:
			if !managed {
				fmt.Fprintln(&hosts, line)
			}
		}
	}
	fmt.Fprintln(&hosts, begin)
	for _, domain := range domains {
		for _, address := range addresses[domain] {
			fmt.Fprintf(&hosts, "%s\t%s\n", address, domain)
		}
	}
	fmt.Fprintln(&hosts, end)
	// /etc/hosts は Docker のバインドマウントなので、rename せず同じ inode に書き込む。
	file, err := os.OpenFile(firewallHostsFile, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	_, err = file.WriteString(hosts.String())
	closeErr := file.Close()
	if err != nil {
		return err
	}
	return closeErr
}

func firewallCommand(name string, args ...string) error {
	command := exec.Command(name, args...)
	command.Stdout, command.Stderr = os.Stdout, os.Stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("%s failed: %w", name, err)
	}
	return nil
}

func configureFirewall(domains, ranges []string, addresses map[string][]string) error {
	// ルールを消す前に既定値を DROP にし、再構築中も通信を制限する。
	for _, name := range []string{"iptables", "ip6tables"} {
		for _, args := range [][]string{
			{"-P", "INPUT", "DROP"}, {"-P", "FORWARD", "DROP"}, {"-P", "OUTPUT", "DROP"},
			{"-F"}, {"-X"}, {"-t", "nat", "-F"}, {"-t", "nat", "-X"},
			{"-t", "mangle", "-F"}, {"-t", "mangle", "-X"},
		} {
			if err := firewallCommand(name, args...); err != nil {
				return err
			}
		}
	}
	// 初回はセットが存在しないため、削除の失敗を無視する。
	_ = exec.Command("ipset", "destroy", "allowed-domains").Run()
	for _, command := range [][]string{
		{"iptables", "-A", "INPUT", "-i", "lo", "-s", "127.0.0.1/32", "-j", "ACCEPT"},
		{"iptables", "-A", "OUTPUT", "-o", "lo", "-d", "127.0.0.1/32", "-j", "ACCEPT"},
		{"ip6tables", "-A", "INPUT", "-i", "lo", "-s", "::1/128", "-j", "ACCEPT"},
		{"ip6tables", "-A", "OUTPUT", "-o", "lo", "-d", "::1/128", "-j", "ACCEPT"},
	} {
		if err := firewallCommand(command[0], command[1:]...); err != nil {
			return err
		}
	}
	// 許可済み IP の DNS でも別サーバーへ中継できるため、IP 許可より先に拒否する。
	for _, name := range []string{"iptables", "ip6tables"} {
		for _, protocol := range []string{"udp", "tcp"} {
			if err := firewallCommand(name, "-A", "OUTPUT", "-p", protocol, "--dport", "53", "-j", "REJECT"); err != nil {
				return err
			}
		}
	}
	// 広い CIDR でも Docker 内蔵 DNS やコンテナ自身の IP を許可しない。
	for _, command := range [][]string{
		{"iptables", "-A", "INPUT", "-i", "lo", "-j", "DROP"},
		{"iptables", "-A", "OUTPUT", "-o", "lo", "-j", "REJECT", "--reject-with", "icmp-admin-prohibited"},
		{"ipset", "create", "allowed-domains", "hash:net"},
	} {
		if err := firewallCommand(command[0], command[1:]...); err != nil {
			return err
		}
	}
	for _, domain := range domains {
		for _, address := range addresses[domain] {
			if err := firewallCommand("ipset", "add", "allowed-domains", address, "-exist"); err != nil {
				return err
			}
		}
	}
	for _, value := range ranges {
		entries := []string{value}
		if strings.HasSuffix(value, "/0") {
			// hash:net は /0 を格納できないため、IPv4 全体を 2 つの /1 に分ける。
			entries = []string{"0.0.0.0/1", "128.0.0.0/1"}
		}
		for _, entry := range entries {
			if err := firewallCommand("ipset", "add", "allowed-domains", entry, "-exist"); err != nil {
				return err
			}
		}
	}
	// 応答も許可先の IP に限定し、既存接続による迂回を防ぐ。
	for _, command := range [][]string{
		{"iptables", "-A", "INPUT", "-m", "set", "--match-set", "allowed-domains", "src", "-m", "state", "--state", "ESTABLISHED", "-j", "ACCEPT"},
		{"iptables", "-A", "OUTPUT", "-m", "set", "--match-set", "allowed-domains", "dst", "-j", "ACCEPT"},
		{"iptables", "-A", "OUTPUT", "-j", "REJECT", "--reject-with", "icmp-admin-prohibited"},
		{"ip6tables", "-A", "OUTPUT", "-j", "REJECT", "--reject-with", "icmp6-adm-prohibited"},
	} {
		if err := firewallCommand(command[0], command[1:]...); err != nil {
			return err
		}
	}
	return nil
}

func runFirewall(mode string) error {
	// 参考: https://github.com/anthropics/claude-code/blob/main/.devcontainer/init-firewall.sh
	domains, ranges, err := firewallConfiguration(mode)
	if err != nil {
		return err
	}
	firewallItem("許可ドメイン: %s", strings.Join(domains, ", "))
	if len(ranges) == 0 {
		firewallItem("許可IP: なし")
	} else {
		firewallItem("許可IP: %s", strings.Join(ranges, ", "))
	}
	const blockedDomain = "example.com"
	allowed := make(map[string]bool)
	for _, domain := range domains {
		allowed[domain] = true
	}
	candidates := append(append([]string{}, domains...), blockedDomain)
	width := 0
	for _, domain := range candidates {
		width = max(width, len(domain))
	}
	addresses := make(map[string][]string)
	var resolvedDomains []string
	firewallItem("名前解決")
	// 拒否確認用の名前も先に解決し、DNS の失敗を通信制限の成功と誤判定しない。
	for _, domain := range candidates {
		if _, exists := addresses[domain]; exists {
			continue
		}
		ips, err := resolveFirewallDomain(domain)
		if err != nil {
			return err
		}
		addresses[domain] = ips
		resolvedDomains = append(resolvedDomains, domain)
		note := ""
		if !allowed[domain] {
			note = "（遮断の確認用）"
		}
		firewallSubItem("%-*s  %s%s", width, domain, strings.Join(ips, ", "), note)
	}
	if err := saveFirewallHosts(resolvedDomains, addresses); err != nil {
		return err
	}
	firewallItem("/etc/hosts に保存しました")
	if err := configureFirewall(domains, ranges, addresses); err != nil {
		return err
	}
	allowedAddresses := make(map[string]bool)
	for _, domain := range domains {
		for _, address := range addresses[domain] {
			allowedAddresses[address] = true
		}
	}
	firewallItem("通信ルールを設定しました（許可するIP %d 件、IP範囲 %d 件）", len(allowedAddresses), len(ranges))
	firewallItem("通信の確認")
	blockedIP := ""
	for _, address := range addresses[blockedDomain] {
		if exec.Command("ipset", "test", "allowed-domains", address).Run() != nil {
			blockedIP = address
			break
		}
	}
	if blockedIP == "" {
		firewallSubItem("\033[1;33m⚠\033[0m %s のIPがすべて許可されているため、遮断の確認を省略しました", blockedDomain)
	} else if exec.Command("curl", "--noproxy", "*", "--connect-timeout", "5", "--resolve", blockedDomain+":443:"+blockedIP, "https://"+blockedDomain).Run() == nil {
		return fmt.Errorf("Firewall verification failed - was able to reach https://%s", blockedDomain)
	} else {
		firewallCheck("https://%s には接続できません（想定どおり）", blockedDomain)
	}
	verifyDomain := domains[0]
	if err := exec.Command("curl", "--noproxy", "*", "--connect-timeout", "5", "https://"+verifyDomain).Run(); err != nil {
		return fmt.Errorf("Firewall verification failed - unable to reach https://%s: %w", verifyDomain, err)
	}
	firewallCheck("https://%s に接続できます", verifyDomain)
	firewallLast("完了")
	return nil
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
	fmt.Fprintln(os.Stderr, "aicontainer: ホスト側で make main を実行し、AIコンテナを起動し直してください。")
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
	case len(args) > 0 && args[0] == "--init-firewall":
		// sudoers の対象にする処理はファイアウォール設定だけに限定する。
		if len(args) != 2 {
			fail("Usage: entrypoint --init-firewall <claude|codex>", 1)
		}
		if err := runFirewall(args[1]); err != nil {
			firewallLast("\033[0;31m中断しました\033[0m")
			fail(err.Error(), 1)
		}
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
		repositories := hideFromGit(readHiddenPaths())
		if len(repositories) == 0 {
			execute(args)
			return
		}
		code := runChild(args)
		restoreGit(repositories)
		os.Exit(code)
	}
}

// .aiignore で隠したパスは、コンテナ内ではファイルが /dev/null、ディレクトリが空に見えるため、
// Git には変更や削除に見える。AI が git add -A などで誤ってコミットしないよう、
// 起動時に追跡中のファイルへ skip-worktree を立て、AI の終了後に立てたものだけを解除する。
// index はホストと共有するため、立てたパスを Git ディレクトリに記録し、異常終了で残ったものも次回の終了時に解除する。
// ホストで git を実行すると AI が書き換えられる .git/config でホストのコードが実行されうるため、コンテナ内で扱う。

// skipWorktreeRecord は、Git ディレクトリ内で立てた skip-worktree のパスを記録するファイル名。
const skipWorktreeRecord = "aicontainer-skip-worktree"

// gitRepository は、skip-worktree を立てたリポジトリ。
type gitRepository struct {
	top    string
	gitDir string
	// paths は今回立てたパス。記録ファイルは AI が書き換えられるため、解除の対象には手元の一覧も加える。
	paths []string
}

func gitLog(color, mark, format string, args ...any) {
	fmt.Printf("%s[%s] %s %s\033[0m\n", color, time.Now().Format("15:04:05"), mark, fmt.Sprintf(format, args...))
}

// runGit は、端末に触れずに git を実行して標準出力を返す。
// 前回の AI が .git/config や .git/hooks に仕込んだ外部コマンド（fsmonitor・フック）は動かさず、止まっても起動を妨げないよう時間を区切る。
func runGit(directory string, input []byte, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "git", append([]string{"--literal-pathspecs", "-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
	command.Dir = directory
	if input != nil {
		command.Stdin = strings.NewReader(string(input))
	}
	command.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	return command.Output()
}

// readHiddenPaths は、ランチャーが渡した隠したパス（コンテナ内の絶対パス）の一覧を読む。
func readHiddenPaths() []string {
	contents, err := os.ReadFile(hiddenPathsFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var paths []string
	if err != nil || json.Unmarshal(contents, &paths) != nil {
		gitLog("\033[0;33m", "!", "隠したパスの一覧を読めないため、Git の変更から除外しません")
		return nil
	}
	return paths
}

// locateRepository は、ディレクトリが属するリポジトリの作業ツリーと Git ディレクトリを返す。
func locateRepository(directory string) (gitRepository, bool) {
	output, err := runGit(directory, nil, "rev-parse", "--show-toplevel", "--absolute-git-dir")
	if err != nil {
		return gitRepository{}, false
	}
	lines := strings.Split(strings.TrimSuffix(string(output), "\n"), "\n")
	if len(lines) != 2 || lines[0] == "" || lines[1] == "" {
		return gitRepository{}, false
	}
	return gitRepository{top: lines[0], gitDir: lines[1]}, true
}

// listIndex は、ls-files -t の結果を、作業ツリーからのパスとタグの対応で返す。
func listIndex(directory string, pathspecs ...string) (map[string]string, error) {
	args := []string{"ls-files", "-z", "-t", "--full-name"}
	if len(pathspecs) > 0 {
		args = append(append(args, "--"), pathspecs...)
	}
	output, err := runGit(directory, nil, args...)
	if err != nil {
		return nil, err
	}
	entries := map[string]string{}
	for _, entry := range strings.Split(string(output), "\x00") {
		if tag, path, found := strings.Cut(entry, " "); found && path != "" {
			entries[path] = tag
		}
	}
	return entries, nil
}

func readRecord(repository gitRepository) []string {
	contents, err := os.ReadFile(filepath.Join(repository.gitDir, skipWorktreeRecord))
	if err != nil {
		return nil
	}
	var paths []string
	for _, path := range strings.Split(string(contents), "\x00") {
		if path != "" {
			paths = append(paths, path)
		}
	}
	return paths
}

func updateSkipWorktree(repository gitRepository, flag string, paths []string) error {
	if len(paths) == 0 {
		return nil
	}
	_, err := runGit(repository.top, []byte(strings.Join(paths, "\x00")+"\x00"), "update-index", "-z", flag, "--stdin")
	return err
}

// hideFromGit は、隠したパス配下の追跡ファイルに skip-worktree を立て、後で解除するリポジトリを返す。
// 失敗しても AI の起動は止めない。
func hideFromGit(hiddenPaths []string) []gitRepository {
	if len(hiddenPaths) == 0 {
		return nil
	}
	if _, err := exec.LookPath("git"); err != nil {
		return nil
	}
	started := time.Now()
	type pending struct {
		repository gitRepository
		paths      map[string]bool
	}
	repositories := map[string]*pending{}
	var order []string
	addRepository := func(repository gitRepository) *pending {
		entry, found := repositories[repository.gitDir]
		if !found {
			entry = &pending{repository: repository, paths: map[string]bool{}}
			repositories[repository.gitDir] = entry
			order = append(order, repository.gitDir)
		}
		return entry
	}
	// 前回の異常終了で残った記録も、作業ディレクトリのリポジトリなら解除の対象にする。
	if directory, err := os.Getwd(); err == nil {
		if repository, ok := locateRepository(directory); ok {
			addRepository(repository)
		}
	}
	for _, hidden := range hiddenPaths {
		parent := filepath.Dir(hidden)
		repository, ok := locateRepository(parent)
		if !ok {
			continue
		}
		entries, err := listIndex(parent, filepath.Base(hidden))
		if err != nil {
			continue
		}
		entry := addRepository(repository)
		for path, tag := range entries {
			// 利用者が立てた skip-worktree や、競合中のエントリーには触れない。
			if tag == "H" {
				entry.paths[path] = true
			}
		}
	}

	var result []gitRepository
	count := 0
	for _, gitDir := range order {
		entry := repositories[gitDir]
		previous := readRecord(entry.repository)
		if len(entry.paths) == 0 && len(previous) == 0 {
			continue
		}
		paths := make([]string, 0, len(entry.paths))
		for path := range entry.paths {
			paths = append(paths, path)
		}
		sort.Strings(paths)
		// 立てる前に記録し、途中で終了しても次回の終了時に解除できるようにする。
		record := append(append([]string(nil), previous...), paths...)
		if err := os.WriteFile(filepath.Join(gitDir, skipWorktreeRecord), []byte(strings.Join(record, "\x00")+"\x00"), 0o644); err != nil {
			gitLog("\033[0;33m", "!", "Git ディレクトリに記録できないため、隠したパスを Git の変更から除外しません: %s", entry.repository.top)
			continue
		}
		if err := updateSkipWorktree(entry.repository, "--skip-worktree", paths); err != nil {
			gitLog("\033[0;33m", "!", "隠したパスを Git の変更から除外できませんでした（index が使用中の可能性があります）: %s", entry.repository.top)
		} else {
			count += len(paths)
		}
		repository := entry.repository
		repository.paths = paths
		result = append(result, repository)
	}
	if count > 0 {
		gitLog("\033[0;32m", "✓", "隠したパスを Git の変更から除外しました: %d 件 (%.3fs)", count, time.Since(started).Seconds())
	}
	return result
}

// restoreGit は、記録した skip-worktree を解除し、ホストの Git で変更を確認できる状態に戻す。
func restoreGit(repositories []gitRepository) {
	for _, repository := range repositories {
		record := append(append([]string(nil), repository.paths...), readRecord(repository)...)
		entries, err := listIndex(repository.top)
		if err != nil {
			fmt.Fprintf(os.Stderr, "aicontainer: Git の skip-worktree を解除できませんでした。次回の終了時にも解除を試みます: %s\n", repository.top)
			continue
		}
		var paths []string
		seen := map[string]bool{}
		for _, path := range record {
			if entries[path] == "S" && !seen[path] {
				seen[path] = true
				paths = append(paths, path)
			}
		}
		if err := updateSkipWorktree(repository, "--no-skip-worktree", paths); err != nil {
			fmt.Fprintf(os.Stderr, "aicontainer: Git の skip-worktree を解除できませんでした。次回の終了時にも解除を試みます: %s\n", repository.top)
			continue
		}
		_ = os.Remove(filepath.Join(repository.gitDir, skipWorktreeRecord))
	}
}

// runChild は、終了後に後始末できるよう、コマンドを子プロセスとして実行して終了コードを返す。
func runChild(command []string) int {
	executable, err := exec.LookPath(command[0])
	if errors.Is(err, exec.ErrDot) {
		err = nil
	}
	if err != nil {
		code := 126
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			code = 127
		}
		fmt.Fprintln(os.Stderr, "aicontainer: コマンドを起動できません。")
		return code
	}
	// 端末からの Ctrl+C などは子プロセスにも届くため、自分では終了せず受け流す。
	// 二重に届くと AI ツールの終了操作になりうるため転送しない。転送するのは docker stop などの終了要求だけ。
	signals := make(chan os.Signal, 8)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTSTP, syscall.SIGTERM, syscall.SIGHUP)
	child := exec.Command(executable)
	child.Args = command
	child.Stdin, child.Stdout, child.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := child.Start(); err != nil {
		fmt.Fprintln(os.Stderr, "aicontainer: コマンドを起動できません。")
		return 126
	}
	go func() {
		for received := range signals {
			if received == syscall.SIGTERM || received == syscall.SIGHUP {
				_ = child.Process.Signal(received)
			}
		}
	}()
	status := waitChild(child.Process.Pid)
	// 子の bash がジョブ制御で端末の前面を取っていたため、後始末の出力で止まらないようにする。
	signal.Ignore(syscall.SIGTTOU, syscall.SIGTTIN)
	signal.Stop(signals)
	if status.Signaled() {
		return 128 + int(status.Signal())
	}
	return status.ExitStatus()
}

// waitChild は、子プロセスの終了を待つ。PID 1 では、親を失って引き取られたプロセスも回収する。
func waitChild(pid int) syscall.WaitStatus {
	for {
		var status syscall.WaitStatus
		waited, err := syscall.Wait4(-1, &status, 0, nil)
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			// 子の終了を確かめられなかったため、成功扱いにしない。
			return syscall.WaitStatus(1 << 8)
		}
		if waited == pid && (status.Exited() || status.Signaled()) {
			return status
		}
	}
}
