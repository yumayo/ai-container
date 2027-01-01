package main

import (
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// scanConcurrency は、同時に読み取るディレクトリ数の上限。
// 読み取りの待ち時間が大半を占めるため、CPU 数より多く並べるほど速い。
const scanConcurrency = 64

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

	// scanned は、読み終えたディレクトリ数。マウント元自体は数えない。
	scanned atomic.Int64
	// readTime は、scanned に数えたディレクトリの読み取りにかかった時間の合計（ナノ秒）。
	readTime atomic.Int64
	finished atomic.Bool

	// 以下は scanGroup.mutex で保護する。
	// pending は、見つけたがまだ読み終えていないディレクトリ数。0 になれば探索が終わる。
	pending int
	// queue は、まだ読み始めていないディレクトリ。
	queue []string
	found []string
	err   error
}

// scanGroup は、全マウントの未読のディレクトリを、空いたワーカーからマウントを順に替えながら読む。
// マウントごとにディレクトリ数が違っても、残りがある限りすべてのワーカーが働く。
type scanGroup struct {
	scans   []*directoryScan
	current atomic.Pointer[string]
	// readDirectory は、テストで差し替える。
	readDirectory func(string) ([]os.DirEntry, error)

	mutex sync.Mutex
	// wake は、待ち行列への追加と探索の終わりを、待っているワーカーに知らせる。
	wake *sync.Cond
	// queued は、全マウントの queue の合計。
	queued int
	// next は、次に読むマウントの番号。
	next int
	// failed は、読めないディレクトリがあり、残りを読まずに終えることを表す。
	failed bool
	// reading は読み取り中、idle は待機中のワーカー数。
	reading int
	idle    int
}

func newScanGroup(scans []*directoryScan) *scanGroup {
	group := &scanGroup{scans: scans, readDirectory: os.ReadDir}
	group.wake = sync.NewCond(&group.mutex)
	for _, scan := range scans {
		scan.pending = 1
		scan.queue = []string{scan.base}
	}
	group.queued = len(scans)
	return group
}

// take は、次に読むディレクトリを取り出す。queued が 0 のときは呼ばない。
// マウントごとに読み取りの速さが違うため、順に替えて、どのマウントの速さも早いうちに測れるようにする。
func (group *scanGroup) take() (*directoryScan, string) {
	for len(group.scans[group.next].queue) == 0 {
		group.next = (group.next + 1) % len(group.scans)
	}
	scan := group.scans[group.next]
	group.next = (group.next + 1) % len(group.scans)
	// 後に見つけたものから読み、待ち行列が長くなりすぎないようにする。
	last := len(scan.queue) - 1
	directory := scan.queue[last]
	scan.queue[last] = ""
	scan.queue = scan.queue[:last]
	group.queued--
	return scan, directory
}

// work は、待ち行列が空になり、追加しうる読み取りもなくなるまでディレクトリを読む。
func (group *scanGroup) work() {
	group.mutex.Lock()
	defer group.mutex.Unlock()
	for {
		for group.queued == 0 {
			if group.reading == 0 {
				group.wake.Broadcast()
				return
			}
			group.idle++
			group.wake.Wait()
			group.idle--
		}
		scan, directory := group.take()
		group.reading++
		group.mutex.Unlock()

		started := time.Now()
		children, aiignoreFile, err := group.read(scan, directory)
		readTime := time.Since(started)

		group.mutex.Lock()
		group.reading--
		if err != nil {
			if scan.err == nil {
				scan.err = err
			}
			// 1か所でも失敗すれば起動を中止するため、残りは読まない。
			group.failed = true
			for _, other := range group.scans {
				other.queue = nil
			}
			group.queued = 0
		}
		if group.failed {
			continue
		}
		if aiignoreFile != "" {
			scan.found = append(scan.found, aiignoreFile)
		}
		if directory != scan.base {
			scan.readTime.Add(int64(readTime))
			scan.scanned.Add(1)
		}
		scan.pending += len(children) - 1
		if scan.pending == 0 {
			scan.finished.Store(true)
		}
		scan.queue = append(scan.queue, children...)
		group.queued += len(children)
		// 1件は自分で読むため、残りの分だけ起こす。
		for count := min(len(children)-1, group.idle); count > 0; count-- {
			group.wake.Signal()
		}
	}
}

// read は、1つのディレクトリを読み、続けて読む子ディレクトリと .aiignore のパス（なければ空）を返す。
func (group *scanGroup) read(scan *directoryScan, directory string) (children []string, aiignoreFile string, err error) {
	group.current.Store(&directory)
	entries, err := group.readDirectory(directory)
	if err != nil {
		return nil, "", err
	}
	prefix := strings.TrimSuffix(directory, "/") + "/"
	for _, entry := range entries {
		if !entry.IsDir() && entry.Name() != ".aiignore" {
			continue
		}
		child := prefix + entry.Name()
		if scan.prune[child] {
			continue
		}
		if entry.IsDir() {
			children = append(children, child)
		} else {
			aiignoreFile = child
		}
	}
	return children, aiignoreFile, nil
}

// run は、すべてのマウントを並列に探索し、終わるまで進捗を表示する。
// 最後まで確認できなかったマウントがあれば、記載順で最初のものを返す。
func (group *scanGroup) run(showProgress bool) *directoryScan {
	started := time.Now()
	var workers sync.WaitGroup
	for range scanConcurrency {
		workers.Add(1)
		go func() {
			defer workers.Done()
			group.work()
		}()
	}
	if showProgress {
		done := make(chan struct{})
		go func() {
			workers.Wait()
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
		workers.Wait()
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
// 残りの件数は、探索中の各マウントの前回のディレクトリ数から見積もる。
// 読み取りの速さはマウントごとに違うため、残り時間は件数の合計ではなく、マウントごとの1件あたりの時間から見積もる。
func (group *scanGroup) progressStatus(elapsed time.Duration) string {
	var scanned, remaining int64
	// readTime はこれまでの、remainingTime は残りの読み取り時間の、全ワーカーの合計（ナノ秒）。
	var readTime, remainingTime float64
	measured := true
	finished := 0
	unknown := false
	for _, scan := range group.scans {
		// 件数より先に完了を読み、完了と判定した件数が確定値になるようにする。
		done := scan.finished.Load()
		count := scan.scanned.Load()
		scanned += count
		scanTime := float64(scan.readTime.Load())
		readTime += scanTime
		switch {
		case done:
			finished++
		case scan.expected == unknownScanCount:
			unknown = true
		case scan.expected > count:
			remaining += scan.expected - count
			if count == 0 {
				measured = false
			} else {
				remainingTime += scanTime / float64(count) * float64(scan.expected-count)
			}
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
	if elapsed >= 2*time.Second && measured && readTime > 0 {
		// 実際の並列度（readTime / elapsed）がこの先も続くとみなす。
		estimate = "約 " + formatSeconds(int64(math.Round(elapsed.Seconds()*remainingTime/readTime)))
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
