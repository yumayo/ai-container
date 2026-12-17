package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// configDirectory は、直下の設定ファイルを読み取り専用にするディレクトリ（ワークスペースと追加マウント）。
type configDirectory struct {
	source string
	mode   string
}

// ignoreFileMount は、サブディレクトリの .aiignore を読み取り専用で重ねるマウント。
type ignoreFileMount struct {
	source string
	base   string
}

// configSource は、読み取り専用で渡す設定ファイルの実パスとマウント先。
type configSource struct {
	target string
	source string
}

// ConfigCheck は、起動直前に確かめる設定ファイル。dump の出力を実行するときにも確かめる。
type ConfigCheck struct {
	// Path は、設定ファイルの実パス。起動直前にも同じ実パスの通常のファイルである必要がある。
	Path string `json:"path"`
	// CreateDir が空でなければ、Path が存在しないときに空の設定ファイルを作成する。
	// 作成先のディレクトリは、この実パスのままである必要がある。
	CreateDir string `json:"create_dir,omitempty"`
}

// mountState は、マウントの準備中に集めた情報。Bash 版の連想配列に対応する。
type mountState struct {
	workdir string

	ignoreMounts     []string
	ignorePaths      map[string]bool
	ignorePathsOrder []string

	ignoreFileMounts     map[string]ignoreFileMount
	ignoreFileMountOrder []string

	mounts     []string
	mountPaths map[string]bool

	configDirs     map[string]configDirectory
	configDirOrder []string

	configMounts       []string
	configMountTargets map[string]bool
	configSources      []configSource
	configChecks       []ConfigCheck
}

func newMountState(workdir string) *mountState {
	state := &mountState{
		workdir:            workdir,
		ignorePaths:        map[string]bool{},
		ignoreFileMounts:   map[string]ignoreFileMount{},
		mountPaths:         map[string]bool{},
		configDirs:         map[string]configDirectory{},
		configMountTargets: map[string]bool{},
	}
	state.setConfigDir(workdir, workdir, "rw")
	return state
}

func (state *mountState) setConfigDir(destination, source, mode string) {
	if _, found := state.configDirs[destination]; !found {
		state.configDirOrder = append(state.configDirOrder, destination)
	}
	state.configDirs[destination] = configDirectory{source: source, mode: mode}
}

// addIgnoreEntry は、ファイルを空ファイルに、ディレクトリを空ディレクトリに見せるマウントを追加する。
func (state *mountState) addIgnoreEntry(hostPath, containerPath string) {
	if state.ignorePaths[containerPath] {
		logDetail("非表示（指定済み）: %s", containerPath)
		return
	}
	info, err := os.Stat(hostPath)
	if err != nil {
		return
	}
	if info.IsDir() {
		state.ignoreMounts = append(state.ignoreMounts, quoteMount("type=tmpfs", "target="+containerPath, "tmpfs-size=0"))
	} else if info.Mode().IsRegular() {
		state.ignoreMounts = append(state.ignoreMounts, quoteMount("type=bind", "source=/dev/null", "target="+containerPath, "readonly"))
	} else {
		return
	}
	state.ignorePaths[containerPath] = true
	state.ignorePathsOrder = append(state.ignorePathsOrder, containerPath)
	logDetail("非表示: %s", containerPath)
}

// processAiignoreFile は、1つの .aiignore を適用する。
// 非表示にしたディレクトリは、探索で見つかる形のパスで skip に記録し、以降の .aiignore の探索から外す。
func (state *mountState) processAiignoreFile(aiignoreFile, base, mountDestination string, skip map[string]bool) error {
	// 読めない .aiignore を飛ばすと、非表示にすべきものが見えてしまう。
	// シンボリックリンクは、AI が仕込むとリンク先のホストのファイルが読み取り専用マウントで
	// コンテナへ渡り、リンク自体も書き換えられるため受け付けない。
	if isSymlink(aiignoreFile) {
		logError(".aiignore にシンボリックリンクは使えないため、起動を中止します: %s", aiignoreFile)
		return errAborted
	}
	if !isRegularFile(aiignoreFile) {
		logError(".aiignore を読めないため、起動を中止します: %s", aiignoreFile)
		return errAborted
	}
	contents, err := os.ReadFile(aiignoreFile)
	if err != nil {
		logError(".aiignore を読めないため、起動を中止します: %s", aiignoreFile)
		return errAborted
	}

	logInfo(".aiignore を適用します: %s", aiignoreFile)
	aiignoreDirectory := parentPath(aiignoreFile)
	basePrefix := strings.TrimSuffix(base, "/")
	for _, line := range strings.Split(string(contents), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" || commentLine.MatchString(line) {
			continue
		}
		line = strings.TrimPrefix(line, "/")
		hostFullPath := aiignoreDirectory + "/" + line

		// マウント先でのパスを計算する。
		relativePath := strings.TrimPrefix(strings.TrimPrefix(hostFullPath, base), "/")
		// Docker はマウント先を字句的に正規化して比べるため、書き方の違いで重複させない。
		containerPath := cleanAbsolutePath(mountDestination + "/" + relativePath)
		state.addIgnoreEntry(hostFullPath, containerPath)

		// 実体のディレクトリだけを探索から外す。シンボリックリンクはたどらない。
		scanRelative, ok := cleanRelativePath(relativePath)
		if ok && scanRelative != "" && isDirectory(hostFullPath) && !isSymlink(hostFullPath) {
			skip[basePrefix+"/"+scanRelative] = true
		}
	}
	return nil
}

