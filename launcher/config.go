package main

import (
	"os"
	"regexp"
	"strconv"
	"strings"
)

// settings は .aicontainer の内容。複数行で指定できるキーは記載順に保持する。
type settings struct {
	values          map[string]string
	paths           []string
	envs            []string
	allowDNS        []string
	allowIPs        []string
	appendNetworks  []string
	proxyAllow      []string
	proxyContainers []string
}

var configLine = regexp.MustCompile(`^[[:space:]]*([a-zA-Z_][a-zA-Z0-9_-]*)[[:space:]]*=[[:space:]]*(.*)[[:space:]]*$`)
var dotenvLine = regexp.MustCompile(`^[[:space:]]*([a-zA-Z_][a-zA-Z0-9_]*)[[:space:]]*=[[:space:]]*(.*)[[:space:]]*$`)
var commentLine = regexp.MustCompile(`^[[:space:]]*#`)
var blankLine = regexp.MustCompile(`^[[:space:]]*$`)
var dnsNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)
var networkNamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
var ipv4RangePattern = regexp.MustCompile(`^(0|[1-9][0-9]{0,2})\.(0|[1-9][0-9]{0,2})\.(0|[1-9][0-9]{0,2})\.(0|[1-9][0-9]{0,2})(/(0|[1-9][0-9]?))?$`)

// configLines は、設定ファイルを行に分け、末尾の CR を除く。空行とコメント行は除く。
func configLines(contents string) []string {
	var lines []string
	for _, line := range strings.Split(contents, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" || commentLine.MatchString(line) || blankLine.MatchString(line) {
			continue
		}
		lines = append(lines, line)
	}
	return lines
}

// validIPv4Range は、IPv4アドレスまたはCIDR（0〜32）を検証する。先頭ゼロのある数値は許可しない。
func validIPv4Range(value string) bool {
	match := ipv4RangePattern.FindStringSubmatch(value)
	if match == nil {
		return false
	}
	for _, octet := range match[1:5] {
		if number, _ := strconv.Atoi(octet); number > 255 {
			return false
		}
	}
	if match[6] != "" {
		if prefix, _ := strconv.Atoi(match[6]); prefix > 32 {
			return false
		}
	}
	return true
}

// valueBeforeComment は、行末の # コメントと前後の空白、値を囲む引用符を取り除く。
func valueBeforeComment(value string) string {
	if index := strings.Index(value, "#"); index >= 0 {
		value = value[:index]
	}
	return unquote(trimSpace(value))
}

// logSetting は、読み込んだ設定を1行ずつ表示する。env の値は秘密情報を含みうるため名前だけを出す。
func logSetting(key, value string) {
	if key == "env" {
		if name, _, found := strings.Cut(value, "="); found {
			value = name + "（値は非表示）"
		} else {
			value += "（ホストの値を引き継ぎ）"
		}
	}
	logDetail("%s = %s", key, value)
}

// parseSettings は、ワークスペース直下の .aicontainer を読み込む。存在しなければ既定値を返す。
func parseSettings(workdir string) (*settings, error) {
	config := &settings{values: map[string]string{}}
	filename := workdir + "/.aicontainer"
	info, err := os.Stat(filename)
	if err == nil && info.IsDir() {
		logError(".aicontainer must be a file. Move settings out of the directory and into .aicontainer")
		return nil, errAborted
	}
	if err != nil || !info.Mode().IsRegular() {
		return config, nil
	}
	contents, err := os.ReadFile(filename)
	if err != nil {
		logError("設定ファイルを読めないため、起動を中止します: %s", filename)
		return nil, errAborted
	}

	logStep("設定ファイルを読み込みます: %s", filename)
	for _, line := range configLines(string(contents)) {
		match := configLine.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		key, value := match[1], unquote(match[2])
		switch key {
		case "path":
			config.paths = append(config.paths, value)
		case "env":
			config.envs = append(config.envs, value)
		case "allow-dns":
			// Dockerのコンテナ名・エイリアス・ドメイン名を1行に1つ指定する。
			value = trimRightSpace(value)
			if !dnsNamePattern.MatchString(value) || len(value) > 253 {
				logError("allow-dns に指定された名前が無効です: %s", value)
				return nil, errAborted
			}
			config.allowDNS = append(config.allowDNS, value)
		case "allow-ip":
			// 1行に1つのIPv4/CIDR。前後の空白、引用符、行末コメントを許容する。
			value = valueBeforeComment(value)
			if !validIPv4Range(value) {
				logError("allow-ip にはIPv4アドレスまたはCIDR（プレフィックス長0〜32）を1行に1つ指定してください: %s", value)
				return nil, errAborted
			}
			config.allowIPs = append(config.allowIPs, value)
		case "dns":
			logError("dns は allow-dns に変更されました。設定ファイル .aicontainer を更新してください。")
			return nil, errAborted
		case "codex_mode":
			value = valueBeforeComment(value)
			if value != "minimal" && value != "restricted" {
				logError("codex_mode は minimal または restricted を指定してください。")
				return nil, errAborted
			}
			config.values[key] = value
		case "append-network":
			value = unquote(trimRightSpace(value))
			if value == "" {
				continue
			}
			// 名前解決とネットワーク分離を保つため、ユーザー定義ネットワークだけを許可する。
			if !networkNamePattern.MatchString(value) || value == "bridge" || value == "host" || value == "none" {
				logError("append-network にはユーザー定義の Docker ネットワーク名を指定してください: %s", value)
				return nil, errAborted
			}
			duplicate := false
			for _, existing := range config.appendNetworks {
				duplicate = duplicate || existing == value
			}
			if duplicate {
				continue
			}
			config.appendNetworks = append(config.appendNetworks, value)
		case "network":
			logError("network は append-network に変更されました。設定ファイル .aicontainer を更新してください。")
			return nil, errAborted
		case "docker-proxy-name":
			logWarning("docker-proxy-name は廃止しました。docker-proxy-allow / docker-proxy-containers の指定で自動的に起動します。設定ファイル .aicontainer から削除してください。")
			continue
		case "docker-proxy-allow", "docker-proxy-containers":
			value = trimSpace(value)
			if value == "" {
				continue
			}
			if key == "docker-proxy-allow" {
				config.proxyAllow = append(config.proxyAllow, value)
			} else {
				config.proxyContainers = append(config.proxyContainers, value)
			}
		default:
			config.values[key] = value
		}
		logSetting(key, value)
	}
	return config, nil
}

// loadDotenv は、ワークスペースの .env を docker compose と同様に KEY=VALUE として読み込む。
// 値はこのプロセスと子プロセス（フック・docker）の環境変数にだけ設定し、呼び出し元のシェルには残さない。
func loadDotenv(workdir string) ([]string, error) {
	filename := workdir + "/.env"
	if !isRegularFile(filename) {
		return nil, nil
	}
	contents, err := os.ReadFile(filename)
	if err != nil {
		logError(".env を読めないため、起動を中止します: %s", filename)
		return nil, errAborted
	}
	logStep("環境変数を読み込みます: %s（値は非表示）", filename)
	var assignments []string
	for _, line := range configLines(string(contents)) {
		match := dotenvLine.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		key, value := match[1], unquote(match[2])
		if err := os.Setenv(key, value); err != nil {
			logError(".env の環境変数を設定できないため、起動を中止します: %s", key)
			return nil, errAborted
		}
		assignments = append(assignments, key+"="+value)
		logDetail("%s", key)
	}
	return assignments, nil
}
