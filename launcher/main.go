// aicontainer は、AI コーディングツールを Docker コンテナで起動するホスト側のコマンド。
// .aicontainer / .aimount / .aiignore / .env を読み込んでマウントと通信許可を準備し、AI コンテナを起動する。
// ~/.bash_ai_container の aicontainer 関数から呼び出す。
package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

const (
	claudeCommand = "claude --dangerously-skip-permissions --disallowedTools WebSearch,WebFetch"
	codexCommand  = "codex --yolo -c web_search=disabled"
)

// bashCommand は、.env を読み込む前に解決した bash の実行ファイル。
var bashCommand = "bash"

func main() {
	if path, err := exec.LookPath("docker"); err == nil {
		dockerCommand = path
	}
	if path, err := exec.LookPath("bash"); err == nil {
		bashCommand = path
	}
	if len(os.Args) > 1 && os.Args[1] == "__run-plan" {
		os.Exit(runDumpedPlan())
	}
	os.Exit(launch(os.Args[1:]))
}

// runDumpedPlan は、dump で出力したスクリプトから渡された計画を実行する。
func runDumpedPlan() int {
	file := os.NewFile(planFileDescriptor, "plan")
	if file == nil {
		logError("dump の出力から起動内容を読み込めません。aicontainer dump で出力し直してください。")
		return 1
	}
	plan, err := readPlan(file)
	file.Close()
	if err != nil || plan.Version != planVersion {
		logError("dump の出力から起動内容を読み込めません。現在の aicontainer で dump を出力し直してください。")
		return 1
	}
	for _, assignment := range plan.Environ {
		name, value, _ := strings.Cut(assignment, "=")
		if err := os.Setenv(name, value); err != nil {
			logError(".env の環境変数を設定できないため、起動を中止します: %s", name)
			return 1
		}
	}
	return executePlan(plan)
}

// expandMountLine は、.aimount の1行で文書化された環境変数展開だけを行う。
// パスの空白・引用符は維持し、コマンド置換を無効化した二重引用内で Bash に展開させる。
// 展開後の値を再びシェルとして解釈しない。
func expandMountLine(line string) (string, error) {
	escaped := strings.ReplaceAll(line, `\`, `\\`)
	escaped = strings.ReplaceAll(escaped, `"`, `\"`)
	escaped = strings.ReplaceAll(escaped, "`", "\\`")
	escaped = strings.ReplaceAll(escaped, "$(", `\$(`)
	command := exec.Command(bashCommand, "-c", `printf '%s\n' "`+escaped+`"`)
	// 展開エラーの文面には他の環境変数の値が含まれうるため表示しない。
	command.Stderr = nil
	output, err := command.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(output), "\n"), nil
}

// readMountFile は、ワークスペースの .aimount を読み込み、追加マウントの一覧を記載順で返す。
func readMountFile(workdir string) ([]*mountRequest, error) {
	filename := workdir + "/.aimount"
	if !isRegularFile(filename) {
		return nil, nil
	}
	contents, err := os.ReadFile(filename)
	if err != nil {
		logError(".aimount を読めないため、起動を中止します: %s", filename)
		return nil, errAborted
	}
	var requests []*mountRequest
	for _, line := range strings.Split(string(contents), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" || commentLine.MatchString(line) {
			continue
		}
		expanded, err := expandMountLine(line)
		if err != nil {
			logError("environment variable error: %s", line)
			return nil, errAborted
		}
		// 最初の : でパスを分割し、末尾の :ro / :rw だけをモードとして取り出す。
		source, destination, _ := strings.Cut(expanded, ":")
		// Bash 版の IFS=: read と同じく、残りが「値:」だけなら末尾の : を除く。
		if strings.Count(destination, ":") == 1 && strings.HasSuffix(destination, ":") {
			destination = strings.TrimSuffix(destination, ":")
		}
		mode := "rw"
		if strings.HasSuffix(destination, ":ro") || strings.HasSuffix(destination, ":rw") {
			mode = destination[len(destination)-2:]
			destination = destination[:len(destination)-3]
		}
		if source == "" || destination == "" {
			logError("invalid format (expected 'src:dst[:ro|rw]'): %s", line)
			return nil, errAborted
		}
		// 相対パスを絶対パスに変換し、シンボリックリンクを解決する。
		if !strings.HasPrefix(source, "/") {
			source = workdir + "/" + source
		}
		if _, err := os.Stat(source); err != nil {
			logError("mount source not found: %s", source)
			return nil, errAborted
		}
		realSource, err := realPath(source)
		if err != nil {
			logError("mount source not found: %s", source)
			return nil, errAborted
		}
		requests = append(requests, newMountRequest(realSource, destination, mode))
	}
	return requests, nil
}

