package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// dockerCommand は、.env を読み込む前に解決した docker の実行ファイル。
// .env の PATH で、ホストで実行する docker を差し替えさせない。
var dockerCommand = "docker"

type dockerOutput int

const (
	// showOutput は出力をそのまま端末へ流し、discardOutput は捨てる。
	showOutput dockerOutput = iota
	discardOutput
)

func dockerWriter(mode dockerOutput) io.Writer {
	if mode == discardOutput {
		return io.Discard
	}
	return os.Stderr
}

// docker は、docker コマンドを実行する。標準出力は使わないため、表示する場合も標準エラーへ流す。
func docker(stdout, stderr dockerOutput, args ...string) error {
	command := exec.Command(dockerCommand, args...)
	command.Stdout = dockerWriter(stdout)
	command.Stderr = dockerWriter(stderr)
	return command.Run()
}

// dockerCapture は、docker コマンドの標準出力を末尾の改行を除いて返す。
func dockerCapture(stderr dockerOutput, args ...string) (string, error) {
	command := exec.Command(dockerCommand, args...)
	var output bytes.Buffer
	command.Stdout = &output
	command.Stderr = dockerWriter(stderr)
	err := command.Run()
	return strings.TrimRight(output.String(), "\n"), err
}

func splitLines(value string) []string {
	if value == "" {
		return nil
	}
	return strings.Split(value, "\n")
}

var dockerVersionPattern = regexp.MustCompile(`^([0-9]+)\.[0-9]+\.[0-9]+([+-].*)?$`)
var dockerAPIVersionPattern = regexp.MustCompile(`^([0-9]+)\.([0-9]+)$`)

// checkNetworkSupport は、append-network の gw-priority に必要な Docker の版を確かめる。
func checkNetworkSupport() error {
	versions, err := dockerCapture(discardOutput, "version", "--format", "{{.Client.Version}}|{{.Server.Version}}|{{.Client.APIVersion}}")
	if err != nil {
		logError("Docker のバージョンを取得できませんでした。Docker CLI のインストール、Docker Engine の起動状態と接続先を docker version で確認してください。")
		return errAborted
	}
	fields := strings.SplitN(versions, "|", 3)
	for len(fields) < 3 {
		fields = append(fields, "")
	}
	clientVersion, serverVersion, apiVersion := fields[0], fields[1], fields[2]
	for _, version := range []string{clientVersion, serverVersion} {
		match := dockerVersionPattern.FindStringSubmatch(version)
		if match == nil {
			logError("Docker のバージョンを判定できません（CLI %s / Engine %s）。docker version の結果を確認してください。", clientVersion, serverVersion)
			return errAborted
		}
		if major, err := strconv.Atoi(match[1]); err != nil || major < 28 {
			logError("append-network には Docker CLI と Docker Engine の両方が 28.0 以降である必要があります（現在: CLI %s / Engine %s）。Docker を更新してください。", clientVersion, serverVersion)
			return errAborted
		}
	}
	// DOCKER_API_VERSION などにより、新しい Docker でも古い API を使う場合がある。
	match := dockerAPIVersionPattern.FindStringSubmatch(apiVersion)
	if match == nil {
		logError("Docker API のバージョンを判定できません（%s）。docker version の結果を確認してください。", apiVersion)
		return errAborted
	}
	major, majorErr := strconv.Atoi(match[1])
	minor, minorErr := strconv.Atoi(match[2])
	if majorErr != nil || minorErr != nil || major < 1 || (major == 1 && minor < 48) {
		logError("append-network には Docker API 1.48 以降が必要です（現在: %s）。DOCKER_API_VERSION の指定と Docker の接続先を確認してください。", apiVersion)
		return errAborted
	}
	return nil
}

var proxyIDPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
var proxyDetailsPattern = regexp.MustCompile(`^/(yumayo-ai-proxy-[a-z0-9-]+-[a-z0-9]{10})\|(yumayo-ai-[a-z0-9]{10})$`)