// scanCountFile は、前回の探索で確認したディレクトリ数の保存先を返す。
func scanCountFile(base string) string {
	cacheHome := os.Getenv("XDG_CACHE_HOME")
	if cacheHome == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		cacheHome = home + "/.cache"
	}
	// パスにはどんな文字も入りうるため、ハッシュをファイル名にする。
	sum := sha256.Sum256([]byte(base))
	return cacheHome + "/aicontainer/scan-counts/" + hex.EncodeToString(sum[:16])
}

func formatSeconds(total int64) string {
	switch {
	case total >= 3600:
		return fmt.Sprintf("%d時間%d分", total/3600, total%3600/60)
	case total >= 60:
		return fmt.Sprintf("%d分%d秒", total/60, total%60)
	default:
		return fmt.Sprintf("%d秒", total)
	}
}

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// showScanProgress は、.aiignore の探索の進捗を端末の最後の行に上書きで表示する。
// 前回のディレクトリ数があれば、それを全体量として割合と残り時間を見積もる。
func showScanProgress(scanned, expected int64, elapsed time.Duration, current string) {
	elapsedMicroseconds := elapsed.Microseconds()
	spin := spinnerFrames[(elapsedMicroseconds/100000)%int64(len(spinnerFrames))]
	elapsedText := formatSeconds(elapsedMicroseconds / 1000000)
	var status string
	switch {
	case expected > 0 && scanned < expected:
		percent := scanned * 100 / expected
		remaining := "計算中"
		// 探索の初めは速度が安定しないため、少し経ってから見積もる。
		if elapsedMicroseconds >= 2000000 {
			remaining = "約 " + formatSeconds((elapsedMicroseconds/1000)*(expected-scanned)/scanned/1000)
		}
		status = fmt.Sprintf("%d/%d ディレクトリ (%d%%) 経過 %s 残り %s", scanned, expected, percent, elapsedText, remaining)
	case expected > 0:
		status = fmt.Sprintf("%d ディレクトリ（前回の %d 件を超えました）経過 %s", scanned, expected, elapsedText)
	default:
		status = fmt.Sprintf("%d ディレクトリ 経過 %s（初回のため残り時間は不明）", scanned, elapsedText)
	}
	// 自動折り返しを止め、端末幅を超えた分は切り捨てて1行に収める。
	fmt.Fprintf(logOutput, "\r\033[?7l%s%s%s%s 探索中: %s  %s\033[K\033[?7h",
		detailIndent, colorCyan, spin, colorReset, status, sanitize(current))
}

// directoryScan は、ディレクトリ配下の .aiignore を探す。
// 非表示にしたディレクトリ（prune）の中と、シンボリックリンクの先はたどらない。
type directoryScan struct {
	prune        map[string]bool
	found        []string
	scanned      int64
	expected     int64
	started      time.Time
	showProgress bool
	nextProgress time.Time
}

func (scan *directoryScan) walk(directory string) error {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		child := strings.TrimSuffix(directory, "/") + "/" + entry.Name()
		if scan.prune[child] {
			continue
		}
		if entry.IsDir() {
			scan.scanned++
			if scan.showProgress {
				if now := time.Now(); !now.Before(scan.nextProgress) {
					showScanProgress(scan.scanned, scan.expected, now.Sub(scan.started), child)
					scan.nextProgress = now.Add(100 * time.Millisecond)
				}
			}
			if err := scan.walk(child); err != nil {
				return err
			}
			continue
		}
		if entry.Name() == ".aiignore" {
			scan.found = append(scan.found, child)
		}
	}
	return nil
}

