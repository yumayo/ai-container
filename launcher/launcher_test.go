package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSanitizeReplacesC0AndC1ControlsInAnyEncoding(t *testing.T) {
	input := "a\xc2\x9b2J\xc2\x9d\xff \xe6\x97\xa5\x1b]0;t\x07\x7f"
	want := "a?2J?\xff \xe6\x97\xa5?]0;t??"
	if got := sanitize(input); got != want {
		t.Fatalf("sanitize(%q) = %q, want %q", input, got, want)
	}
}

func TestLogNeutralizesControlCharacters(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "log")
	if err != nil {
		t.Fatal(err)
	}
	original := logOutput
	logOutput = file
	defer func() { logOutput = original }()
	logInfo("%s", "a\xc2\x9b2J")
	logDetail("%s", "b\xc2\x9d\x1b")
	flushDetails()
	file.Close()
	contents, err := os.ReadFile(file.Name())
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(contents, []byte("\xc2\x9b")) || bytes.Contains(contents, []byte("\xc2\x9d")) {
		t.Fatalf("C1 controls remain: %q", contents)
	}
	if !bytes.Contains(contents, []byte("a?2J")) || !bytes.Contains(contents, []byte("└─\033[0m b??")) {
		t.Fatalf("unexpected log: %q", contents)
	}
}

func TestDirectorySlug(t *testing.T) {
	cases := [][2]string{
		{"MyProject", "my-project"},
		{"my_project", "my-project"},
		{"Compose_Name", "compose-name"},
		{"ABCDef", "abc-def"},
		{"aBcD", "a-bc-d"},
		{"  日本語  ", ""},
		{"--x--", "x"},
		{"Project  Name", "project-name"},
	}
	for _, c := range cases {
		if got := directorySlug(c[0]); got != c[1] {
			t.Errorf("directorySlug(%q) = %q, want %q", c[0], got, c[1])
		}
	}
}

func TestQuoteMount(t *testing.T) {
	got := quoteMount("type=bind", `source=/a,b "c"`, "target=/x\ny", "readonly")
	want := `type=bind,"source=/a,b ""c""","target=/x` + "\n" + `y",readonly`
	if got != want {
		t.Fatalf("quoteMount = %q, want %q", got, want)
	}
}

func TestPathCleaning(t *testing.T) {
	absolute := map[string]string{
		"/a//b/./c/": "/a/b/c",
		"/a/../../b": "/b",
		"/":          "/",
		"/ws/x/..":   "/ws",
	}
	for input, want := range absolute {
		if got := cleanAbsolutePath(input); got != want {
			t.Errorf("cleanAbsolutePath(%q) = %q, want %q", input, got, want)
		}
	}
	if got, ok := cleanRelativePath("./sub//x/"); !ok || got != "sub/x" {
		t.Errorf("cleanRelativePath = %q, %v", got, ok)
	}
	if _, ok := cleanRelativePath("../c"); ok {
		t.Error("cleanRelativePath accepted ..")
	}
}

func TestValidIPv4Range(t *testing.T) {
	for _, value := range []string{"0.0.0.0/0", "192.168.1.10", "255.255.255.255/32", "10.0.0.7/32"} {
		if !validIPv4Range(value) {
			t.Errorf("rejected %q", value)
		}
	}
	for _, value := range []string{"", "256.1.2.3", "1.2.3", "01.2.3.4", "1.2.3.4/33", "1.2.3.4/01", "1.2.3.4/", "::1", "1.2.3.4 5.6.7.8"} {
		if validIPv4Range(value) {
			t.Errorf("accepted %q", value)
		}
	}
}

