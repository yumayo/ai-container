package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

// planVersion は、dump の出力と実行するバイナリの対応を確かめる版数。Plan の形を変えたら上げる。
const planVersion = 2

// planHeredocDelimiter は、dump の出力で計画を渡すヒアドキュメントの終端。base64 の文字と重ならない。
const planHeredocDelimiter = "AICONTAINER_PLAN"

// planFileDescriptor は、dump の出力から計画を受け取るファイル記述子。標準入力は AI コンテナに渡す。
const planFileDescriptor = 3

// Plan は、ホスト側の確認を終えた AI コンテナの起動内容。
// 通常の起動ではそのまま実行し、dump ではスクリプトに埋め込んで実行時に同じ内容で起動する。
// 実行のたびに変わるもの（ランダム値・専用ネットワーク・許可リストの一時ファイル）は実行時に決める。
type Plan struct {
	Version int `json:"version"`
	// Environ は、.env から読み込んだ KEY=VALUE。docker の接続先や -e NAME の引き継ぎに使う。
	Environ []string `json:"environ,omitempty"`
	// CheckNetworkSupport は、実行時に append-network に必要な Docker の版を確かめるか。
	CheckNetworkSupport bool `json:"check_network_support,omitempty"`

	ContainerNamePrefix string `json:"container_name_prefix"`
	ProxyNamePrefix     string `json:"proxy_name_prefix"`
	Proxy               bool   `json:"proxy,omitempty"`
	ProxyAllow          string `json:"proxy_allow,omitempty"`
	ProxyContainers     string `json:"proxy_containers,omitempty"`

	AppendNetworks []string `json:"append_networks,omitempty"`
	AllowDNS       []string `json:"allow_dns,omitempty"`
	AllowIPs       []string `json:"allow_ips,omitempty"`

	ConfigChecks []ConfigCheck `json:"config_checks,omitempty"`

	// HiddenPaths は、.aiignore などで隠したコンテナ内のパス。
	// コンテナ内で Git の変更から除外するため、読み取り専用のファイルで渡す。
	HiddenPaths []string `json:"hidden_paths,omitempty"`

	Workdir string `json:"workdir"`
	// Env は docker run の -e に渡す値、Options はその他のオプション、Mounts は --mount に渡す値（いずれも記載順）。
	Env     []string `json:"env,omitempty"`
	Options []string `json:"options,omitempty"`
	Mounts  []string `json:"mounts,omitempty"`
	Image   string   `json:"image"`
	// Command は、コンテナ内の bash -ci に渡すコマンド。
	Command string `json:"command"`
}

// dumpScript は、計画を埋め込んだ Bash スクリプトを返す。
// サブシェルで囲み、eval で実行しても呼び出し元のシェルを終了させない。
func dumpScript(executable string, plan *Plan) (string, error) {
	encoded, err := json.Marshal(plan)
	if err != nil {
		return "", err
	}
	text := base64.StdEncoding.EncodeToString(encoded)
	var script strings.Builder
	script.WriteString("(\n")
	fmt.Fprintf(&script, "%s __run-plan %d<<'%s'\n", shellQuote(executable), planFileDescriptor, planHeredocDelimiter)
	for len(text) > 76 {
		script.WriteString(text[:76] + "\n")
		text = text[76:]
	}
	script.WriteString(text + "\n")
	script.WriteString(planHeredocDelimiter + "\n)\n")
	return script.String(), nil
}

// readPlan は、dump の出力から渡された計画を読み込む。
func readPlan(reader io.Reader) (*Plan, error) {
	contents, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	compact := bytes.Join(bytes.Fields(contents), nil)
	decoded := make([]byte, base64.StdEncoding.DecodedLen(len(compact)))
	length, err := base64.StdEncoding.Decode(decoded, compact)
	if err != nil {
		return nil, err
	}
	plan := &Plan{}
	if err := json.Unmarshal(decoded[:length], plan); err != nil {
		return nil, err
	}
	return plan, nil
}