// processAiignoreInDir は、ディレクトリ配下の .aiignore を再帰的に処理する。
// 浅い階層から順に処理し、非表示にしたディレクトリの中は探索しない。
// 非表示のディレクトリはコンテナ内で空に見えるため、その中の .aiignore は効果がない。
func (state *mountState) processAiignoreInDir(sourceDirectory, mountDestination string) error {
	base := strings.TrimSuffix(sourceDirectory, "/")
	if base == "" {
		base = "/"
	}
	basePrefix := strings.TrimSuffix(base, "/")
	// 非表示はこのマウント先にだけ効くため、探索から外す一覧はマウントごとに分ける。
	skip := map[string]bool{}

	// 直下の .aiignore を先に適用し、そこで非表示にしたディレクトリを探索から外す。
	topAiignore := basePrefix + "/.aiignore"
	if existsOrSymlink(topAiignore) {
		if err := state.processAiignoreFile(topAiignore, base, mountDestination, skip); err != nil {
			return err
		}
	}

	// .git も中身はコンテナから見え、AI が非表示のディレクトリを移せるため探索する。
	scan := &directoryScan{prune: map[string]bool{}, started: time.Now(), showProgress: isTerminal(logOutput)}
	for skipped := range skip {
		scan.prune[skipped] = true
	}
	countFile := scanCountFile(base)
	if countFile != "" {
		if contents, err := os.ReadFile(countFile); err == nil {
			if expected, err := strconv.ParseInt(strings.TrimSpace(string(contents)), 10, 64); err == nil && expected > 0 {
				scan.expected = expected
			}
		}
	}
	walkErr := scan.walk(base)
	if scan.showProgress {
		fmt.Fprint(logOutput, "\r\033[K")
	}
	if walkErr != nil {
		logError("%s 配下を最後まで確認できなかったため、起動を中止します。読めないディレクトリは .aiignore で非表示にしてください", base)
		return errAborted
	}
	logDetail("確認したディレクトリ: %d 件", scan.scanned)
	// 次回の残り時間の目安に使う。保存できなくても起動は続ける。
	if countFile != "" {
		if os.MkdirAll(parentPath(countFile), 0o755) == nil {
			_ = os.WriteFile(countFile, []byte(strconv.FormatInt(scan.scanned, 10)+"\n"), 0o644)
		}
	}

	// 階層の深さ、パスの順に並べ、親ディレクトリの .aiignore を先に処理する。
	found := make([]string, 0, len(scan.found))
	for _, aiignoreFile := range scan.found {
		// 直下の .aiignore は適用済み。
		if aiignoreFile != topAiignore {
			found = append(found, aiignoreFile)
		}
	}
	sort.SliceStable(found, func(left, right int) bool {
		leftDepth, rightDepth := strings.Count(found[left], "/"), strings.Count(found[right], "/")
		if leftDepth != rightDepth {
			return leftDepth < rightDepth
		}
		return found[left] < found[right]
	})

	mountPrefix := strings.TrimSuffix(mountDestination, "/")
	for _, aiignoreFile := range found {
		// 先に処理した .aiignore で非表示になったディレクトリの中は読まない。
		hidden := false
		for ancestor := parentPath(aiignoreFile); len(ancestor) > len(base); ancestor = parentPath(ancestor) {
			if skip[ancestor] {
				hidden = true
				break
			}
		}
		if hidden {
			continue
		}
		if err := state.processAiignoreFile(aiignoreFile, base, mountDestination, skip); err != nil {
			return err
		}
		// 下層の .aiignore も、AI が書き換えて次回の起動で非表示を外せないよう読み取り専用にする。
		relative := strings.TrimPrefix(strings.TrimPrefix(aiignoreFile, base), "/")
		target := mountPrefix + "/" + relative
		if _, exists := state.ignoreFileMounts[target]; !exists {
			state.ignoreFileMountOrder = append(state.ignoreFileMountOrder, target)
		}
		state.ignoreFileMounts[target] = ignoreFileMount{source: aiignoreFile, base: mountPrefix}
	}
	return nil
}