func TestParseSettings(t *testing.T) {
	directory := t.TempDir()
	original := logOutput
	logOutput, _ = os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	defer func() { logOutput = original }()
	contents := "# comment\r\n" +
		"allow-ip = '172.20.0.0/16'   # shared\r\n" +
		"append-network=project\nappend-network='other'   \nappend-network=project\nappend-network=  \n" +
		"docker-proxy-allow=tool --items=a,b\ndocker-proxy-allow=   \n" +
		"codex_mode= 'restricted'   # comparison\r\n" +
		"env=TOKEN=secret\nimage=custom\n"
	if err := os.WriteFile(filepath.Join(directory, ".aicontainer"), []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	config, err := parseSettings(directory)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(config.allowIPs, ",") != "172.20.0.0/16" {
		t.Errorf("allowIPs = %q", config.allowIPs)
	}
	if strings.Join(config.appendNetworks, ",") != "project,other" {
		t.Errorf("appendNetworks = %q", config.appendNetworks)
	}
	if strings.Join(config.proxyAllow, "\n") != "tool --items=a,b" {
		t.Errorf("proxyAllow = %q", config.proxyAllow)
	}
	if config.values["codex_mode"] != "restricted" || config.values["image"] != "custom" {
		t.Errorf("values = %q", config.values)
	}
	if strings.Join(config.envs, ",") != "TOKEN=secret" {
		t.Errorf("envs = %q", config.envs)
	}
}

func TestPlanRoundTrip(t *testing.T) {
	plan := &Plan{Version: planVersion, Workdir: "/w 'q'", Command: "bash", Env: []string{"A=b\nc"}}
	script, err := dumpScript("/opt/ai container/aicontainer", plan)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(script, "(\n'/opt/ai container/aicontainer' __run-plan 3<<'AICONTAINER_PLAN'\n") {
		t.Fatalf("unexpected script: %q", script)
	}
	body := script[strings.Index(script, "\n")+1:]
	body = body[strings.Index(body, "\n")+1:]
	body = body[:strings.Index(body, planHeredocDelimiter)]
	decoded, err := readPlan(strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Workdir != plan.Workdir || decoded.Env[0] != plan.Env[0] || decoded.Version != planVersion {
		t.Fatalf("decoded = %+v", decoded)
	}
}

func TestHiddenPathsArePassedAsReadOnlyFile(t *testing.T) {
	directory := t.TempDir()
	paths := []string{"/w/secret.txt", "/w/dir\nwith newline"}
	filename := filepath.Join(directory, "hidden-paths")
	if err := writeHiddenPaths(filename, paths); err != nil {
		t.Fatal(err)
	}
	contents, err := os.ReadFile(filename)
	if err != nil {
		t.Fatal(err)
	}
	var decoded []string
	if err := json.Unmarshal(contents, &decoded); err != nil || len(decoded) != 2 || decoded[1] != paths[1] {
		t.Fatalf("decoded = %q, %v", decoded, err)
	}
	if info, err := os.Stat(filename); err != nil || info.Mode().Perm() != 0o444 {
		t.Fatalf("mode = %v, %v", info, err)
	}

	mount := quoteMount("type=bind", "source="+directory+"/hidden-paths", "target=/etc/aicontainer/hidden-paths", "readonly")
	s := &session{plan: &Plan{Workdir: "/w", Image: "image", Command: "bash", HiddenPaths: paths}, runtimeDir: directory, network: "n"}
	if !strings.Contains(strings.Join(s.runArguments(), "\n"), mount) {
		t.Fatalf("hidden paths are not mounted: %q", s.runArguments())
	}
	s.plan.HiddenPaths = nil
	if strings.Contains(strings.Join(s.runArguments(), "\n"), "/etc/aicontainer/hidden-paths") {
		t.Fatalf("empty hidden paths should not be mounted: %q", s.runArguments())
	}
}

func TestIgnoredPathsAreRecordedInOrder(t *testing.T) {
	directory := t.TempDir()
	for _, name := range []string{"b.txt", "a"} {
		target := filepath.Join(directory, name)
		if name == "a" {
			if err := os.Mkdir(target, 0o755); err != nil {
				t.Fatal(err)
			}
		} else if err := os.WriteFile(target, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	state := newMountState(directory)
	state.addIgnoreEntry(newIgnoreEntry(filepath.Join(directory, "b.txt"), "/w/b.txt"))
	state.addIgnoreEntry(newIgnoreEntry(filepath.Join(directory, "a"), "/w/a"))
	state.addIgnoreEntry(newIgnoreEntry(filepath.Join(directory, "b.txt"), "/w/b.txt"))
	state.addIgnoreEntry(newIgnoreEntry(filepath.Join(directory, "missing"), "/w/missing"))
	if got := strings.Join(state.ignorePathsOrder, ","); got != "/w/b.txt,/w/a" {
		t.Fatalf("ignorePathsOrder = %q", got)
	}
}

// makeScanTree は、枠の数より多い枝を持つディレクトリを作り、ディレクトリ数と .aiignore のパスを返す。
func makeScanTree(t *testing.T, base string) (int64, []string) {
	t.Helper()
	var directories int64
	var files []string
	for branch := 0; branch < scanConcurrency*2; branch++ {
		current := base
		for depth := 0; depth < 4; depth++ {
			current = filepath.Join(current, fmt.Sprintf("d%d", branch))
			if err := os.Mkdir(current, 0o755); err != nil {
				t.Fatal(err)
			}
			directories++
		}
		file := filepath.Join(current, ".aiignore")
		if err := os.WriteFile(file, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}
	sort.Strings(files)
	return directories, files
}

func TestScanGroupFindsEveryFileInEveryMount(t *testing.T) {
	var scans []*directoryScan
	var expectedFiles [][]string
	var total int64
	// マウント数も枠の数より多くし、枠の待ち合わせで止まらないことを確かめる。
	for index := 0; index < scanConcurrency+4; index++ {
		base := t.TempDir()
		directories, files := makeScanTree(t, base)
		// 先頭の枝を探索から外す。
		pruned := filepath.Join(base, "d0")
		var visible []string
		for _, file := range files {
			if !strings.HasPrefix(file, pruned+"/") {
				visible = append(visible, file)
			}
		}
		total += directories - 4
		expectedFiles = append(expectedFiles, visible)
		scans = append(scans, &directoryScan{base: base, prune: map[string]bool{pruned: true}})
	}
	group := newScanGroup(scans)
	if failed := group.run(false); failed != nil {
		t.Fatalf("scan failed: %s: %v", failed.base, failed.err)
	}
	if got := group.totalScanned(); got != total {
		t.Fatalf("totalScanned = %d, want %d", got, total)
	}
	for index, scan := range scans {
		sort.Strings(scan.found)
		if !slices.Equal(scan.found, expectedFiles[index]) {
			t.Fatalf("found[%d] = %q, want %q", index, scan.found, expectedFiles[index])
		}
		if !scan.finished.Load() {
			t.Fatalf("scan %d is not finished", index)
		}
	}
}

// 1つのマウントに大半のディレクトリが偏っていても、すべてのワーカーが同時に読むことを確かめる。
func TestScanGroupUsesEveryWorkerForOneMount(t *testing.T) {
	small, large := t.TempDir(), t.TempDir()
	makeScanTree(t, large)
	group := newScanGroup([]*directoryScan{{base: small}, {base: large}})
	var reading atomic.Int64
	full := make(chan struct{})
	group.readDirectory = func(directory string) ([]os.DirEntry, error) {
		// 枝の中の読み取りは、上限の数がそろうまで終わらせない。
		if directory != small && directory != large {
			if reading.Add(1) == scanConcurrency {
				close(full)
			}
			select {
			case <-full:
			case <-time.After(10 * time.Second):
				return nil, fmt.Errorf("同時に読んだのは %d 件だけ", reading.Load())
			}
		}
		return os.ReadDir(directory)
	}
	if failed := group.run(false); failed != nil {
		t.Fatal(failed.err)
	}
}

// 残り時間の見積もりに全マウントの速度が要るため、数の多いマウントがあっても、どのマウントも早くから読むことを確かめる。
func TestScanGroupReadsMountsInTurn(t *testing.T) {
	var scans []*directoryScan
	for range 3 {
		base := t.TempDir()
		makeScanTree(t, base)
		scans = append(scans, &directoryScan{base: base})
	}
	group := newScanGroup(scans)
	var order []string
	group.readDirectory = func(directory string) ([]os.DirEntry, error) {
		order = append(order, directory)
		return os.ReadDir(directory)
	}
	group.work()
	for index, directory := range order[:3*len(scans)] {
		if base := scans[index%len(scans)].base; directory != base && !strings.HasPrefix(directory, base+"/") {
			t.Fatalf("order[%d] = %q, want a directory in %q", index, directory, base)
		}
	}
	for index, scan := range scans {
		if !scan.finished.Load() || scan.readTime.Load() <= 0 {
			t.Fatalf("scan %d: finished = %t, readTime = %d", index, scan.finished.Load(), scan.readTime.Load())
		}
	}
}

func TestScanGroupReportsFailedMount(t *testing.T) {
	valid := t.TempDir()
	makeScanTree(t, valid)
	missing := filepath.Join(t.TempDir(), "missing")
	group := newScanGroup([]*directoryScan{{base: valid}, {base: missing}})
	if failed := group.run(false); failed == nil || failed.base != missing {
		t.Fatalf("failed = %+v", failed)
	}
}

func TestProgressStatusSumsAllMounts(t *testing.T) {
	newScan := func(scanned, expected int64, finished bool) *directoryScan {
		scan := &directoryScan{expected: expected}
		scan.scanned.Store(scanned)
		scan.readTime.Store(scanned * int64(time.Millisecond))
		scan.finished.Store(finished)
		return scan
	}
	// withReadTime は、1件あたりの読み取り時間を変える。
	withReadTime := func(scan *directoryScan, perDirectory time.Duration) *directoryScan {
		scan.readTime.Store(scan.scanned.Load() * int64(perDirectory))
		return scan
	}
	for _, test := range []struct {
		name    string
		scans   []*directoryScan
		elapsed time.Duration
		want    string
	}{
		{"終わったマウントは実際の件数で数える", []*directoryScan{newScan(100, 500, true), newScan(100, 700, false)}, 10 * time.Second,
			"マウント 1/2 完了 合計 200/800 ディレクトリ (25%) 経過 10秒 残り 約 30秒"},
		{"前回を超えたマウントは残りに数えない", []*directoryScan{newScan(90, 50, false), newScan(10, 110, false)}, 10 * time.Second,
			"マウント 0/2 完了 合計 100/200 ディレクトリ (50%) 経過 10秒 残り 約 10秒"},
		{"開始直後は見積もらない", []*directoryScan{newScan(0, 100, false)}, time.Second,
			"マウント 0/1 完了 合計 0/100 ディレクトリ (0%) 経過 1秒 残り 計算中"},
		{"初回のマウントが探索中", []*directoryScan{newScan(10, 20, false), newScan(5, unknownScanCount, false)}, 10 * time.Second,
			"マウント 0/2 完了 合計 15 ディレクトリ 経過 10秒（初回のマウントがあるため残り時間は不明）"},
		{"初回のマウントが終われば見積もる", []*directoryScan{newScan(10, 20, false), newScan(10, unknownScanCount, true)}, 10 * time.Second,
			"マウント 1/2 完了 合計 20/30 ディレクトリ (66%) 経過 10秒 残り 約 5秒"},
		// 64件並列で10秒読み、遅い側に 20ms * 30000件、速い側に 2ms * 2000件を費やした状態。残りは速い側の 2ms * 90000件。
		{"遅いマウントの速度を速いマウントの残りに当てはめない", []*directoryScan{
			withReadTime(newScan(30000, 30000, true), 20*time.Millisecond), withReadTime(newScan(2000, 92000, false), 2*time.Millisecond)}, 10 * time.Second,
			"マウント 1/2 完了 合計 32000/122000 ディレクトリ (26%) 経過 10秒 残り 約 3秒"},
		{"速いマウントの速度を遅いマウントの残りに当てはめない", []*directoryScan{
			withReadTime(newScan(90000, 90000, true), time.Millisecond), withReadTime(newScan(1000, 11000, false), 10*time.Millisecond)}, 10 * time.Second,
			"マウント 1/2 完了 合計 91000/101000 ディレクトリ (90%) 経過 10秒 残り 約 10秒"},
		{"速度の分からないマウントが残っていれば見積もらない", []*directoryScan{newScan(10, 20, false), newScan(0, 10, false)}, 10 * time.Second,
			"マウント 0/2 完了 合計 10/30 ディレクトリ (33%) 経過 10秒 残り 計算中"},
		{"すべて前回の件数以上", []*directoryScan{newScan(30, 20, false)}, 10 * time.Second,
			"マウント 0/1 完了 合計 30 ディレクトリ（前回の件数に達しました）経過 10秒"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := newScanGroup(test.scans).progressStatus(test.elapsed); got != test.want {
				t.Fatalf("progressStatus = %q, want %q", got, test.want)
			}
		})
	}
}

func TestReadScanCountRejectsBrokenRecords(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	if got := readScanCount("/work"); got != unknownScanCount {
		t.Fatalf("missing record = %d", got)
	}
	for _, count := range []int64{0, 42, maxScanCount} {
		writeScanCount("/work", count)
		if got := readScanCount("/work"); got != count {
			t.Fatalf("readScanCount = %d, want %d", got, count)
		}
	}
	for _, contents := range []string{"", "x", "-1", "1000000001", "9223372036854775807", "99999999999999999999"} {
		if err := os.WriteFile(scanCountFile("/work"), []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := readScanCount("/work"); got != unknownScanCount {
			t.Fatalf("readScanCount(%q) = %d", contents, got)
		}
	}
}
