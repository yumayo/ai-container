package main

import (
	"crypto/rand"
	"errors"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

// errAborted は、理由をログに出し終えた中止を表す。呼び出し元は追加のメッセージを出さない。
var errAborted = errors.New("aborted")

// quoteMount は Docker の --mount に渡す CSV のフィールドを組み立てる。
// カンマ・引用符・改行を含むフィールドは二重引用符で囲む。
func quoteMount(fields ...string) string {
	quoted := make([]string, 0, len(fields))
	for _, field := range fields {
		if strings.ContainsAny(field, ",\"\n\r") {
			field = `"` + strings.ReplaceAll(field, `"`, `""`) + `"`
		}
		quoted = append(quoted, field)
	}
	return strings.Join(quoted, ",")
}

// shellQuote は、値を Bash の単一引用符で囲む。
func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// cleanAbsolutePath は、絶対パスを Docker と同じく字句的に正規化する（.. は1つ上の要素を取り除く）。
// マウント先の比較に使い、書き方が違うだけの同じパスを同一として扱う。
func cleanAbsolutePath(value string) string {
	return path.Clean("/" + strings.TrimPrefix(value, "/"))
}

// cleanRelativePath は、スラッシュ区切りのパスを字句的に正規化する（空要素と . を除き、末尾の / を取る）。
// .. を含むパスはシンボリックリンクを解決しないと位置が決まらないため、false を返す。
func cleanRelativePath(value string) (string, bool) {
	var parts []string
	for _, part := range strings.Split(value, "/") {
		switch part {
		case "", ".":
			continue
		case "..":
			return "", false
		}
		parts = append(parts, part)
	}
	return strings.Join(parts, "/"), true
}

// parentPath は、Bash の ${value%/*} と同じく最後の / より前を返す。/ がなければそのまま返す。
func parentPath(value string) string {
	if index := strings.LastIndex(value, "/"); index >= 0 {
		return value[:index]
	}
	return value
}

func baseName(value string) string {
	return value[strings.LastIndex(value, "/")+1:]
}

func isDirectory(name string) bool {
	info, err := os.Stat(name)
	return err == nil && info.IsDir()
}

func isRegularFile(name string) bool {
	info, err := os.Stat(name)
	return err == nil && info.Mode().IsRegular()
}

func isSymlink(name string) bool {
	info, err := os.Lstat(name)
	return err == nil && info.Mode()&os.ModeSymlink != 0
}

// existsOrSymlink は、壊れたシンボリックリンクも含めて何かが置かれているかを返す。
func existsOrSymlink(name string) bool {
	_, err := os.Lstat(name)
	return err == nil
}

const randomAlphabet = "abcdefghijklmnopqrstuvwxyz0123456789"

// randomSuffix は、コンテナ名・ネットワーク名に付ける小文字英数字10文字のランダム値を返す。
func randomSuffix() (string, error) {
	buffer := make([]byte, 10)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	for index, value := range buffer {
		// 256 は 36 で割り切れないが、名前の衝突回避に使うだけなので偏りは問題にしない。
		buffer[index] = randomAlphabet[int(value)%len(randomAlphabet)]
	}
	return string(buffer), nil
}

var upperRunBeforeWord = regexp.MustCompile(`([A-Z]+)([A-Z][a-z])`)
var lowerBeforeUpper = regexp.MustCompile(`([a-z0-9])([A-Z])`)

// directorySlug は、名前を Docker で使える ASCII のケバブケースに変換する。
// 英数字以外の連続はハイフン1つにまとめ、先頭・末尾のハイフンを除く。
func directorySlug(name string) string {
	var builder strings.Builder
	previousHyphen := false
	for index := 0; index < len(name); index++ {
		value := name[index]
		if value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' || value >= '0' && value <= '9' {
			builder.WriteByte(value)
			previousHyphen = false
		} else if !previousHyphen {
			builder.WriteByte('-')
			previousHyphen = true
		}
	}
	slug := builder.String()
	slug = upperRunBeforeWord.ReplaceAllString(slug, "${1}-${2}")
	slug = lowerBeforeUpper.ReplaceAllString(slug, "${1}-${2}")
	slug = strings.TrimPrefix(slug, "-")
	slug = strings.TrimSuffix(slug, "-")
	return strings.ToLower(slug)
}

// trimSpace は、Bash の [[:space:]] と同じ ASCII の空白を前後から取り除く。
func trimSpace(value string) string {
	return strings.Trim(value, " \t\n\v\f\r")
}

func trimRightSpace(value string) string {
	return strings.TrimRight(value, " \t\n\v\f\r")
}

// unquote は、値全体を囲む1組の二重引用符または単一引用符を外す。
func unquote(value string) string {
	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
		return value[1 : len(value)-1]
	}
	return value
}

// realPath は、realpath と同じくシンボリックリンクを解決した絶対パスを返す。
func realPath(name string) (string, error) {
	resolved, err := filepath.EvalSymlinks(name)
	if err != nil {
		return "", err
	}
	return filepath.Abs(resolved)
}