// cleanupUnusedProxies は、異常終了などで残ったプロキシとソケット用 volume を回収する。
// プロキシは対になるセッション用ネットワークより後に作り、先に削除する。
// そのネットワークが存在しないプロキシだけを、使われていないものとして扱う。
func cleanupUnusedProxies() {
	// 一覧は ID だけを取得する。名前やラベルを区切り文字付きで読むと、
	// 改行を含むラベル値で別のコンテナ ID の行を差し込まれるため。
	candidates, err := dockerCapture(showOutput, "ps", "-aq", "--no-trunc", "--filter", "label=io.yumayo.aicontainer.proxy-network")
	if err != nil {
		logWarning("未使用の docker-proxy を一覧できないため、回収を省略します")
		return
	}
	for _, proxyID := range splitLines(candidates) {
		if !proxyIDPattern.MatchString(proxyID) {
			continue
		}
		// 名前とラベルは ID ごとに取り直し、値全体を厳密に検証する。
		details, err := dockerCapture(discardOutput, "inspect", "--format", `{{.Name}}|{{index .Config.Labels "io.yumayo.aicontainer.proxy-network"}}`, proxyID)
		if err != nil {
			continue
		}
		match := proxyDetailsPattern.FindStringSubmatch(details)
		if match == nil {
			continue
		}
		proxyName, network := match[1], match[2]
		// 一覧の取得に失敗した場合は、使用中かもしれないため削除しない。
		networks, err := dockerCapture(showOutput, "network", "ls", "-q", "--filter", "name=^"+network+"$")
		if err != nil || networks != "" {
			continue
		}
		if docker(discardOutput, showOutput, "rm", "-f", proxyID) == nil {
			_ = docker(discardOutput, discardOutput, "volume", "rm", proxyName+"-sock")
			logInfo("未使用の docker-proxy を削除しました: %s", proxyName)
		} else {
			logWarning("未使用の docker-proxy を削除できませんでした。起動を続けます: %s", proxyName)
		}
	}
}

