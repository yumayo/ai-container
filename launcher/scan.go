package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// scanConcurrency は、同時に読み取るディレクトリ数の上限。
// Windows 側のファイルのように1回の読み取りが遅い場所では、CPU 数より多く並べるほど速い。
const scanConcurrency = 16

// unknownScanCount は、前回のディレクトリ数の記録がないことを表す。
const unknownScanCount = -1

// maxScanCount を超える記録は壊れているとみなし、全マウントの合計をあふれさせない。
const maxScanCount = 1_000_000_000

// directoryScan は、1つのマウント元の配下にある .aiignore を探す。
// 非表示にしたディレクトリ（prune）の中と、シンボリックリンクの先はたどらない。
type directoryScan struct {
	base string
	// prune は探索中に複数の goroutine から読むため、探索の開始後は変更しない。
	prune map[string]bool
	// expected は、前回の探索で確認したディレクトリ数。初回は unknownScanCount。
	expected int64

	scanned  atomic.Int64
	finished atomic.Bool
	children sync.WaitGroup

	mutex sync.Mutex
	found []string
	err   error
}

// scanGroup は、全マウントの探索で同時実行数の上限と進捗を共有する。
// 先に終わったマウントの分の枠を残りのマウントに回すため、全体の速度から残り時間を見積もれる。
type scanGroup struct {
	scans   []*directoryScan
	slots   chan struct{}
	failed  atomic.Bool
	current atomic.Pointer[string]
}

func newScanGroup(scans []*directoryScan) *scanGroup {
	return &scanGroup{scans: scans, slots: make(chan struct{}, scanConcurrency)}
}

// walk は、呼び出し元が確保した枠の中でディレクトリをたどる。
// 枠が空いていれば子ディレクトリを並列に、なければ自分で順にたどる。枠を待たないためデッドロックしない。
func (group *scanGroup) walk(scan *directoryScan, directory string) {
	// 1か所でも失敗すれば起動を中止するため、残りは読まない。
	if group.failed.Load() {
		return
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		scan.mutex.Lock()
		if scan.err == nil {
			scan.err = err
		}
		scan.mutex.Unlock()
		group.failed.Store(true)
		return
	}
	for _, entry := range entries {
		child := strings.TrimSuffix(directory, "/") + "/" + entry.Name()
		if scan.prune[child] {
			continue
		}
		if entry.IsDir() {
			scan.scanned.Add(1)
			group.current.Store(&child)
			select {
			case group.slots <- struct{}{}:
				scan.children.Add(1)
				go func() {
					defer scan.children.Done()
					defer func() { <-group.slots }()
					group.walk(scan, child)
				}()
			default:
				group.walk(scan, child)
			}
			continue
		}
		if entry.Name() == ".aiignore" {
			scan.mutex.Lock()
			scan.found = append(scan.found, child)
			scan.mutex.Unlock()
		}
	}
}

// run は、すべてのマウントを並列に探索し、終わるまで進捗を表示する。
// 最後まで確認できなかったマウントがあれば、記載順で最初のものを返す。
func (group *scanGroup) run(showProgress bool) *directoryScan {
	started := time.Now()
	var roots sync.WaitGroup
	for _, scan := range group.scans {
		roots.Add(1)
		go func() {
			defer roots.Done()
			group.slots <- struct{}{}
			group.walk(scan, scan.base)
			<-group.slots
			scan.children.Wait()
			scan.finished.Store(true)
		}()
	}
	if showProgress {
		done := make(chan struct{})
		go func() {
			roots.Wait()
			close(done)
		}()
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for running := true; running; {
			select {
			case <-done:
				running = false
			case <-ticker.C:
				group.showProgress(time.Since(started))
			}
		}
		fmt.Fprint(logOutput, "\r\033[K")
	} else {
		roots.Wait()
	}
	for _, scan := range group.scans {
		if scan.err != nil {
			return scan
		}
	}
	return nil
}

func (group *scanGroup) totalScanned() int64 {
	var total int64
	for _, scan := range group.scans {
		total += scan.scanned.Load()
	}
	return total
}

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// showProgress は、全マウントを合計した探索の進捗を端末の最後の行に上書きで表示する。
func (group *scanGroup) showProgress(elapsed time.Duration) {
	spin := spinnerFrames[(elapsed.Milliseconds()/100)%int64(len(spinnerFrames))]
	current := ""
	if path := group.current.Load(); path != nil {
		current = *path
	}
	// 自動折り返しを止め、端末幅を超えた分は切り捨てて1行に収める。
	fmt.Fprintf(logOutput, "\r\033[?7l%s%s%s%s 探索中: %s  %s\033[K\033[?7h",
		detailIndent, colorCyan, spin, colorReset, group.progressStatus(elapsed), sanitize(current))
}

// progressStatus は、終わったマウントの数と、全マウント合計のディレクトリ数・残り時間を文にする。
// 残りは、探索中の各マウントの前回のディレクトリ数から見積もる。
func (group *scanGroup) progressStatus(elapsed time.Duration) string {
	var scanned, remaining int64
	finished := 0
	unknown := false
	for _, scan := range group.scans {
		// 件数より先に完了を読み、完了と判定した件数が確定値になるようにする。
		done := scan.finished.Load()
		count := scan.scanned.Load()
		scanned += count
		switch {
		case done:
			finished++
		case scan.expected == unknownScanCount:
			unknown = true
		case scan.expected > count:
			remaining += scan.expected - count
		}
	}
	mounts := fmt.Sprintf("マウント %d/%d 完了", finished, len(group.scans))
	elapsedText := formatSeconds(int64(elapsed / time.Second))
	switch {
	case unknown:
		return fmt.Sprintf("%s 合計 %d ディレクトリ 経過 %s（初回のマウントがあるため残り時間は不明）", mounts, scanned, elapsedText)
	case remaining == 0:
		return fmt.Sprintf("%s 合計 %d ディレクトリ（前回の件数に達しました）経過 %s", mounts, scanned, elapsedText)
	}
	total := scanned + remaining
	estimate := "計算中"
	// 探索の初めは速度が安定しないため、少し経ってから見積もる。
	if elapsed >= 2*time.Second && scanned > 0 {
		estimate = "約 " + formatSeconds(elapsed.Milliseconds()*remaining/scanned/1000)
	}
	return fmt.Sprintf("%s 合計 %d/%d ディレクトリ (%d%%) 経過 %s 残り %s",
		mounts, scanned, total, scanned*100/total, elapsedText, estimate)
}

// readScanCount は、前回の探索で確認したディレクトリ数を返す。なければ、または壊れていれば unknownScanCount を返す。
func readScanCount(base string) int64 {
	countFile := scanCountFile(base)
	if countFile == "" {
		return unknownScanCount
	}
	contents, err := os.ReadFile(countFile)
	if err != nil {
		return unknownScanCount
	}
	count, err := strconv.ParseInt(strings.TrimSpace(string(contents)), 10, 64)
	if err != nil || count < 0 || count > maxScanCount {
		return unknownScanCount
	}
	return count
}

// writeScanCount は、次回の残り時間の目安にするディレクトリ数を保存する。保存できなくても起動は続ける。
func writeScanCount(base string, count int64) {
	countFile := scanCountFile(base)
	if countFile == "" {
		return
	}
	if os.MkdirAll(parentPath(countFile), 0o755) == nil {
		_ = os.WriteFile(countFile, []byte(strconv.FormatInt(count, 10)+"\n"), 0o644)
	}
}