// addConfigMount は、設定ファイル1つを読み取り専用でマウントする。
// createMissing のときは、存在しない設定ファイルを起動直前に作成してからマウントする。
func (state *mountState) addConfigMount(source, target string, createMissing bool) error {
	missing := false
	if !isRegularFile(source) {
		if !createMissing {
			return nil
		}
		// ディレクトリや壊れたシンボリックリンクは、AI が削除してファイルに置き換えられる。
		if existsOrSymlink(source) {
			logError("設定ファイルの場所に通常のファイル以外があるため、起動を中止します。削除するか通常のファイルにしてください: %s", source)
			return errAborted
		}
		missing = true
	}
	// シンボリックリンクをマウントすると、リンク先のホストのファイルがコンテナへ渡る。
	// 書き込めるディレクトリでは、AI がリンクを削除して通常のファイルに置き換えられる。
	if isSymlink(source) {
		if createMissing {
			logError("シンボリックリンクの設定ファイルは AI が置き換えられるため、起動を中止します。通常のファイルにしてください: %s", source)
			return errAborted
		}
		logWarning("シンボリックリンクの設定ファイルは読み取り専用にしません: %s", source)
		return nil
	}
	// 明示的なファイルマウントを優先し、同じマウント先を重複させない。
	if state.mountPaths[target] || state.configMountTargets[target] {
		return nil
	}
	// 非表示にしたファイルやディレクトリの内容を再公開しない。
	ignoredPath := target
	for strings.Contains(ignoredPath, "/") {
		if state.ignorePaths[ignoredPath] {
			return nil
		}
		ignoredPath = parentPath(ignoredPath)
	}
	if ignoredPath != "" {
		return nil
	}

	// 途中のディレクトリもシンボリックリンクを解決した実パスでマウントする。
	// 起動直前にも同じ実パスのままか確かめ、AI がスキャン後に差し替えたものを渡さない。
	check := ConfigCheck{}
	if missing {
		// 作成先のディレクトリは実パスで確かめ、AI がスキャン後に差し替えた場所には作らない。
		realDirectory, err := filepath.EvalSymlinks(parentPath(source))
		if err != nil || !isDirectory(realDirectory) {
			logError("設定ファイルの作成先を確認できないため、起動を中止します: %s", source)
			return errAborted
		}
		check.Path = strings.TrimSuffix(realDirectory, "/") + "/" + baseName(source)
		check.CreateDir = realDirectory
		logInfo("AI が作成できないよう、起動時に空の設定ファイルを作成します: %s", check.Path)
	} else {
		realSource, err := filepath.EvalSymlinks(source)
		if err != nil || !isRegularFile(realSource) {
			logWarning("設定ファイルの実パスを確認できないため、読み取り専用にしません: %s", source)
			return nil
		}
		check.Path = realSource
	}
	state.configMountTargets[target] = true
	state.configSources = append(state.configSources, configSource{target: target, source: check.Path})
	state.configChecks = append(state.configChecks, check)
	state.configMounts = append(state.configMounts, quoteMount("type=bind", "source="+check.Path, "target="+target, "readonly"))
	return nil
}

// prepareConfigMounts は、マウントするディレクトリ直下の設定ファイルを読み取り専用にする。
// .aicontainer と .aimount は、次回の起動時にホストでフックの実行やマウントに使われる。
// 書き込めるディレクトリに無い場合は空の設定ファイルを作って読み取り専用で渡し、AI が作れないようにする。
func (state *mountState) prepareConfigMounts(sourceDirectory, mountDestination, mode string) error {
	sourcePrefix := strings.TrimSuffix(sourceDirectory, "/")
	destinationPrefix := strings.TrimSuffix(mountDestination, "/")
	createMissing := mode != "ro"
	for _, name := range []string{".aicontainer", ".aimount"} {
		if err := state.addConfigMount(sourcePrefix+"/"+name, destinationPrefix+"/"+name, createMissing); err != nil {
			return err
		}
	}
	return state.addConfigMount(sourcePrefix+"/.aiignore", destinationPrefix+"/.aiignore", false)
}

// prepareAllConfigMounts は、設定ファイルと下層の .aiignore を読み取り専用にし、別名の場所も覆う。
func (state *mountState) prepareAllConfigMounts() error {
	for _, destination := range state.configDirOrder {
		directory := state.configDirs[destination]
		if err := state.prepareConfigMounts(directory.source, destination, directory.mode); err != nil {
			return err
		}
	}
	for _, target := range state.ignoreFileMountOrder {
		mount := state.ignoreFileMounts[target]
		// 別のマウントが重なる場所では、そのマウントの中身を上書きしない。
		overlapped := false
		for parent := parentPath(target); len(parent) > len(mount.base); parent = parentPath(parent) {
			if state.mountPaths[parent] {
				overlapped = true
				break
			}
		}
		if overlapped {
			continue
		}
		if err := state.addConfigMount(mount.source, target, false); err != nil {
			return err
		}
	}
	return state.coverConfigAliases()
}