var dedicatedNetworkPattern = regexp.MustCompile(`^yumayo-ai-[a-z0-9]{10}$`)
var createdDatePattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T`)

// cleanupUnusedNetworks は、異常終了などで残った専用ネットワークを回収する。
func cleanupUnusedNetworks(protected []string) {
	now := time.Now()
	candidates, err := dockerCapture(showOutput, "network", "ls", "--no-trunc", "--filter", "name=^yumayo-ai-", "--format", "{{.ID}}")
	if err != nil {
		logWarning("未使用の専用ネットワークを一覧できないため、回収を省略します")
		return
	}
	for _, networkID := range splitLines(candidates) {
		if networkID == "" {
			continue
		}
		// ID で確認・削除し、同名ネットワークの作り直しとの競合を避ける。
		details, err := dockerCapture(discardOutput, "network", "inspect", "--format",
			`{{.Name}}|{{.Driver}}|{{index .Options "com.docker.network.bridge.enable_icc"}}|{{len .Containers}}|{{json .Created}}|{{if .Labels}}{{index .Labels "io.yumayo.aicontainer.network"}}{{end}}`,
			networkID)
		if err != nil {
			continue
		}
		fields := strings.SplitN(details, "|", 6)
		for len(fields) < 6 {
			fields = append(fields, "")
		}
		name, driver, icc, endpoints, created, kind := fields[0], fields[1], fields[2], fields[3], fields[4], fields[5]
		if !dedicatedNetworkPattern.MatchString(name) || driver != "bridge" || icc != "false" || endpoints != "0" {
			continue
		}
		// ラベル導入前の専用ネットワークも、名前と bridge 設定が一致する場合に回収する。
		if kind != "public" && kind != "" && kind != "<no value>" {
			continue
		}
		isProtected := false
		for _, network := range protected {
			isProtected = isProtected || network == name
		}
		if isProtected {
			continue
		}
		// 未接続でも起動準備中の可能性があるため、作成直後の5分間は保留する。
		created = strings.TrimSuffix(strings.TrimPrefix(created, `"`), `"`)
		if !createdDatePattern.MatchString(created) {
			continue
		}
		createdAt, err := time.Parse(time.RFC3339Nano, created)
		if err != nil || now.Sub(createdAt) < 5*time.Minute {
			continue
		}
		// 停止中・作成済みのコンテナによる参照も保護する。確認失敗時は削除しない。
		attached, err := dockerCapture(showOutput, "ps", "-aq", "--filter", "network="+networkID)
		if err != nil || attached != "" {
			continue
		}
		// 判定後に接続された場合は Docker 側が削除を拒否する。強制切断はしない。
		if docker(discardOutput, showOutput, "network", "rm", networkID) == nil {
			logInfo("未使用の専用ネットワークを削除しました: %s", name)
		} else {
			logWarning("未使用の専用ネットワークを削除できませんでした。起動を続けます: %s", name)
		}
	}
}

// writeAllowList は、許可リストを読み取り専用のファイルに書き出す。
func writeAllowList(filename string, values []string) error {
	if err := os.WriteFile(filename, []byte(strings.Join(values, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	return os.Chmod(filename, 0o444)
}

// writeHiddenPaths は、隠したパスの一覧を JSON の読み取り専用ファイルに書き出す。パスには改行も入りうる。
func writeHiddenPaths(filename string, paths []string) error {
	contents, err := json.Marshal(paths)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filename, contents, 0o600); err != nil {
		return err
	}
	return os.Chmod(filename, 0o444)
}

const configCreatedNotice = "# AIコンテナが作成した空の設定ファイルです。AIによる作成を防ぐため、削除しないでください。\n"

// verifyConfigFiles は、起動直前に設定ファイルを確かめ、存在しないものは空の設定ファイルを作る。
func verifyConfigFiles(checks []ConfigCheck) error {
	for _, check := range checks {
		if check.CreateDir != "" && !existsOrSymlink(check.Path) {
			realDirectory, err := filepath.EvalSymlinks(check.CreateDir)
			created := err == nil && realDirectory == check.CreateDir
			if created {
				// O_EXCL は、既存のファイルやシンボリックリンクを上書きせず、たどりもしない。
				file, err := os.OpenFile(check.Path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
				if err == nil {
					_, err = file.WriteString(configCreatedNotice)
					if closeErr := file.Close(); err == nil {
						err = closeErr
					}
				}
				created = err == nil
			}
			if !created {
				logError("空の設定ファイルを作成できないため、起動を中止します。手動で作成するか、.aimount の追加マウントには :ro を付けてください: %s", check.Path)
				return errAborted
			}
		}
		resolved, err := filepath.EvalSymlinks(check.Path)
		if err != nil || resolved != check.Path || !isRegularFile(check.Path) {
			logError("設定ファイルがスキャン後に変わったため、起動を中止します: %s", check.Path)
			return errAborted
		}
	}
	return nil
}

// session は、1回の起動で作るネットワーク・プロキシ・一時ファイルと、その後始末を管理する。
type session struct {
	plan          *Plan
	runtimeDir    string
	network       string
	containerName string
	proxyName     string
	proxyVolume   string

	mu             sync.Mutex
	child          *os.Process
	proxyCreated   bool
	networkCreated bool
	cleanupOnce    sync.Once
}

// cleanup は、プロキシ、専用ネットワーク、一時ファイルの順に後始末する。
// プロキシは対になるネットワークより先に削除し、回収処理の判定と順序を揃える。
func (s *session) cleanup() {
	s.cleanupOnce.Do(func() {
		s.mu.Lock()
		proxyCreated, networkCreated := s.proxyCreated, s.networkCreated
		s.mu.Unlock()
		if proxyCreated {
			_ = docker(discardOutput, discardOutput, "rm", "-f", s.proxyName)
			if docker(discardOutput, showOutput, "volume", "rm", s.proxyVolume) != nil {
				logWarning("docker-proxy のボリュームを削除できませんでした: %s", s.proxyVolume)
			}
		}
		if networkCreated {
			if docker(discardOutput, showOutput, "network", "rm", s.network) != nil {
				logWarning("専用ネットワークを削除できませんでした: %s", s.network)
			}
		}
		if s.runtimeDir != "" {
			_ = os.Remove(s.runtimeDir + "/dns")
			_ = os.Remove(s.runtimeDir + "/ips")
			_ = os.Remove(s.runtimeDir + "/hidden-paths")
			_ = os.Remove(s.runtimeDir)
		}
	})
}

// handleSignals は、準備中に受けたシグナルでは後始末して終了する。
// AI コンテナの実行中は docker の終了を待ってから後始末する。端末からの SIGINT / SIGHUP は
// 同じプロセスグループの docker にも届くため、このプロセスにだけ送られる SIGTERM を転送する。
func (s *session) handleSignals() {
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		for received := range signals {
			s.mu.Lock()
			child := s.child
			s.mu.Unlock()
			if child != nil {
				if received == syscall.SIGTERM {
					_ = child.Signal(received)
				}
				continue
			}
			s.cleanup()
			code := 1
			if number, ok := received.(syscall.Signal); ok {
				code = 128 + int(number)
			}
			os.Exit(code)
		}
	}()
}

func (s *session) startProxy() error {
	plan := s.plan
	logStep("docker-proxy を起動します: %s", s.proxyName)
	s.mu.Lock()
	s.proxyCreated = true
	s.mu.Unlock()
	if docker(discardOutput, showOutput, "volume", "create", "--label", "io.yumayo.aicontainer.proxy-network="+s.network, s.proxyVolume) != nil {
		return errAborted
	}
	if docker(discardOutput, showOutput, "run", "-d",
		"--name", s.proxyName,
		"--label", "io.yumayo.aicontainer.proxy-network="+s.network,
		"--network", "none",
		"-e", "DOCKER_PROXY_ALLOW="+plan.ProxyAllow,
		"-e", "DOCKER_PROXY_CONTAINERS="+plan.ProxyContainers,
		"-v", "/var/run/docker.sock:/var/run/docker.sock:ro",
		"-v", s.proxyVolume+":/var/run/docker-proxy",
		"yumayo-ai-proxy") != nil {
		return errAborted
	}
	for retries := 0; ; retries++ {
		if docker(showOutput, discardOutput, "exec", s.proxyName, "test", "-S", "/var/run/docker-proxy/docker.sock") == nil {
			break
		}
		if retries+1 >= 25 {
			logError("docker-proxy のソケットが準備できませんでした: %s", s.proxyName)
			return errAborted
		}
		time.Sleep(200 * time.Millisecond)
	}
	logSuccess("docker-proxy の準備が完了しました")
	return nil
}

// runArguments は、AI コンテナを起動する docker run の引数を組み立てる。
func (s *session) runArguments() []string {
	plan := s.plan
	args := []string{"run", "-ti", "--rm", "--name", s.containerName, "--stop-timeout", "0"}
	// 追加ネットワークは起動前に接続し、外部 API へのデフォルト経路は専用ネットワーク側に固定する。
	if len(plan.AppendNetworks) > 0 {
		args = append(args, "--network", "name="+s.network+",gw-priority=1")
		for _, network := range plan.AppendNetworks {
			args = append(args, "--network", network)
		}
	} else {
		args = append(args, "--network", s.network)
	}
	args = append(args, "-w", plan.Workdir)
	for _, value := range plan.Env {
		args = append(args, "-e", value)
	}
	if plan.Proxy {
		args = append(args, "-e", "DOCKER_HOST=unix:///var/run/docker-proxy/docker.sock",
			"-e", "DOCKER_PROXY_CONTAINERS="+plan.ProxyContainers)
	}
	args = append(args, plan.Options...)
	if plan.Proxy {
		args = append(args, "-v", s.proxyVolume+":/var/run/docker-proxy")
	}
	// 起動時の許可設定を読み取り専用で渡し、コンテナ内からの許可先追加を防ぐ。
	if len(plan.AllowDNS) > 0 {
		args = append(args, "--mount", quoteMount("type=bind", "source="+s.runtimeDir+"/dns", "target=/etc/aicontainer/dns", "readonly"))
	}
	if len(plan.AllowIPs) > 0 {
		args = append(args, "--mount", quoteMount("type=bind", "source="+s.runtimeDir+"/ips", "target=/etc/aicontainer/ips", "readonly"))
	}
	if len(plan.HiddenPaths) > 0 {
		args = append(args, "--mount", quoteMount("type=bind", "source="+s.runtimeDir+"/hidden-paths", "target=/etc/aicontainer/hidden-paths", "readonly"))
	}
	for _, mount := range plan.Mounts {
		args = append(args, "--mount", mount)
	}
	return append(args, plan.Image, "bash", "-ci", plan.Command)
}

// prepare は、専用ネットワーク・プロキシ・追加ネットワーク・許可リストを用意する。
func (s *session) prepare() error {
	plan := s.plan
	if err := docker(discardOutput, showOutput, "network", "create", "--driver", "bridge",
		"--opt", "com.docker.network.bridge.enable_icc=false",
		"--label", "io.yumayo.aicontainer.network=public", s.network); err != nil {
		return errAborted
	}
	s.mu.Lock()
	s.networkCreated = true
	s.mu.Unlock()
	if plan.Proxy {
		if err := s.startProxy(); err != nil {
			return err
		}
	}
	for _, network := range plan.AppendNetworks {
		if docker(discardOutput, discardOutput, "network", "inspect", network) != nil {
			if docker(discardOutput, showOutput, "network", "create", "--driver", "bridge", network) != nil {
				return errAborted
			}
		}
	}
	if len(plan.AllowDNS) > 0 {
		if err := writeAllowList(s.runtimeDir+"/dns", plan.AllowDNS); err != nil {
			logError("許可するDNS名の一時ファイルを作成できませんでした: %v", err)
			return errAborted
		}
	}
	if len(plan.AllowIPs) > 0 {
		if err := writeAllowList(s.runtimeDir+"/ips", plan.AllowIPs); err != nil {
			logError("許可するIPの一時ファイルを作成できませんでした: %v", err)
			return errAborted
		}
	}
	if len(plan.HiddenPaths) > 0 {
		if err := writeHiddenPaths(s.runtimeDir+"/hidden-paths", plan.HiddenPaths); err != nil {
			logError("隠したパスの一時ファイルを作成できませんでした: %v", err)
			return errAborted
		}
	}
	return verifyConfigFiles(plan.ConfigChecks)
}

// run は、AI コンテナを起動して終了を待ち、その終了コードを返す。
func (s *session) run() int {
	command := exec.Command(dockerCommand, s.runArguments()...)
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	logStep("AIコンテナを起動します: %s", s.containerName)
	s.mu.Lock()
	err := command.Start()
	if err == nil {
		s.child = command.Process
	}
	s.mu.Unlock()
	if err != nil {
		logError("docker を実行できませんでした: %v", err)
		return 1
	}
	err = command.Wait()
	s.mu.Lock()
	s.child = nil
	s.mu.Unlock()
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal())
		}
		return exitErr.ExitCode()
	}
	if err != nil {
		return 1
	}
	return 0
}

// executePlan は、計画に従って AI コンテナを起動し、終了後に後始末する。
func executePlan(plan *Plan) int {
	if plan.CheckNetworkSupport {
		if err := checkNetworkSupport(); err != nil {
			return 1
		}
	}
	cleanupUnusedNetworks(plan.AppendNetworks)
	if plan.Proxy {
		cleanupUnusedProxies()
	}

	random, err := randomSuffix()
	if err != nil {
		logError("ランダム値を生成できませんでした: %v", err)
		return 1
	}
	s := &session{plan: plan}
	s.network = "yumayo-ai-" + random
	// コンテナ名とプロキシ名にも同じランダム値を使い、対になることを名前で示す。
	s.containerName = plan.ContainerNamePrefix + "-" + random
	s.proxyName = plan.ProxyNamePrefix + "-" + random
	s.proxyVolume = s.proxyName + "-sock"
	s.handleSignals()
	defer s.cleanup()

	runtimeDir := os.TempDir() + "/aicontainer." + random
	if err := os.Mkdir(runtimeDir, 0o700); err != nil {
		logError("一時ディレクトリを作成できませんでした: %v", err)
		return 1
	}
	s.runtimeDir = runtimeDir

	if err := s.prepare(); err != nil {
		return 1
	}
	return s.run()
}
