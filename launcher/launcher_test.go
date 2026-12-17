package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	state.addIgnoreEntry(filepath.Join(directory, "b.txt"), "/w/b.txt")
	state.addIgnoreEntry(filepath.Join(directory, "a"), "/w/a")
	state.addIgnoreEntry(filepath.Join(directory, "b.txt"), "/w/b.txt")
	state.addIgnoreEntry(filepath.Join(directory, "missing"), "/w/missing")
	if got := strings.Join(state.ignorePathsOrder, ","); got != "/w/b.txt,/w/a" {
		t.Fatalf("ignorePathsOrder = %q", got)
	}
}