// runHook は、.aicontainer の hook をホストのワークスペースで実行する。
func runHook(config *settings, name, workdir string) error {
	hook := config.values[name]
	if hook == "" {
		return nil
	}
	started := time.Now()
	logStep("フック %s を実行します: %s", name, hook)
	command := exec.Command(bashCommand, "-c", hook)
	command.Dir = workdir
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := command.Run(); err != nil {
		logError("フック %s が失敗したため、起動を中止します", name)
		return errAborted
	}
	logSuccess("フック %s が完了しました (%s)", name, formatElapsed(started))
	return nil
}

// createSessionDirectory は、認証情報・履歴の保存先を作る。
func createSessionDirectory(sessionDirectory, tool string) error {
	if err := os.MkdirAll(sessionDirectory, 0o755); err != nil {
		return err
	}
	if tool == "codex" {
		return nil
	}
	claudeJSON := sessionDirectory + "/.claude.json"
	if !isRegularFile(claudeJSON) {
		if err := os.WriteFile(claudeJSON, []byte("{}\n"), 0o644); err != nil {
			return err
		}
	}
	return os.MkdirAll(sessionDirectory+"/.claude", 0o755)
}

func noneIfEmpty(values []string) string {
	if len(values) == 0 {
		return "なし"
	}
	return strings.Join(values, " ")
}