// coverConfigAliases は、設定ファイルが別の書き込めるマウントからも見える場合、その場所も読み取り専用にする。
// 読み取り専用はマウント先ごとの属性のため、例えば親ディレクトリを rw で追加すると、
// そちらのパスから設定ファイルを書き換えられてしまう。
func (state *mountState) coverConfigAliases() error {
	workspaceReal, err := filepath.EvalSymlinks(state.workdir)
	if err != nil {
		logError("ワークスペースの実パスを確認できないため、起動を中止します: %s", state.workdir)
		return errAborted
	}
	workspaceDestination := cleanAbsolutePath(state.workdir)

	type writableDirectory struct {
		destination string
		real        string
	}
	var writable []writableDirectory
	for _, destination := range state.configDirOrder {
		directory := state.configDirs[destination]
		if directory.mode == "ro" {
			continue
		}
		directoryReal, err := filepath.EvalSymlinks(directory.source)
		if err != nil {
			logError("追加マウントの実パスを確認できないため、起動を中止します: %s", directory.source)
			return errAborted
		}
		writable = append(writable, writableDirectory{destination: destination, real: directoryReal})
		// ワークスペースの親を読み書き可能で渡すと、AI は途中のディレクトリを移動して作り直し、
		// 読み取り専用の設定ファイルごと差し替えられる。rename(2) が拒否するのは、移動する
		// ディレクトリ自体がマウントポイントのときだけで、中にマウントを含むディレクトリは移動できる。
		// そのため、マウント先の直下の1階層目がマウントか非表示の場合だけ安全とみなす。
		// それより下は別のマウントの範囲になり、そのマウントも書き込めるなら個別に確かめる。
		realPrefix := strings.TrimSuffix(directoryReal, "/") + "/"
		if !strings.HasPrefix(workspaceReal, realPrefix) {
			continue
		}
		first, _, _ := strings.Cut(strings.TrimPrefix(workspaceReal, realPrefix), "/")
		parent := cleanAbsolutePath(strings.TrimSuffix(destination, "/") + "/" + first)
		if state.mountPaths[parent] || state.ignorePaths[parent] {
			continue
		}
		// ワークスペース自体も同じパスにマウントするため、同じパスなら移動できない。
		if parent == workspaceDestination {
			continue
		}
		logError("ワークスペースを含むディレクトリを読み書き可能で追加すると、AI が次回の起動で使う設定ファイルを差し替えられるため、起動を中止します。.aimount のこの行に :ro を付けてください: %s:%s", directory.source, destination)
		return errAborted
	}

	sources := append([]configSource(nil), state.configSources...)
	for _, config := range sources {
		for _, directory := range writable {
			realPrefix := strings.TrimSuffix(directory.real, "/") + "/"
			if !strings.HasPrefix(config.source, realPrefix) {
				continue
			}
			alias := cleanAbsolutePath(strings.TrimSuffix(directory.destination, "/") + "/" + strings.TrimPrefix(config.source, realPrefix))
			if state.configMountTargets[alias] || state.mountPaths[alias] || state.ignorePaths[alias] {
				continue
			}
			// 途中に別のマウントや非表示があれば、そのパスからはこのファイルは見えない。
			covered := false
			for parent := parentPath(alias); len(parent) > len(directory.destination); parent = parentPath(parent) {
				if state.mountPaths[parent] || state.ignorePaths[parent] {
					covered = true
					break
				}
			}
			if covered {
				continue
			}
			state.configMountTargets[alias] = true
			state.configMounts = append(state.configMounts, quoteMount("type=bind", "source="+config.source, "target="+alias, "readonly"))
		}
	}
	return nil
}

// prepareMount は、.aimount の1行分の追加マウントを準備する。
func (state *mountState) prepareMount(source, destination, mode string) error {
	// Docker と同じく正規化し、末尾の / などで重なりの判定を外さない。
	if strings.HasPrefix(destination, "/") {
		destination = cleanAbsolutePath(destination)
	}
	started := time.Now()
	modeLabel := "読み書き"
	if mode == "ro" {
		modeLabel = "読み取り専用"
	}
	logStep("追加マウントを準備します: %s -> %s（%s）", source, destination, modeLabel)

	fields := []string{"type=bind", "source=" + source, "target=" + destination}
	if mode == "ro" {
		fields = append(fields, "readonly")
	}
	state.mounts = append(state.mounts, quoteMount(fields...))
	state.mountPaths[destination] = true

	if isDirectory(source) {
		if err := state.processAiignoreInDir(source, destination); err != nil {
			return err
		}
		state.setConfigDir(destination, source, mode)
	}
	logSuccess("追加マウントを準備しました: %s (%s)", destination, formatElapsed(started))
	return nil
}