func launch(args []string) int {
	workdir, err := os.Getwd()
	if err != nil {
		logError("作業ディレクトリを確認できないため、起動を中止します")
		return 1
	}

	// 公開起動 API の設定ファイルは内容を展開せず、読み取り専用で AI へ渡す。
	launchProfile := os.Getenv("AICONTAINER_LAUNCH_PROFILE")
	launchProfileRunner := os.Getenv("AICONTAINER_LAUNCH_PROFILE_RUNNER")
	first := ""
	if len(args) > 0 {
		first = args[0]
	}
	if launchProfile != "" {
		if (first != "claude" && first != "codex") || !isRegularFile(launchProfile) ||
			(launchProfileRunner != "" && !isRegularFile(launchProfileRunner)) {
			logError("起動プロファイルには既存ファイルと claude / codex の明示指定が必要です。")
			return 1
		}
	}

	config, err := parseSettings(workdir)
	if err != nil {
		return 1
	}
	image := config.values["image"]
	if image == "" {
		image = "yumayo-ai"
	}
	codexMode := config.values["codex_mode"]
	if codexMode == "" {
		codexMode = "minimal"
	}

	// ツールを決定する（明示引数 > .aicontainer > デフォルト）。
	// 既知のツール名で始まらない場合は、引数をコンテナ内コマンドとして扱う。
	tool, commandOverride, dump := "", "", false
	switch first {
	case "":
	case "claude", "codex", "ollama":
		tool = first
	case "dump":
		dump = true
		rest := args[1:]
		next := ""
		if len(rest) > 0 {
			next = rest[0]
		}
		switch next {
		case "":
		case "claude", "codex", "ollama":
			tool = next
		default:
			commandOverride = strings.Join(rest, " ")
		}
	default:
		commandOverride = strings.Join(args, " ")
	}
	if tool == "" && config.values["tool"] != "" {
		switch config.values["tool"] {
		case "claude", "codex":
			tool = config.values["tool"]
		case "claude-ollama":
			tool = "ollama"
		default:
			logError("unknown tool '%s' in .aicontainer (expected: claude, codex)", config.values["tool"])
			return 1
		}
	}
	if tool == "ollama" {
		logError("Ollama mode is no longer supported. Use claude or codex.")
		return 1
	}

	// 認証情報・履歴の保存先をツールごとに分ける。
	aiDirectory := ".claude.local"
	if tool == "codex" {
		aiDirectory = ".codex.local"
	}
	sessionRoot := workdir
	if configured := config.values["session"]; configured != "" {
		sessionPath := configured
		if !strings.HasPrefix(sessionPath, "/") {
			sessionPath = workdir + "/" + sessionPath
		}
		if err := os.MkdirAll(sessionPath, 0o755); err != nil {
			logError("セッションの保存先を作成できないため、起動を中止します: %s", sessionPath)
			return 1
		}
		if sessionRoot, err = realPath(sessionPath); err != nil {
			logError("セッションの保存先を確認できないため、起動を中止します: %s", sessionPath)
			return 1
		}
		sessionRoot = strings.TrimSuffix(sessionRoot, "/")
	}
	sessionDirectory := sessionRoot + "/" + aiDirectory
	if err := createSessionDirectory(sessionDirectory, tool); err != nil {
		logError("セッションの保存先を作成できないため、起動を中止します: %s", sessionDirectory)
		return 1
	}

	// .env を docker compose と同様に読み込む。値は子プロセスにだけ渡す。
	environ, err := loadDotenv(workdir)
	if err != nil {
		return 1
	}

	// .env の接続先・API 設定を反映し、プロキシやネットワークの作成前に検証する。
	if len(config.appendNetworks) > 0 && !dump {
		flushDetails()
		if checkNetworkSupport() != nil {
			return 1
		}
	}

	state := newMountState(workdir)
	additionalMounts, err := readMountFile(workdir)
	if err != nil {
		return 1
	}
	// 残り時間を全マウントの合計で示すため、適用の前にすべての .aiignore をまとめて探す。
	workspace := &mountRequest{source: workdir, destination: workdir, mode: "rw", directory: true}
	if scanMounts(append([]*mountRequest{workspace}, additionalMounts...)) != nil {
		return 1
	}
	logStep("ワークスペースを準備します: %s", workdir)
	if state.applyAiignore(workspace) != nil {
		return 1
	}
	for _, request := range additionalMounts {
		if state.prepareMount(request) != nil {
			return 1
		}
	}
	if state.prepareAllConfigMounts() != nil {
		return 1
	}

	// AI ツールごとの起動コマンドと環境変数。
	command := claudeCommand
	var env []string
	var options = []string{"--cap-add=NET_ADMIN", "--cap-add=NET_RAW"}
	if tool == "codex" {
		// Codex CLI は ChatGPT アカウントのサインインか OPENAI_API_KEY で認証する。
		command = codexCommand
		env = append(env, "FIREWALL_MODE=codex")
		if key := os.Getenv("OPENAI_API_KEY"); key != "" {
			env = append(env, "OPENAI_API_KEY="+key)
		}
	} else {
		env = append(env, "CLAUDE_CODE_MAX_OUTPUT_TOKENS=64000", "CLAUDE_CODE_EXPERIMENTAL_AGENT_TEAMS=1")
	}
	if commandOverride != "" {
		command = commandOverride
	}
	if launchProfile != "" {
		profileCommand := "/usr/local/lib/aicontainer/entrypoint"
		options = append(options, "--mount", quoteMount("type=bind", "source="+launchProfile, "target=/etc/aicontainer/launch-profile.json", "readonly"))
		if launchProfileRunner != "" {
			options = append(options, "--mount", quoteMount("type=bind", "source="+launchProfileRunner, "target=/etc/aicontainer/entrypoint", "readonly"))
			profileCommand = "/etc/aicontainer/entrypoint"
		}
		command = profileCommand + " --launch-profile /etc/aicontainer/launch-profile.json " + command
	}
	env = append(env, config.envs...)
	// Poppy 等の呼び出し元が用意したホスト側 Unix ソケットを自動で渡す。
	// ソケットだけをマウントし、親ディレクトリや Docker 権限は公開しない。
	if eventSocket := os.Getenv("AICONTAINER_EVENT_SOCKET"); eventSocket != "" {
		info, err := os.Stat(eventSocket)
		if !strings.HasPrefix(eventSocket, "/") || err != nil || info.Mode()&os.ModeSocket == 0 {
			logError("通知用Unixソケットが見つかりません。起動元のターミナルを開き直してください。")
			return 1
		}
		options = append(options, "--mount", quoteMount("type=bind", "source="+eventSocket, "target=/tmp/aicontainer-events.sock", "readonly"))
		env = append(env, "AICONTAINER_EVENT_SOCKET=/tmp/aicontainer-events.sock")
	}
	// bash 内から Codex を直接起動する場合にも、起動時に選んだモードを引き継ぐ。
	env = append(env, "AICONTAINER_CODEX_MODE="+codexMode)

	// .aicontainer の path を、記載順でコンテナ内の PATH の先頭に追加する。
	var extraPaths strings.Builder
	for _, entry := range config.paths {
		if !strings.HasPrefix(entry, "/") {
			entry = workdir + "/" + entry
		}
		extraPaths.WriteString(entry + ":")
	}
	if extraPaths.Len() > 0 {
		pathExport := "export PATH=" + shellQuote(extraPaths.String()) + `"$PATH"`
		command = "printf '%s\\n' " + shellQuote(pathExport) + " >> ~/.bashrc && " + pathExport + " && " + command
	}

	// COMPOSE_PROJECT_NAME があればそれを、なければ起動元のディレクトリ名をケバブケースにする。
	nameSource := os.Getenv("COMPOSE_PROJECT_NAME")
	if nameSource == "" {
		nameSource = baseName(workdir)
	}
	slug := directorySlug(nameSource)
	if slug == "" {
		slug = "workspace"
	}

	// ワークスペース内の保存先は、AI コンテナから二重に見えないよう隠す。
	var mounts []string
	mounts = append(mounts, quoteMount("type=bind", "source="+workdir, "target="+workdir))
	hiddenPaths := append([]string(nil), state.ignorePathsOrder...)
	if strings.HasPrefix(sessionDirectory, workdir+"/") {
		mounts = append(mounts, quoteMount("type=tmpfs", "target="+sessionDirectory, "tmpfs-size=0"))
		hiddenPaths = append(hiddenPaths, sessionDirectory)
	}
	if tool == "codex" {
		mounts = append(mounts, quoteMount("type=bind", "source="+sessionDirectory, "target=/home/ubuntu/.codex"))
	} else {
		mounts = append(mounts,
			quoteMount("type=bind", "source="+sessionDirectory+"/.claude", "target=/home/ubuntu/.claude"),
			quoteMount("type=bind", "source="+sessionDirectory+"/.claude.json", "target=/home/ubuntu/.claude.json"))
	}
	mounts = append(mounts, state.mounts...)
	mounts = append(mounts, state.configMounts...)
	mounts = append(mounts, state.ignoreMounts...)

	proxyEnabled := len(config.proxyAllow) > 0 || len(config.proxyContainers) > 0
	plan := &Plan{
		Version:             planVersion,
		Environ:             environ,
		CheckNetworkSupport: dump && len(config.appendNetworks) > 0,
		ContainerNamePrefix: "yumayo-ai-" + slug,
		ProxyNamePrefix:     "yumayo-ai-proxy-" + slug,
		Proxy:               proxyEnabled,
		ProxyAllow:          strings.Join(config.proxyAllow, "\n"),
		ProxyContainers:     strings.Join(config.proxyContainers, "\n"),
		AppendNetworks:      config.appendNetworks,
		AllowDNS:            config.allowDNS,
		AllowIPs:            config.allowIPs,
		ConfigChecks:        state.configChecks,
		HiddenPaths:         hiddenPaths,
		Workdir:             workdir,
		Env:                 env,
		Options:             options,
		Mounts:              mounts,
		Image:               image,
		Command:             command,
	}

	if dump {
		flushDetails()
		executable, err := os.Executable()
		if err != nil {
			logError("aicontainer の実行ファイルの場所を確認できませんでした: %v", err)
			return 1
		}
		script, err := dumpScript(executable, plan)
		if err != nil {
			logError("起動内容を出力できませんでした: %v", err)
			return 1
		}
		fmt.Print(script)
		return 0
	}

	if runHook(config, "before-start-up", workdir) != nil {
		return 1
	}

	// 起動直前に、AI コンテナの構成を一覧で表示する。引数のコマンドは秘密情報を含みうるため表示しない。
	toolLabel := tool
	if toolLabel == "" {
		toolLabel = "claude"
	}
	if commandOverride != "" && tool == "" {
		toolLabel = "引数で指定したコマンド"
	}
	proxyLabel := "なし"
	if proxyEnabled {
		proxyLabel = fmt.Sprintf("あり（許可 %d 件 / 実行先 %d 件）", len(config.proxyAllow), len(config.proxyContainers))
	}
	logStep("起動設定")
	logDetail("ツール: %s", toolLabel)
	logDetail("イメージ: %s", image)
	logDetail("ワークスペース: %s", workdir)
	logDetail("セッション保存先: %s", sessionDirectory)
	if len(state.mounts) > 0 {
		logDetail("追加マウント: %d 件", len(state.mountPaths))
	}
	if len(state.ignoreMounts) > 0 {
		logDetail("非表示パス: %d 件", len(state.ignorePaths))
	}
	logDetail("許可DNS: %s", noneIfEmpty(config.allowDNS))
	logDetail("許可IP: %s", noneIfEmpty(config.allowIPs))
	logDetail("追加ネットワーク: %s", noneIfEmpty(config.appendNetworks))
	logDetail("docker-proxy: %s", proxyLabel)
	if launchProfile != "" {
		logDetail("起動プロファイル: あり（内容は非表示）")
	}
	flushDetails()

	return executePlan(plan)
}
