""".aicontainerのDNS・IP許可・ネットワーク分離・プロキシ設定を、Dockerを起動せずに検証する。"""

import csv
import json
import os
import shutil
import socket
from datetime import datetime, timedelta, timezone
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest


LAUNCHER = Path(__file__).resolve().parents[1] / ".bash_ai_container"
# .bash_ai_container は Go でビルドした実行ファイル（launcher/）を呼び出す。
# AICONTAINER_BIN の指定があればそれを、Go があればソースから一時ディレクトリにビルドしたものを、
# どちらもなければ bash install.sh launcher で配置したものを使う。
LAUNCHER_SOURCE = Path(__file__).resolve().parents[1] / "launcher"
BINARY = None
_BUILD_DIRECTORY = None


def setUpModule():
    global BINARY, _BUILD_DIRECTORY
    if os.environ.get("AICONTAINER_BIN"):
        BINARY = Path(os.environ["AICONTAINER_BIN"])
    elif shutil.which("go"):
        _BUILD_DIRECTORY = tempfile.TemporaryDirectory(prefix="aicontainer-launcher ")
        BINARY = Path(_BUILD_DIRECTORY.name) / "aicontainer"
        result = subprocess.run(["go", "build", "-trimpath", "-o", str(BINARY), "."], cwd=LAUNCHER_SOURCE,
                                env=dict(os.environ, CGO_ENABLED="0", GOTOOLCHAIN="local", GOPROXY="off",
                                         GOWORK="off", GOFLAGS="-mod=mod"),
                                text=True, capture_output=True, timeout=300)
        if result.returncode != 0:
            raise AssertionError(result.stdout + result.stderr)
    else:
        BINARY = (Path(os.environ.get("XDG_DATA_HOME") or Path.home() / ".local" / "share")
                  / "yumayo" / "aicontainer" / "bin" / "aicontainer")
    if not os.access(BINARY, os.X_OK):
        raise unittest.SkipTest(f"aicontainer の実行ファイルがありません: {BINARY}"
                                "（Go を導入するか、bash install.sh launcher を実行するか、AICONTAINER_BIN を指定してください）")


def tearDownModule():
    if _BUILD_DIRECTORY is not None:
        _BUILD_DIRECTORY.cleanup()


class DnsConfigTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="aicontainer test ")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.config = self.root / ".aicontainer"
        self.calls = self.root / "docker-calls.json"
        mock = self.root / "docker"
        mock.write_text(f"#!{sys.executable}\n" + '''
import json
import os
from pathlib import Path
import sys

root = Path(os.environ["DNS_CONFIG_TEST_DIR"])
args = sys.argv[1:]
with (root / "docker-events.jsonl").open("a") as events:
    events.write(json.dumps(args) + "\\n")
if args[0] == "version":
    if os.environ.get("TEST_DOCKER_VERSION_FAIL"):
        print("Cannot connect to the Docker daemon", file=sys.stderr)
        sys.exit(1)
    api = os.environ.get("DOCKER_API_VERSION", "1.48")
    print(os.environ.get("TEST_DOCKER_VERSION", "28.0.0|28.0.0|" + api))
    sys.exit(0)
network_state = root / "networks.json"
networks = json.loads(network_state.read_text()) if network_state.exists() else []
details_file = root / "network-details.json"
network_details = json.loads(details_file.read_text()) if details_file.exists() else {}
if args[:3] == ["network", "ls", "-q"]:
    assert args[3] == "--filter" and args[4].startswith("name=^") and args[4].endswith("$")
    if args[4][6:-1] in networks:
        print("network-id")
    sys.exit(0)
proxies_file = root / "proxies.json"
proxies = json.loads(proxies_file.read_text()) if proxies_file.exists() else {}
if args[:2] == ["ps", "-aq"] and args[2:] == ["--no-trunc", "--filter", "label=io.yumayo.aicontainer.proxy-network"]:
    print("\\n".join(proxies))
    sys.exit(0)
if args[0] == "inspect" and args[-1] in proxies:
    assert args[1] == "--format"
    name, network = proxies[args[-1]]
    print(f"/{name}|{network}")
    sys.exit(0)
if args[:2] == ["network", "ls"]:
    assert args[2:] == ["--no-trunc", "--filter", "name=^yumayo-ai-", "--format", "{{.ID}}"]
    if os.environ.get("TEST_NETWORK_LIST_FAIL"):
        sys.exit(1)
    for network_id, details in network_details.items():
        if details["name"] in networks and details["name"].startswith("yumayo-ai-"):
            print(network_id)
    sys.exit(0)
if args[:2] == ["network", "create"]:
    failure = os.environ.get("TEST_NETWORK_CREATE_FAIL")
    if (failure in ("1", args[-1]) or
            args[-1] == os.environ.get("TEST_EXISTING_NETWORK") or
            args[-1] in networks):
        sys.exit(1)
    networks.append(args[-1])
    network_state.write_text(json.dumps(networks))
    sys.exit(0)
if args[:2] == ["network", "inspect"]:
    if "--format" in args:
        details = network_details.get(args[-1])
        if details is None or os.environ.get("TEST_NETWORK_INSPECT_FAIL"):
            sys.exit(1)
        assert "{{json .Created}}" in args[args.index("--format") + 1]
        print("|".join(json.dumps(details[field]) if field == "created" else str(details[field]) for field in
                       ("name", "driver", "icc", "endpoints", "created", "label")))
        sys.exit(0)
    exists = args[-1] == os.environ.get("TEST_EXISTING_NETWORK") or args[-1] in networks
    sys.exit(0 if exists else 1)
if args[:2] == ["network", "rm"]:
    details = network_details.get(args[-1])
    if details and (details["endpoints"] or details["references"] or
                    os.environ.get("TEST_NETWORK_REMOVE_FAIL")):
        print("network has active endpoints", file=sys.stderr)
        sys.exit(1)
    networks.remove(details["name"] if details else args[-1])
    network_state.write_text(json.dumps(networks))
    sys.exit(0)
if args[:2] == ["ps", "-aq"]:
    assert args[2] == "--filter" and args[3].startswith("network=")
    if os.environ.get("TEST_NETWORK_PS_FAIL"):
        sys.exit(1)
    details = network_details[args[3].removeprefix("network=")]
    print("\\n".join(details["references"]))
    sys.exit(0)
if args[0] in ("ps", "rm", "volume", "exec", "stop"):
    sys.exit(0)
if args[0] != "run":
    raise AssertionError(args)
record = {"args": args}
if args[:2] == ["run", "-d"]:
    (root / "proxy-calls.json").write_text(json.dumps(record))
    sys.exit(0)
attached_networks = []
for index, arg in enumerate(args):
    if arg == "--network":
        network = args[index + 1]
        if network.startswith("name="):
            network = network.split(",")[0].removeprefix("name=")
            # 実際のDocker CLIは、name=...形式の名前を小文字に変換してAPIへ渡す。
            network = network.lower()
        assert network == os.environ.get("TEST_EXISTING_NETWORK") or network in networks
        assert network not in attached_networks
        attached_networks.append(network)
record["networks"] = attached_networks
for option in args:
    if "target=/etc/aicontainer/dns" in option:
        fields = dict(part.split("=", 1) for part in option.split(",") if "=" in part)
        snapshot = Path(fields["source"])
        record["snapshot"] = str(snapshot)
        record["names"] = snapshot.read_text().splitlines()
        record["readonly"] = "readonly" in option.split(",")
        # 元の設定を書き換えても、起動時のコピーは変わらないことを確認する。
        if os.environ.get("DNS_CONFIG_TEST_MUTATE"):
            (root / ".aicontainer").write_text("allow-dns=unexpected.example\\n")
            record["names_after_edit"] = snapshot.read_text().splitlines()
    if "target=/etc/aicontainer/ips" in option:
        fields = dict(part.split("=", 1) for part in option.split(",") if "=" in part)
        snapshot = Path(fields["source"])
        record["ip_snapshot"] = str(snapshot)
        record["ips"] = snapshot.read_text().splitlines()
        record["ip_readonly"] = "readonly" in option.split(",")
        record["ip_mode"] = snapshot.stat().st_mode & 0o777
        if os.environ.get("DNS_CONFIG_TEST_MUTATE"):
            (root / ".aicontainer").write_text("allow-ip=0.0.0.0/0\\n")
            record["ips_after_edit"] = snapshot.read_text().splitlines()
(root / "docker-calls.json").write_text(json.dumps(record))
sys.exit(int(os.environ.get("DNS_CONFIG_TEST_EXIT", "0")))
''')
        mock.chmod(0o755)
        self.env = dict(os.environ, DNS_CONFIG_TEST_DIR=str(self.root),
                        XDG_CACHE_HOME=str(self.root / "cache"), AICONTAINER_BIN=str(BINARY),
                        OPENAI_API_KEY="", PATH=str(self.root) + os.pathsep + os.environ["PATH"])
        self.env.pop("DOCKER_API_VERSION", None)
        self.env.pop("AICONTAINER_EVENT_SOCKET", None)
        self.env.pop("AICONTAINER_LAUNCH_PROFILE", None)
        self.env.pop("AICONTAINER_LAUNCH_PROFILE_RUNNER", None)

    def run_launcher(self, *args):
        return subprocess.run(["bash", "-c", 'source "$1"; aicontainer "${@:2}"',
                               "test", str(LAUNCHER), *args], cwd=self.root, env=self.env,
                              text=True, capture_output=True)

    def docker_events(self):
        return [json.loads(line) for line in (self.root / "docker-events.jsonl").read_text().splitlines()]

    def test_event_socket_is_automatically_mounted_without_config_entries(self):
        name = self.root / 'events 日本語, "quote".sock'
        with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as channel:
            channel.bind(str(name))
            self.env["AICONTAINER_EVENT_SOCKET"] = str(name)
            # A stale config must not replace the automatically selected socket.
            self.config.write_text("env=AICONTAINER_EVENT_SOCKET=/missing\n")
            for command in (("codex",), ("bash",), ("dump", "codex")):
                result = self.run_launcher(*command)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                if command[0] == "dump":
                    result = subprocess.run(["bash"], input=result.stdout[result.stdout.index("(\n"):],
                                            cwd=self.root, env=self.env, text=True, capture_output=True)
                    self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                args = json.loads(self.calls.read_text())["args"]
                mounts = [next(csv.reader([args[index + 1]], strict=True))
                          for index, arg in enumerate(args) if arg == "--mount"]
                self.assertIn(["type=bind", "source=" + str(name), "target=/tmp/aicontainer-events.sock", "readonly"], mounts)
                values = [args[index + 1] for index, arg in enumerate(args) if arg == "-e"]
                self.assertEqual([value for value in values if value.startswith("AICONTAINER_EVENT_SOCKET=")][-1],
                                 "AICONTAINER_EVENT_SOCKET=/tmp/aicontainer-events.sock")
                self.assertFalse(any(value.startswith("POPPY_") for value in values))

    def test_missing_event_socket_fails_before_docker_resources(self):
        self.env["AICONTAINER_EVENT_SOCKET"] = str(self.root / "missing")
        result = self.run_launcher("codex")
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("通知用Unixソケット", result.stderr)
        self.assertFalse((self.root / "docker-events.jsonl").exists())

    def test_codex_mode_reaches_normal_bash_and_dump_launches(self):
        for mode in ("minimal", "restricted"):
            self.config.write_text(f"tool=codex\ncodex_mode={mode}\n")
            for command in ((), ("codex",), ("bash",), ("dump", "codex"), ("dump", "bash")):
                with self.subTest(mode=mode, command=command):
                    result = self.run_launcher(*command)
                    self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                    if command[:1] == ("dump",):
                        script = result.stdout[result.stdout.index("(\n"):]
                        execution = subprocess.run(["bash"], input=script, cwd=self.root,
                                                   env=self.env, text=True, capture_output=True)
                        self.assertEqual(execution.returncode, 0, execution.stdout + execution.stderr)
                    args = json.loads(self.calls.read_text())["args"]
                    self.assertIn(f"AICONTAINER_CODEX_MODE={mode}", args)
                    self.assertIn("FIREWALL_MODE=codex", args)
                    expected = "bash" if command[-1:] == ("bash",) else "codex --yolo -c web_search=disabled"
                    self.assertEqual(args[-1], expected)

    def test_codex_mode_defaults_to_minimal_and_accepts_quotes_comments_and_crlf(self):
        for setting, mode in (("", "minimal"), ("codex_mode=minimal\n", "minimal"),
                              ("codex_mode= 'restricted'   # comparison\r\n", "restricted")):
            with self.subTest(setting=setting):
                self.config.write_text(setting)
                result = self.run_launcher("codex")
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertIn(f"AICONTAINER_CODEX_MODE={mode}", json.loads(self.calls.read_text())["args"])

    def test_invalid_codex_mode_fails_before_hooks_or_docker(self):
        for mode in ("", "unknown", "minimal restricted", "$(touch injected)"):
            with self.subTest(mode=mode):
                self.config.write_text(f"codex_mode={mode}\nbefore-start-up=touch hook-ran\n"
                                       "docker-proxy-allow=pytest\n")
                result = self.run_launcher("codex")
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("codex_mode", result.stderr)
                self.assertFalse((self.root / "docker-events.jsonl").exists())
                self.assertFalse((self.root / "hook-ran").exists())
                self.assertFalse((self.root / "injected").exists())

    def test_old_docker_versions_fail_before_hook_proxy_or_network_creation(self):
        self.config.write_text("append-network=project\ndocker-proxy-allow=pytest\n"
                               "before-start-up=touch hook-ran\n")
        for versions in ("27.5.1|28.0.0|1.47", "28.0.0|27.5.1|1.47", "27.5.1|27.5.1|1.47"):
            with self.subTest(versions=versions):
                self.env["TEST_DOCKER_VERSION"] = versions
                result = self.run_launcher()
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("Docker CLI と Docker Engine の両方が 28.0 以降", result.stderr)
                client, server, _ = versions.split("|")
                self.assertIn(f"CLI {client} / Engine {server}", result.stderr)
                self.assertTrue(all(event[0] == "version" for event in self.docker_events()))
                self.assertFalse((self.root / "hook-ran").exists())

    def test_supported_docker_versions_are_checked_before_creating_resources(self):
        self.config.write_text("append-network=project\ndocker-proxy-allow=pytest\n")
        for versions in ("28.0.0|28.0.0|1.48", "29.8.1|28.5.2|1.51", "28.0.1+vendor|28.0.0|1.48"):
            with self.subTest(versions=versions):
                self.env["TEST_DOCKER_VERSION"] = versions
                events_file = self.root / "docker-events.jsonl"
                if events_file.exists():
                    events_file.unlink()
                result = self.run_launcher()
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                events = self.docker_events()
                self.assertEqual(events[0][0], "version")
                self.assertEqual(sum(event[0] == "version" for event in events), 1)
                self.assertTrue(self.calls.exists())

    def test_docker_version_lookup_failure_has_a_japanese_error(self):
        self.config.write_text("append-network=project\n")
        self.env["TEST_DOCKER_VERSION_FAIL"] = "1"
        result = self.run_launcher()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Docker のバージョンを取得できませんでした", result.stderr)
        self.assertNotIn("Cannot connect", result.stderr)
        self.assertEqual(len(self.docker_events()), 1)
        self.assertFalse(self.calls.exists())

    def test_unrecognized_docker_versions_have_a_japanese_error(self):
        self.config.write_text("append-network=project\n")
        for versions in ("unknown|28.0.0|1.48", "28.0.0||1.48", "28.0.0|28.0.0|unknown"):
            with self.subTest(versions=versions):
                self.env["TEST_DOCKER_VERSION"] = versions
                result = self.run_launcher()
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("バージョンを判定できません", result.stderr)
                self.assertTrue(all(event[0] == "version" for event in self.docker_events()))
                self.assertFalse(self.calls.exists())

    def test_old_api_version_from_dotenv_is_rejected_before_network_creation(self):
        self.config.write_text("append-network=project\n")
        (self.root / ".env").write_text("DOCKER_API_VERSION=1.47\n")
        result = self.run_launcher()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("Docker API 1.48 以降が必要", result.stderr)
        self.assertIn("現在: 1.47", result.stderr)
        self.assertIn("DOCKER_API_VERSION", result.stderr)
        self.assertEqual(len(self.docker_events()), 1)
        self.assertFalse(self.calls.exists())

    def test_dump_checks_docker_versions_when_the_output_is_executed(self):
        self.config.write_text("append-network=project\n")
        self.env["TEST_DOCKER_VERSION"] = "27.5.1|28.0.0|1.47"
        result = self.run_launcher("dump")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertFalse((self.root / "docker-events.jsonl").exists())
        command = result.stdout[result.stdout.index("(\n"):]
        execution = subprocess.run(["bash"], input=command, cwd=self.root, env=self.env,
                                   text=True, capture_output=True)
        self.assertNotEqual(execution.returncode, 0)
        self.assertIn("Docker CLI と Docker Engine の両方が 28.0 以降", execution.stderr)
        self.assertEqual(len(self.docker_events()), 1)
        self.assertFalse(self.calls.exists())

    def test_without_append_network_docker_28_is_not_required(self):
        self.env["TEST_DOCKER_VERSION"] = "27.5.1|27.5.1|1.47"
        result = self.run_launcher()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertFalse(any(event[0] == "version" for event in self.docker_events()))

    def assert_dedicated_network_lifecycle(self, name):
        events = self.docker_events()
        creates = [event for event in events if event[:2] == ["network", "create"] and event[-1] == name]
        self.assertEqual(len(creates), 1)
        create = creates[0]
        self.assertEqual(create[-1], name)
        self.assertEqual(create[create.index("--driver") + 1], "bridge")
        self.assertIn("com.docker.network.bridge.enable_icc=false", create)
        self.assertIn("io.yumayo.aicontainer.network=public", create)
        self.assertNotIn("--internal", create)  # 外部APIへの経路は維持する。
        run = next(event for event in events if event[:2] == ["run", "-ti"] and
                   (name in event or f"name={name},gw-priority=1" in event))
        remove = ["network", "rm", name]
        self.assertLess(events.index(create), events.index(run))
        self.assertLess(events.index(run), events.index(remove))
        self.assertNotIn(name, json.loads((self.root / "networks.json").read_text()))

    def assert_attached_networks(self, record, *appended):
        public_network = record["networks"][0]
        self.assertRegex(public_network, r"^yumayo-ai-[a-z0-9]{10}$")
        self.assertEqual(record["networks"][1:], list(appended))
        if appended:
            self.assertIn(f"name={public_network},gw-priority=1", record["args"])
        self.assert_dedicated_network_lifecycle(public_network)

    def assert_shared_network_usage(self, name, created=False):
        events = self.docker_events()
        self.assertIn(["network", "inspect", name], events)
        self.assertNotIn(["network", "rm", name], events)
        creates = [event for event in events if event[:2] == ["network", "create"] and event[-1] == name]
        if created:
            self.assertEqual(len(creates), 1)
            self.assertEqual(creates[0][-1], name)
            self.assertNotIn("com.docker.network.bridge.enable_icc=false", creates[0])
            self.assertIn(name, json.loads((self.root / "networks.json").read_text()))
        else:
            self.assertEqual(creates, [])

    def seed_networks(self, *overrides):
        created = (datetime.now(timezone.utc) - timedelta(hours=1)).isoformat()
        details = {}
        for index, override in enumerate(overrides, start=1):
            details[f"{index:064x}"] = dict(
                {"name": f"yumayo-ai-{index:010d}", "driver": "bridge", "icc": "false",
                 "endpoints": 0, "created": created, "label": "public", "references": []},
                **override)
        (self.root / "network-details.json").write_text(json.dumps(details))
        (self.root / "networks.json").write_text(json.dumps([n["name"] for n in details.values()]))
        return details

    def test_startup_removes_stale_dedicated_networks_including_unlabelled_ones(self):
        details = self.seed_networks({}, {"label": ""}, {"label": "<no value>"})
        result = self.run_launcher()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        events = self.docker_events()
        create_index = next(i for i, event in enumerate(events) if event[:2] == ["network", "create"])
        for network_id, network in details.items():
            self.assertLess(events.index(["network", "rm", network_id]), create_index)
            self.assertIn(network["name"], result.stderr)
        self.assertEqual(json.loads((self.root / "networks.json").read_text()), [])

    def test_startup_preserves_shared_unrelated_and_referenced_networks(self):
        details = self.seed_networks(
            {"name": "project"}, {"name": "yumayo-ai-project"},
            {"name": "yumayo-ai-0123456789-extra"}, {"icc": "true"}, {"icc": "<no value>"},
            {"driver": "overlay"}, {"label": "shared"},
            {"endpoints": 1}, {"references": ["stopped-container"]},
            {"references": ["created-container"]})
        result = self.run_launcher()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        for network_id in details:
            self.assertNotIn(["network", "rm", network_id], self.docker_events())
        self.assertEqual(json.loads((self.root / "networks.json").read_text()),
                         [n["name"] for n in details.values()])

    def test_startup_preserves_networks_that_are_recent_or_have_unknown_creation_time(self):
        now = datetime.now(timezone.utc)
        details = self.seed_networks(
            {"created": now.isoformat()},
            {"created": (now - timedelta(minutes=4)).isoformat()},
            {"created": (now + timedelta(hours=1)).isoformat()},
            {"created": "unknown"}, {"created": ""}, {"created": "2026-99-99T00:00:00Z"})
        result = self.run_launcher()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        for network_id in details:
            self.assertNotIn(["network", "rm", network_id], self.docker_events())

    def test_startup_preserves_explicit_append_network_even_if_it_looks_dedicated(self):
        details = self.seed_networks({})
        network_id, network = next(iter(details.items()))
        self.config.write_text(f"append-network={network['name']}\n")
        result = self.run_launcher()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertNotIn(["network", "rm", network_id], self.docker_events())
        self.assert_shared_network_usage(network["name"])
        self.assert_attached_networks(json.loads(self.calls.read_text()), network["name"])

    def test_startup_skips_cleanup_if_it_cannot_establish_that_a_network_is_unused(self):
        for failure in ("TEST_NETWORK_LIST_FAIL", "TEST_NETWORK_INSPECT_FAIL", "TEST_NETWORK_PS_FAIL"):
            with self.subTest(failure=failure):
                details = self.seed_networks({})
                self.env[failure] = "1"
                try:
                    result = self.run_launcher()
                finally:
                    del self.env[failure]
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                network_id, network = next(iter(details.items()))
                self.assertNotIn(["network", "rm", network_id], self.docker_events())
                self.assertIn(network["name"], json.loads((self.root / "networks.json").read_text()))
                self.assertTrue(self.calls.exists())

    def test_cleanup_removal_failure_continues_startup_and_preserves_ai_exit_status(self):
        details = self.seed_networks({})
        self.env.update(TEST_NETWORK_REMOVE_FAIL="1", DNS_CONFIG_TEST_EXIT="7")
        result = self.run_launcher()
        self.assertEqual(result.returncode, 7, result.stdout + result.stderr)
        network_id, network = next(iter(details.items()))
        self.assertIn(["network", "rm", network_id], self.docker_events())
        self.assertIn("起動を続けます", result.stderr)
        self.assertEqual(json.loads((self.root / "networks.json").read_text()), [network["name"]])
        self.assertTrue(self.calls.exists())

    def test_dump_cleans_up_stale_networks_only_when_executed(self):
        details = self.seed_networks({})
        result = self.run_launcher("dump")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertFalse((self.root / "docker-events.jsonl").exists())
        command = result.stdout[result.stdout.index("(\n"):]
        execution = subprocess.run(["bash"], input=command, cwd=self.root, env=self.env,
                                   text=True, capture_output=True)
        self.assertEqual(execution.returncode, 0, execution.stdout + execution.stderr)
        for network_id in details:
            self.assertIn(["network", "rm", network_id], self.docker_events())
        self.assertEqual(json.loads((self.root / "networks.json").read_text()), [])

    def test_repeated_allow_dns_settings_are_passed_in_a_readonly_snapshot(self):
        self.config.write_text("append-network=project\nallow-dns=postgres\nallow-dns='web_api'\nallow-dns=service.local   \n")
        self.env["DNS_CONFIG_TEST_MUTATE"] = "1"
        self.env["TEST_EXISTING_NETWORK"] = "project"
        result = self.run_launcher("codex")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        record = json.loads(self.calls.read_text())
        self.assertEqual(record["names"], ["postgres", "web_api", "service.local"])
        self.assertEqual(record["names_after_edit"], record["names"])
        self.assertTrue(record["readonly"])
        self.assert_attached_networks(record, "project")
        self.assertIn("FIREWALL_MODE=codex", record["args"])
        self.assertFalse(Path(record["snapshot"]).exists())
        self.assertFalse(Path(record["snapshot"]).parent.exists())
        self.assert_shared_network_usage("project")

    def test_dump_produces_an_executable_command_without_creating_a_snapshot(self):
        self.config.write_text("allow-dns=postgres\nallow-dns=redis\n")
        result = self.run_launcher("dump")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertFalse(self.calls.exists())
        self.assertFalse((self.root / "docker-events.jsonl").exists())
        command = result.stdout[result.stdout.index("(\n"):]
        check = subprocess.run(["bash", "-n"], input=command, text=True, capture_output=True)
        self.assertEqual(check.returncode, 0, check.stderr)
        execution = subprocess.run(["bash"], input=command, cwd=self.root, env=self.env,
                                   text=True, capture_output=True)
        self.assertEqual(execution.returncode, 0, execution.stdout + execution.stderr)
        record = json.loads(self.calls.read_text())
        self.assertEqual(record["names"], ["postgres", "redis"])
        self.assertTrue(record["readonly"])
        self.assertFalse(Path(record["snapshot"]).exists())
        network = record["args"][record["args"].index("--network") + 1]
        self.assert_dedicated_network_lifecycle(network)

    def test_snapshot_is_removed_if_docker_fails(self):
        self.config.write_text("allow-dns=postgres\n")
        self.env["DNS_CONFIG_TEST_EXIT"] = "7"
        result = self.run_launcher()
        self.assertEqual(result.returncode, 7, result.stdout + result.stderr)
        record = json.loads(self.calls.read_text())
        self.assertFalse(Path(record["snapshot"]).exists())
        self.assertFalse(Path(record["snapshot"]).parent.exists())
        network = record["args"][record["args"].index("--network") + 1]
        self.assert_dedicated_network_lifecycle(network)

    def test_no_allow_dns_setting_needs_no_snapshot(self):
        result = self.run_launcher()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        record = json.loads(self.calls.read_text())
        self.assertNotIn("snapshot", record)
        self.assertNotIn("ip_snapshot", record)
        network = record["args"][record["args"].index("--network") + 1]
        self.assertRegex(network, r"^yumayo-ai-[a-z0-9]{10}$")
        self.assert_dedicated_network_lifecycle(network)

    def test_allow_ip_snapshot_coexists_with_dns_and_is_cleaned_up_on_exit(self):
        for exit_code in (0, 7):
            with self.subTest(exit_code=exit_code):
                self.config.write_text("allow-dns=postgres\r\n"
                                       "allow-ip=192.168.1.10\r\n"
                                       "allow-ip = '172.20.0.0/16'   # shared network\r\n"
                                       'allow-ip="10.0.0.7/32"   \r\n'
                                       "allow-ip=192.168.1.10")
                self.env["DNS_CONFIG_TEST_MUTATE"] = "1"
                self.env["DNS_CONFIG_TEST_EXIT"] = str(exit_code)
                result = self.run_launcher("codex")
                self.assertEqual(result.returncode, exit_code, result.stdout + result.stderr)
                record = json.loads(self.calls.read_text())
                self.assertEqual(record["ips"], ["192.168.1.10", "172.20.0.0/16",
                                                 "10.0.0.7/32", "192.168.1.10"])
                self.assertEqual(record["ips_after_edit"], record["ips"])
                self.assertEqual(record["names"], ["postgres"])
                self.assertTrue(record["ip_readonly"])
                self.assertEqual(record["ip_mode"], 0o444)
                self.assertIn("FIREWALL_MODE=codex", record["args"])
                for field in ("snapshot", "ip_snapshot"):
                    self.assertFalse(Path(record[field]).exists())
                    self.assertFalse(Path(record[field]).parent.exists())

    def test_allow_ip_dump_can_be_executed_repeatedly_without_dns_settings(self):
        self.config.write_text("allow-ip=0.0.0.0/0\nallow-ip=128.0.0.0/1\n"
                               "allow-ip=192.168.1.3/31\nallow-ip=255.255.255.255/32\n")
        result = self.run_launcher("dump")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertFalse((self.root / "docker-events.jsonl").exists())
        command = result.stdout[result.stdout.index("(\n"):]
        # dump時点の設定を使い、実行時のワークスペース編集は反映しない。
        self.config.write_text("allow-ip=10.0.0.1\n")
        snapshots = []
        for _ in range(2):
            execution = subprocess.run(["bash"], input=command, cwd=self.root, env=self.env,
                                       text=True, capture_output=True)
            self.assertEqual(execution.returncode, 0, execution.stdout + execution.stderr)
            record = json.loads(self.calls.read_text())
            self.assertEqual(record["ips"], ["0.0.0.0/0", "128.0.0.0/1", "192.168.1.3/31",
                                             "255.255.255.255/32"])
            self.assertNotIn("snapshot", record)
            self.assertTrue(record["ip_readonly"])
            self.assertFalse(Path(record["ip_snapshot"]).parent.exists())
            snapshots.append(record["ip_snapshot"])
        self.assertNotEqual(*snapshots)

    def test_allow_ip_settings_do_not_leak_between_launcher_calls(self):
        self.config.write_text("allow-ip=192.168.1.10\n")
        result = subprocess.run(["bash", "-c",
                                 'source "$1"; aicontainer || exit; '
                                 ': > .aicontainer; aicontainer', "test", str(LAUNCHER)],
                                cwd=self.root, env=self.env, text=True, capture_output=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertNotIn("ip_snapshot", json.loads(self.calls.read_text()))

    def test_invalid_allow_ip_is_rejected_before_hooks_or_docker(self):
        for value in ("", "# empty", "256.1.2.3", "1.2.3", "1.2.3.4.5", "01.2.3.4",
                      "1.2.3.4/33", "1.2.3.4/-1", "1.2.3.4/01", "1.2.3.4/",
                      "1.2.3.4/24/24", "::1", "example.com", "1.2.3.4:80",
                      "1.2.3.4,5.6.7.8", "1.2.3.4 5.6.7.8",
                      "$(touch injected)", "`touch injected`", "1.2.3.4;touch injected"):
            for args in ((), ("dump",)):
                with self.subTest(value=value, args=args):
                    self.config.write_text(f"allow-ip=192.168.1.10\nallow-ip={value}\n"
                                           "before-start-up=touch hook-ran\n"
                                           "append-network=project\ndocker-proxy-allow=pytest\n")
                    result = self.run_launcher(*args)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("allow-ip にはIPv4アドレスまたはCIDR", result.stderr)
                    self.assertFalse((self.root / "injected").exists())
                    self.assertFalse((self.root / "hook-ran").exists())
                    self.assertFalse((self.root / "docker-events.jsonl").exists())

    def test_generated_names_are_lowercase_and_share_the_random_value(self):
        for config in ("", "append-network=project\n"):
            with self.subTest(config=config):
                self.config.write_text(config)
                result = self.run_launcher()
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                record = json.loads(self.calls.read_text())
                network = record["networks"][0]
                # Docker CLI は name=... 形式の名前を小文字に変換するため、小文字で生成する。
                self.assertRegex(network, r"^yumayo-ai-[a-z0-9]{10}$")
                args = record["args"]
                self.assertTrue(args[args.index("--name") + 1].endswith(network.removeprefix("yumayo-ai")))
                self.assertNotIn(network, json.loads((self.root / "networks.json").read_text()))

    def test_configured_network_is_created_and_preserved_with_the_exact_name(self):
        self.config.write_text("append-network=project\n")
        result = self.run_launcher()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        record = json.loads(self.calls.read_text())
        self.assert_attached_networks(record, "project")
        self.assert_shared_network_usage("project", created=True)

    def test_existing_mcp_network_is_joined_and_preserved_while_proxy_has_no_network(self):
        self.config.write_text("append-network=project\nallow-dns=mcp-server\ndocker-proxy-allow=pytest\n")
        self.env["TEST_EXISTING_NETWORK"] = "project"
        result = self.run_launcher()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        record = json.loads(self.calls.read_text())
        self.assert_attached_networks(record, "project")
        self.assertEqual(record["names"], ["mcp-server"])
        self.assertTrue(record["readonly"])
        self.assertFalse(Path(record["snapshot"]).parent.exists())
        self.assert_shared_network_usage("project")
        proxy_args = json.loads((self.root / "proxy-calls.json").read_text())["args"]
        self.assertEqual(proxy_args[proxy_args.index("--network") + 1], "none")

    def test_shared_network_is_preserved_if_ai_container_fails(self):
        self.config.write_text("append-network=project\nallow-dns=mcp-server\n")
        self.env.update(TEST_EXISTING_NETWORK="project", DNS_CONFIG_TEST_EXIT="7")
        result = self.run_launcher("codex")
        self.assertEqual(result.returncode, 7, result.stdout + result.stderr)
        self.assert_shared_network_usage("project")
        record = json.loads(self.calls.read_text())
        self.assert_attached_networks(record, "project")
        self.assertFalse(Path(record["snapshot"]).parent.exists())

    def test_network_creation_failure_prevents_ai_start_and_network_removal(self):
        self.env["TEST_NETWORK_CREATE_FAIL"] = "1"
        for config in ("", "append-network=project\n"):
            with self.subTest(config=config):
                self.config.write_text(config)
                result = self.run_launcher()
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse(self.calls.exists())
                self.assertFalse(any(event[:2] == ["network", "rm"] for event in self.docker_events()))

    def test_append_network_creation_failure_cleans_up_only_the_public_network(self):
        self.config.write_text("append-network=project\nappend-network=unavailable\nallow-dns=mcp-server\n")
        self.env["TEST_NETWORK_CREATE_FAIL"] = "unavailable"
        result = self.run_launcher()
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse(self.calls.exists())
        events = self.docker_events()
        public_network = next(event[-1] for event in events if event[:2] == ["network", "create"])
        self.assertRegex(public_network, r"^yumayo-ai-[a-z0-9]{10}$")
        self.assertIn(["network", "rm", public_network], events)
        self.assertEqual(json.loads((self.root / "networks.json").read_text()), ["project"])

    def test_reserved_and_invalid_network_names_are_rejected(self):
        for name in ("host", "none", "bridge", "container:other", "project --network host",
                     "project,other", "name=project,gw-priority=2", "$(touch injected)", "`touch injected`"):
            with self.subTest(name=name):
                self.config.write_text(f"append-network={name}\n")
                result = self.run_launcher("dump")
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse((self.root / "injected").exists())
                self.assertFalse((self.root / "docker-events.jsonl").exists())

    def test_legacy_network_setting_reports_migration_before_start(self):
        self.config.write_text("network=project\n")
        result = self.run_launcher()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("network は append-network に変更されました", result.stderr)
        self.assertFalse((self.root / "docker-events.jsonl").exists())

    def test_multiple_append_networks_are_attached_once_and_preserved(self):
        self.config.write_text("append-network=project\r\nappend-network='other'   \r\n"
                               "append-network=project\r\nappend-network=   \r\n")
        result = self.run_launcher()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        record = json.loads(self.calls.read_text())
        self.assert_attached_networks(record, "project", "other")
        self.assert_shared_network_usage("project", created=True)
        self.assert_shared_network_usage("other", created=True)

    def test_append_network_settings_are_reset_between_launches_in_the_same_shell(self):
        self.config.write_text("append-network=project\n")
        result = subprocess.run(["bash", "-c",
                                 'source "$1"; aicontainer || exit; '
                                 'printf "%s" "" > .aicontainer; aicontainer',
                                 "test", str(LAUNCHER)], cwd=self.root, env=self.env,
                                text=True, capture_output=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        record = json.loads(self.calls.read_text())
        self.assertEqual(len(record["networks"]), 1)
        self.assertNotIn("project", record["networks"])

    def test_failed_hook_creates_no_network(self):
        self.config.write_text("before-start-up=false\n")
        result = self.run_launcher()
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse((self.root / "docker-events.jsonl").exists())

    def test_each_execution_of_dump_creates_a_new_network(self):
        result = self.run_launcher("dump", "codex")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertFalse((self.root / "docker-events.jsonl").exists())
        command = result.stdout[result.stdout.index("(\n"):]
        networks = []
        for _ in range(2):
            execution = subprocess.run(["bash"], input=command, cwd=self.root, env=self.env,
                                       text=True, capture_output=True)
            self.assertEqual(execution.returncode, 0, execution.stdout + execution.stderr)
            args = json.loads(self.calls.read_text())["args"]
            networks.append(args[args.index("--network") + 1])
            self.assertEqual(json.loads((self.root / "networks.json").read_text()), [])
        self.assertNotEqual(*networks)

    def test_dump_creates_a_shared_network_once_and_reuses_it(self):
        self.config.write_text("append-network=project\nallow-dns=mcp-server\n")
        result = self.run_launcher("dump", "codex")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertFalse((self.root / "docker-events.jsonl").exists())
        command = result.stdout[result.stdout.index("(\n"):]
        for _ in range(2):
            execution = subprocess.run(["bash"], input=command, cwd=self.root, env=self.env,
                                       text=True, capture_output=True)
            self.assertEqual(execution.returncode, 0, execution.stdout + execution.stderr)
            record = json.loads(self.calls.read_text())
            self.assert_attached_networks(record, "project")
            self.assertEqual(record["names"], ["mcp-server"])
            self.assertFalse(Path(record["snapshot"]).parent.exists())
        self.assert_shared_network_usage("project", created=True)

    def test_ollama_mode_remains_disabled(self):
        for args in (("ollama", "model"), ("dump", "ollama", "model"), ()):
            with self.subTest(args=args):
                self.config.write_text("append-network=project\ntool=claude-ollama\nmodel=model\n")
                result = self.run_launcher(*args)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("Ollama mode is no longer supported", result.stderr)
                self.assertFalse((self.root / "docker-events.jsonl").exists())

    def launched_random(self):
        """起動したAIコンテナの専用ネットワーク名から、起動ごとのランダム値を取り出す。"""
        record = json.loads(self.calls.read_text())
        return record["networks"][0].removeprefix("yumayo-ai-")

    def test_proxy_is_disabled_without_allow_or_containers(self):
        self.config.write_text("allow-dns=example.com\n")
        result = self.run_launcher()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertFalse((self.root / "proxy-calls.json").exists())
        args = json.loads(self.calls.read_text())["args"]
        self.assertFalse(any(arg.startswith("DOCKER_HOST=") for arg in args))
        self.assertFalse(any(event[0] == "volume" for event in self.docker_events()))

    def test_proxy_starts_when_either_allow_or_containers_is_defined(self):
        for config in ("docker-proxy-allow=pytest\n", "docker-proxy-containers=app\n"):
            with self.subTest(config=config):
                proxy_calls = self.root / "proxy-calls.json"
                if proxy_calls.exists():
                    proxy_calls.unlink()
                self.config.write_text(config)
                result = self.run_launcher()
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertTrue(proxy_calls.exists())
                self.assertIn("DOCKER_HOST=unix:///var/run/docker-proxy/docker.sock",
                              json.loads(self.calls.read_text())["args"])

    def test_proxy_name_shares_the_ai_container_name_and_random_value(self):
        workspace = self.root / "My_Project"
        workspace.mkdir()
        (workspace / ".aicontainer").write_text("docker-proxy-allow=pytest\n")
        for compose, slug in ((None, "my-project"), ("Compose_Name", "compose-name")):
            with self.subTest(compose=compose):
                (self.root / "docker-events.jsonl").unlink(missing_ok=True)
                if compose is None:
                    self.env.pop("COMPOSE_PROJECT_NAME", None)
                else:
                    self.env["COMPOSE_PROJECT_NAME"] = compose
                result = subprocess.run(["bash", "-c", 'source "$1"; aicontainer', "test", str(LAUNCHER)],
                                        cwd=workspace, env=self.env, text=True, capture_output=True)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                random = self.launched_random()
                ai_args = json.loads(self.calls.read_text())["args"]
                proxy_args = json.loads((self.root / "proxy-calls.json").read_text())["args"]
                proxy = f"yumayo-ai-proxy-{slug}-{random}"
                self.assertEqual(ai_args[ai_args.index("--name") + 1], f"yumayo-ai-{slug}-{random}")
                self.assertEqual(proxy_args[proxy_args.index("--name") + 1], proxy)
                self.assertIn(f"io.yumayo.aicontainer.proxy-network=yumayo-ai-{random}", proxy_args)
                self.assertIn(f"{proxy}-sock:/var/run/docker-proxy", proxy_args)
                self.assertIn(f"{proxy}-sock:/var/run/docker-proxy", ai_args)
                events = self.docker_events()
                # セッション終了時にプロキシとvolumeを削除する。
                self.assertIn(["rm", "-f", proxy], events)
                self.assertIn(["volume", "rm", f"{proxy}-sock"], events)
                self.assertLess(events.index(["rm", "-f", proxy]),
                                events.index(["network", "rm", f"yumayo-ai-{random}"]))

    def test_proxy_is_removed_when_ai_container_fails(self):
        self.config.write_text("docker-proxy-allow=pytest\n")
        self.env["DNS_CONFIG_TEST_EXIT"] = "7"
        result = self.run_launcher()
        self.assertEqual(result.returncode, 7, result.stdout + result.stderr)
        random = self.launched_random()
        events = self.docker_events()
        self.assertTrue(any(event[:2] == ["rm", "-f"] and event[2].endswith(random) for event in events))
        self.assertTrue(any(event[:2] == ["volume", "rm"] for event in events))

    def test_deprecated_proxy_name_warns_and_does_not_enable_proxy(self):
        self.config.write_text("docker-proxy-name=project\n")
        result = self.run_launcher()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertIn("docker-proxy-name は廃止しました", result.stdout + result.stderr)
        self.assertFalse((self.root / "proxy-calls.json").exists())

    def test_unused_proxies_are_removed_only_when_their_session_network_is_gone(self):
        self.config.write_text("docker-proxy-allow=pytest\n")
        (self.root / "networks.json").write_text(json.dumps(["yumayo-ai-alive00001"]))
        gone, alive, other = "a" * 64, "b" * 64, "c" * 64
        (self.root / "proxies.json").write_text(json.dumps({
            gone: ["yumayo-ai-proxy-app-gone000001", "yumayo-ai-gone000001"],
            alive: ["yumayo-ai-proxy-app-alive00001", "yumayo-ai-alive00001"],
            other: ["unrelated", "yumayo-ai-gone000002"],
        }))
        result = self.run_launcher()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        events = self.docker_events()
        self.assertIn(["rm", "-f", gone], events)
        self.assertIn(["volume", "rm", "yumayo-ai-proxy-app-gone000001-sock"], events)
        self.assertNotIn(["rm", "-f", alive], events)
        self.assertNotIn(["rm", "-f", other], events)

    def test_proxy_label_with_newline_cannot_target_another_container(self):
        self.config.write_text("docker-proxy-allow=pytest\n")
        attacker, victim = "a" * 64, "d" * 64
        (self.root / "proxies.json").write_text(json.dumps({
            attacker: ["yumayo-ai-proxy-db-bbbbbbbbbb",
                       f"x\n{victim}|yumayo-ai-proxy-db-bbbbbbbbbb|yumayo-ai-cccccccccc"],
        }))
        result = self.run_launcher()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        removed = [event for event in self.docker_events() if event[:2] == ["rm", "-f"]]
        self.assertFalse(any(event[2] in (attacker, victim) for event in removed), removed)

    def test_proxy_container_order_is_passed_to_the_ai_container_in_dump(self):
        self.config.write_text("docker-proxy-allow=pytest\n"
                               "docker-proxy-containers=tools\ndocker-proxy-containers=app\n")
        result = self.run_launcher("dump")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        # dump自体ではプロキシを起動せず、出力したスクリプトの実行時に起動する。
        self.assertFalse((self.root / "docker-events.jsonl").exists())
        command = result.stdout[result.stdout.index("(\n"):]
        execution = subprocess.run(["bash"], input=command, cwd=self.root, env=self.env,
                                   text=True, capture_output=True)
        self.assertEqual(execution.returncode, 0, execution.stdout + execution.stderr)
        args = json.loads(self.calls.read_text())["args"]
        self.assertIn("DOCKER_HOST=unix:///var/run/docker-proxy/docker.sock", args)
        self.assertIn("DOCKER_PROXY_CONTAINERS=tools\napp", args)
        proxy_args = json.loads((self.root / "proxy-calls.json").read_text())["args"]
        volume = proxy_args[proxy_args.index("--name") + 1] + "-sock"
        self.assertIn(f"{volume}:/var/run/docker-proxy", args)

    def test_repeated_proxy_definitions_reach_both_containers_without_shell_expansion(self):
        self.config.write_text("docker-proxy-allow=python*\r\n"
                               "docker-proxy-allow='npx playwright*'\r\n"
                               "docker-proxy-allow=tool --items=a,b\r\n"
                               "docker-proxy-allow=tool $(touch injected) `touch injected`\r\n"
                               "docker-proxy-allow=   \r\n"
                               "docker-proxy-containers='tools'\r\n"
                               "docker-proxy-containers= \r\n"
                               "docker-proxy-containers=app   ")
        result = self.run_launcher()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        proxy_args = json.loads((self.root / "proxy-calls.json").read_text())["args"]
        self.assertEqual(proxy_args[proxy_args.index("--network") + 1], "none")
        self.assertIn("DOCKER_PROXY_ALLOW=python*\nnpx playwright*\ntool --items=a,b\n"
                      "tool $(touch injected) `touch injected`", proxy_args)
        self.assertIn("DOCKER_PROXY_CONTAINERS=tools\napp", proxy_args)
        self.assertEqual(proxy_args[-1], "yumayo-ai-proxy")
        ai_args = json.loads(self.calls.read_text())["args"]
        self.assertIn("DOCKER_PROXY_CONTAINERS=tools\napp", ai_args)
        self.assertFalse((self.root / "injected").exists())

    def test_undefined_proxy_list_is_passed_as_empty_value(self):
        self.config.write_text("docker-proxy-containers=app\n")
        result = self.run_launcher()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        proxy_args = json.loads((self.root / "proxy-calls.json").read_text())["args"]
        self.assertIn("DOCKER_PROXY_ALLOW=", proxy_args)
        self.assertIn("DOCKER_PROXY_CONTAINERS=app", proxy_args)

    def test_dump_stdout_is_only_the_script_and_config_values_are_not_executed(self):
        self.config.write_text("docker-proxy-allow=$(touch injected)\n"
                               "custom=`touch injected`\n"
                               "allow-dns=example.com\n")
        result = self.run_launcher("dump")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        # 設定値を含むログは標準エラーに出し、保存したスクリプトに混ぜない。
        self.assertTrue(result.stdout.startswith("("), result.stdout[:200])
        self.assertIn("docker-proxy-allow = ", result.stderr)
        script = self.root / "dumped.sh"
        script.write_text(result.stdout)
        execution = subprocess.run(["bash", str(script)], cwd=self.root, env=self.env,
                                   text=True, capture_output=True)
        self.assertEqual(execution.returncode, 0, execution.stdout + execution.stderr)
        self.assertFalse((self.root / "injected").exists())

    def test_startup_log_hides_env_values_and_neutralizes_control_characters(self):
        secret = "s3cr3t-value"
        self.config.write_text(f"env=API_TOKEN={secret}\nenv=PASSTHROUGH\n"
                               "custom=a\x1b]0;title\x07b\nallow-dns=postgres\n")
        (self.root / ".env").write_text(f"DOTENV_SECRET={secret}\n")
        result = self.run_launcher()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertNotIn(secret, result.stdout + result.stderr)
        self.assertIn("API_TOKEN（値は非表示）", result.stderr)
        self.assertIn("PASSTHROUGH（ホストの値を引き継ぎ）", result.stderr)
        self.assertIn("DOTENV_SECRET", result.stderr)
        # 設定値の制御文字で端末のタイトルや表示を書き換えさせない。
        self.assertIn("custom = a?]0;title?b", result.stderr)
        self.assertNotIn("\x07", result.stderr)
        self.assertIn("起動設定", result.stderr)
        self.assertIn("許可DNS: postgres", result.stderr)
        self.assertRegex(result.stderr, r"AIコンテナを起動します: yumayo-ai-[a-z0-9-]+-[a-z0-9]{10}")

    def test_startup_log_neutralizes_c1_controls_in_any_locale(self):
        # 不正なUTF-8を混ぜると、ロケール依存の照合ではC1のCSIが残る。
        self.config.write_bytes(b"custom=a\xc2\x9b2Jb\xff\n")
        for locale in ("C", "C.UTF-8"):
            with self.subTest(locale=locale):
                self.env["LC_ALL"] = locale
                try:
                    result = subprocess.run(["bash", "-c", 'source "$1"; aicontainer', "test", str(LAUNCHER)],
                                            cwd=self.root, env=self.env, capture_output=True)
                finally:
                    del self.env["LC_ALL"]
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertNotIn(b"\xc2\x9b", result.stderr)
                # ロケールによらず、バイト単位で置き換えて設定として読み込む。
                self.assertIn(b"custom = a?2Jb\xff", result.stderr)
                # 各ログ関数の置き換えは launcher/launcher_test.go で直接確かめる。

    def test_aimount_expansion_error_does_not_show_other_environment_values(self):
        (self.root / ".aimount").write_text("${UNDEFINED_FOR_TEST:?$LEAK_FOR_TEST}:/mnt\n")
        self.env["LEAK_FOR_TEST"] = "s3cr3t-value"
        result = self.run_launcher()
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("environment variable error", result.stderr)
        self.assertNotIn("s3cr3t-value", result.stdout + result.stderr)

    def test_startup_log_does_not_show_command_arguments(self):
        result = self.run_launcher("bash", "-c", "echo TOKEN=s3cr3t-value")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertNotIn("s3cr3t-value", result.stdout + result.stderr)
        self.assertIn("ツール: 引数で指定したコマンド", result.stderr)

    def test_proxy_definitions_are_reset_between_launches_in_the_same_shell(self):
        self.config.write_text("docker-proxy-allow=*\n"
                               "docker-proxy-containers=old\n")
        updated = ("docker-proxy-allow=pytest\n"
                   "docker-proxy-containers=tools\n")
        result = subprocess.run(["bash", "-c",
                                 'source "$1"; aicontainer || exit; '
                                 'printf "%s" "$2" > .aicontainer; aicontainer',
                                 "test", str(LAUNCHER), updated], cwd=self.root, env=self.env,
                                text=True, capture_output=True)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        proxy_args = json.loads((self.root / "proxy-calls.json").read_text())["args"]
        self.assertIn("DOCKER_PROXY_ALLOW=pytest", proxy_args)
        self.assertIn("DOCKER_PROXY_CONTAINERS=tools", proxy_args)
        ai_args = json.loads(self.calls.read_text())["args"]
        self.assertIn("DOCKER_PROXY_CONTAINERS=tools", ai_args)

    def test_invalid_names_are_rejected_without_shell_evaluation(self):
        for name in ("", "postgres:5432", "postgres redis", "$(touch injected)",
                     "`touch injected`", "a" * 254):
            with self.subTest(name=name):
                self.config.write_text(f"allow-dns={name}\n")
                result = self.run_launcher("dump")
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse((self.root / "injected").exists())
                self.assertFalse(self.calls.exists())


    def run_workspace_launcher(self, workspace, tool, dump):
        command = ("dump", tool) if dump else (tool,)
        result = subprocess.run(["bash", "-c", 'source "$1"; aicontainer "${@:2}"',
                                 "test", str(LAUNCHER), *command], cwd=workspace, env=self.env,
                                text=True, capture_output=True, timeout=10)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        if dump:
            script = result.stdout[result.stdout.index("(\n"):]
            execution = subprocess.run(["bash"], input=script, cwd=workspace, env=self.env,
                                       text=True, capture_output=True, timeout=10)
            self.assertEqual(execution.returncode, 0, execution.stdout + execution.stderr)
        self.assertFalse((workspace / "injected").exists(), "パスをシェルコマンドとして実行した")
        args = json.loads(self.calls.read_text())["args"]
        # --mount 自体の CSV と Bash の引用を別々に検証する。
        for index, arg in enumerate(args):
            if arg == "--mount":
                fields = next(csv.reader([args[index + 1]], strict=True))
                args[index + 1] = ",".join(fields)
        return args

    def test_workspace_paths_reach_docker_without_splitting_or_shell_evaluation(self):
        for suffix in ("Project  Name", "日本語", "comma,path", "'single'", '"double"',
                       "$(touch injected)", "`touch injected`"):
            workspace = self.root / suffix
            workspace.mkdir()
            for tool in ("claude", "codex"):
                for dump in (False, True):
                    with self.subTest(path=suffix, tool=tool, dump=dump):
                        args = self.run_workspace_launcher(workspace, tool, dump)
                        self.assertEqual(args[args.index("-w") + 1], str(workspace))
                        self.assertIn(f"type=bind,source={workspace},target={workspace}", args)
                        ai_dir = ".codex.local" if tool == "codex" else ".claude.local"
                        self.assertIn(f"type=tmpfs,target={workspace}/{ai_dir},tmpfs-size=0", args)
                        session_source = workspace / ai_dir
                        if tool == "claude":
                            session_source /= ".claude"
                        self.assertIn(f"type=bind,source={session_source},target=/home/ubuntu/.{tool}", args)

    def test_comma_profile_and_runner_paths_are_readonly_without_exposing_contents(self):
        workspace = self.root / 'profile, workspace 日本語 "quote"'
        workspace.mkdir()
        profile = workspace / "launch, profile.json"
        runner = workspace / 'entrypoint, 日本語 "quote"'
        secret = "secret-that-must-not-enter-docker-arguments"
        profile.write_text(json.dumps({"arguments": ["--continue"], "environment": {"TOKEN": secret}}))
        runner.write_text("binary runner mount fixture\n")
        runner.chmod(0o755)
        self.env.update(AICONTAINER_LAUNCH_PROFILE=str(profile), AICONTAINER_LAUNCH_PROFILE_RUNNER=str(runner))
        config = workspace / ".aicontainer"
        config.write_text("codex_mode=restricted\n")
        original_config = config.read_bytes()
        original_profile = profile.read_bytes()
        for tool in ("claude", "codex"):
            with self.subTest(tool=tool):
                result = subprocess.run(["bash", "-c", 'source "$1"; aicontainer "$2"',
                                         "test", str(LAUNCHER), tool], cwd=workspace, env=self.env,
                                        text=True, capture_output=True, timeout=10)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                args = json.loads(self.calls.read_text())["args"]
                mounts = [next(csv.reader([args[index + 1]], strict=True))
                          for index, arg in enumerate(args) if arg == "--mount"]
                self.assertIn(["type=bind", f"source={profile}",
                               "target=/etc/aicontainer/launch-profile.json", "readonly"], mounts)
                self.assertIn(["type=bind", f"source={runner}",
                               "target=/etc/aicontainer/entrypoint", "readonly"], mounts)
                self.assertIn("/etc/aicontainer/entrypoint --launch-profile /etc/aicontainer/launch-profile.json " + tool, args[-1])
                self.assertNotIn(secret, result.stdout + result.stderr + json.dumps(args))
                self.assertEqual(config.read_bytes(), original_config)
                self.assertEqual(profile.read_bytes(), original_profile)
                self.assertIn("AICONTAINER_CODEX_MODE=restricted", args)

    def test_profile_uses_bundled_entrypoint_without_a_host_runner(self):
        profile = self.root / "launch profile.json"
        profile.write_text(json.dumps({"arguments": [], "environment": {}}))
        self.env["AICONTAINER_LAUNCH_PROFILE"] = str(profile)
        for tool in ("claude", "codex"):
            with self.subTest(tool=tool):
                result = self.run_launcher(tool)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                args = json.loads(self.calls.read_text())["args"]
                mounts = [next(csv.reader([args[index + 1]], strict=True))
                          for index, arg in enumerate(args) if arg == "--mount"]
                self.assertIn(["type=bind", f"source={profile}",
                               "target=/etc/aicontainer/launch-profile.json", "readonly"], mounts)
                self.assertFalse(any("target=/etc/aicontainer/entrypoint" in mount for mount in mounts))
                self.assertIn("/usr/local/lib/aicontainer/entrypoint --launch-profile /etc/aicontainer/launch-profile.json " + tool, args[-1])

    def test_profile_can_use_an_explicit_go_binary_runner(self):
        profile = self.root / "launch.json"
        profile.write_text(json.dumps({"arguments": [], "environment": {}}))
        runner = self.root / 'entrypoint binary, 日本語 "quote"'
        runner.write_text("binary runner mount fixture\n")
        runner.chmod(0o755)
        self.env.update(AICONTAINER_LAUNCH_PROFILE=str(profile), AICONTAINER_LAUNCH_PROFILE_RUNNER=str(runner))
        result = self.run_launcher("codex")
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        args = json.loads(self.calls.read_text())["args"]
        mounts = [next(csv.reader([args[index + 1]], strict=True))
                  for index, arg in enumerate(args) if arg == "--mount"]
        self.assertIn(["type=bind", f"source={runner}", "target=/etc/aicontainer/entrypoint", "readonly"], mounts)
        self.assertIn("/etc/aicontainer/entrypoint --launch-profile /etc/aicontainer/launch-profile.json codex", args[-1])
        self.assertNotIn("node /etc/aicontainer/entrypoint", args[-1])

    def test_profile_requires_an_existing_file_explicit_tool_and_valid_optional_runner(self):
        profile = self.root / "launch.json"
        profile.write_text(json.dumps({"arguments": [], "environment": {}}))
        for tool, filename, runner in (("bash", profile, ""), ("codex", profile, "/missing-runner"),
                                       ("codex", self.root / "missing-profile", "")):
            with self.subTest(tool=tool, filename=filename, runner=runner):
                self.env.update(AICONTAINER_LAUNCH_PROFILE=str(filename), AICONTAINER_LAUNCH_PROFILE_RUNNER=runner)
                result = self.run_launcher(tool)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("起動プロファイル", result.stderr)
                self.assertFalse((self.root / "docker-events.jsonl").exists())

    def test_relative_and_absolute_session_paths_preserve_realpath_and_visibility(self):
        workspace = self.root / 'workspace 日本語 "quote" $(touch injected)'
        workspace.mkdir()
        external = self.root / "outside sessions 'quote' `touch injected`"
        for setting, resolved, hidden in (("sessions  日本語", workspace / "sessions  日本語", True),
                                          (str(external), external, False)):
            for tool in ("claude", "codex"):
                (workspace / ".aicontainer").write_text(f"session={setting}\n")
                for dump in (False, True):
                    with self.subTest(setting=setting, tool=tool, dump=dump):
                        args = self.run_workspace_launcher(workspace, tool, dump)
                        ai_dir = ".codex.local" if tool == "codex" else ".claude.local"
                        source = resolved.resolve() / ai_dir
                        bind_source = source if tool == "codex" else source / ".claude"
                        self.assertIn(f"type=bind,source={bind_source},target=/home/ubuntu/.{tool}", args)
                        self.assertEqual(f"type=tmpfs,target={source},tmpfs-size=0" in args, hidden)
                        self.assertFalse((external / "injected").exists())

    def test_configured_path_is_quoted_for_the_container_shell(self):
        workspace = self.root / 'workspace 日本語 \'quote\' "double" $(touch injected)'
        workspace.mkdir()
        relative = "tools  日本語 'quote' `touch injected`"
        (workspace / ".aicontainer").write_text(f"path={relative}\n")
        # Docker は起動せず、渡された bash コマンドだけ隔離した HOME で評価する。
        container_home = self.root / "container home"
        container_home.mkdir()
        shell_env = dict(self.env, HOME=str(container_home))
        for dump in (False, True):
            with self.subTest(dump=dump):
                args = self.run_workspace_launcher(workspace, "bash", dump)
                command = args[-1]
                self.assertTrue(command.endswith("bash"), command)
                command = command[:-len("bash")] + 'printf "%s" "$PATH"'
                execution = subprocess.run(["bash", "-c", command], cwd=workspace, env=shell_env,
                                           text=True, capture_output=True, timeout=10)
                self.assertEqual(execution.returncode, 0, execution.stdout + execution.stderr)
                self.assertEqual(execution.stdout, f"{workspace}/{relative}:" + shell_env["PATH"])
                # 起動後のシェルにも、同じ PATH を再現できることを確認する。
                startup = subprocess.run(["bash", "-c", 'source "$HOME/.bashrc"; printf "%s" "$PATH"'],
                                         cwd=workspace, env=shell_env, text=True,
                                         capture_output=True, timeout=10)
                self.assertEqual(startup.returncode, 0, startup.stdout + startup.stderr)
                expected_prefix = f"{workspace}/{relative}:"
                self.assertTrue(startup.stdout.startswith(expected_prefix), startup.stdout)
                self.assertFalse((workspace / "injected").exists())

    def test_session_in_sibling_with_workspace_prefix_is_not_hidden(self):
        workspace = self.root / "project"
        workspace.mkdir()
        session = self.root / "project sessions"
        (workspace / ".aicontainer").write_text(f"session={session}\n")
        for dump in (False, True):
            with self.subTest(dump=dump):
                args = self.run_workspace_launcher(workspace, "codex", dump)
                self.assertIn(f"type=bind,source={session}/.codex.local,target=/home/ubuntu/.codex", args)
                self.assertFalse(any(arg.startswith("type=tmpfs,target=") for arg in args))

    def test_symlink_session_uses_canonical_source_without_alias_mounts(self):
        workspace = self.root / "workspace"
        workspace.mkdir()
        external = self.root / "external sessions"
        external.mkdir()
        (workspace / "linked sessions").symlink_to(external, target_is_directory=True)
        (workspace / ".aicontainer").write_text("session=linked sessions\n")
        for dump in (False, True):
            with self.subTest(dump=dump):
                args = self.run_workspace_launcher(workspace, "codex", dump)
                self.assertIn(f"type=bind,source={external}/.codex.local,target=/home/ubuntu/.codex", args)
                self.assertFalse(any("type=tmpfs" in arg for arg in args))
                self.assertIn(f"type=bind,source={workspace},target={workspace}", args)

    def test_aimount_modes_apply_to_files_and_directories_in_the_same_launch(self):
        workspace = self.root / "workspace"
        workspace.mkdir()
        source_dir = workspace / 'data, 日本語 "quote" $(touch injected)'
        source_dir.mkdir()
        source_file = source_dir / 'config, 日本語 "quote".txt'
        source_file.write_text("config")
        self.env.update(MOUNT_SOURCE=str(source_file), MOUNT_TARGET="/workspace/config:archive",
                        MOUNT_MODE="ro")
        (workspace / ".aimount").write_text(
            f"{source_dir.name}:/workspace/reference:ro\r\n"
            f"{source_dir}:/workspace/output:rw\r\n"
            f"{source_dir.name}:/workspace/data\r\n"
            "$MOUNT_SOURCE:$MOUNT_TARGET:$MOUNT_MODE\r\n"
            f"{source_file}:/workspace/writable-config:rw\r\n"
            f"{source_file}:/workspace/default-config\r\n"
            f"{source_dir}:/workspace/data:archive\r\n"
            f"{source_dir}:/workspace/output:archive:rw"
        )
        for tool in ("claude", "codex"):
            for dump in (False, True):
                with self.subTest(tool=tool, dump=dump):
                    args = self.run_workspace_launcher(workspace, tool, dump)
                    self.assertIn(f"type=bind,source={source_dir},target=/workspace/reference,readonly", args)
                    for target in ("/workspace/output", "/workspace/data", "/workspace/data:archive",
                                   "/workspace/output:archive"):
                        mount = f"type=bind,source={source_dir},target={target}"
                        self.assertIn(mount, args)
                        self.assertNotIn(mount + ",readonly", args)
                    self.assertIn(f"type=bind,source={source_file},target=/workspace/config:archive,readonly", args)
                    for target in ("/workspace/writable-config", "/workspace/default-config"):
                        mount = f"type=bind,source={source_file},target={target}"
                        self.assertIn(mount, args)
                        self.assertNotIn(mount + ",readonly", args)

    def test_aimount_empty_destination_with_mode_fails_before_docker(self):
        source = self.root / "data"
        source.mkdir()
        for mode in ("ro", "rw"):
            (self.root / ".aimount").write_text(f"{source}::{mode}\n")
            for command in (("codex",), ("dump", "codex")):
                with self.subTest(mode=mode, command=command):
                    result = self.run_launcher(*command)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertIn("invalid format", result.stderr)
                    self.assertFalse((self.root / "docker-events.jsonl").exists())

    def test_config_files_are_readonly_in_workspace_and_additional_directories(self):
        workspace = self.root / 'workspace, 日本語 "quote" $(touch injected)'
        workspace.mkdir()
        additional = self.root / 'additional, 日本語 "quote"'
        additional.mkdir()
        names = (".aicontainer", ".aimount", ".aiignore")
        for directory in (workspace, additional):
            for name in names:
                (directory / name).write_text("")
        target = '/workspace/additional, 日本語 "quote" `touch injected`'
        for mode in ("", ":ro", ":rw"):
            (workspace / ".aimount").write_text(f"{additional}:{target}{mode}\n")
            for tool in ("claude", "codex"):
                for dump in (False, True):
                    with self.subTest(mode=mode, tool=tool, dump=dump):
                        args = self.run_workspace_launcher(workspace, tool, dump)
                        self.assertIn(f"type=bind,source={workspace},target={workspace}", args)
                        for source, destination in ((workspace, workspace), (additional, target)):
                            for name in names:
                                mount = f"type=bind,source={source}/{name},target={destination}/{name},readonly"
                                self.assertEqual(args.count(mount), 1, args)

    def test_missing_hook_and_mount_configs_are_created_empty_and_readonly(self):
        for dump in (False, True):
            workspace = self.root / f'workspace {dump} "q" $(touch injected)'
            workspace.mkdir()
            with self.subTest(dump=dump):
                if dump:
                    # dump の出力時には作らず、スクリプトの実行時に作る。
                    result = subprocess.run(["bash", "-c", 'source "$1"; aicontainer dump codex',
                                             "test", str(LAUNCHER)], cwd=workspace, env=self.env,
                                            text=True, capture_output=True, timeout=10)
                    self.assertEqual(result.returncode, 0, result.stderr)
                    self.assertFalse((workspace / ".aicontainer").exists())
                    self.assertFalse((workspace / ".aimount").exists())
                args = self.run_workspace_launcher(workspace, "codex", dump)
                for name in (".aicontainer", ".aimount"):
                    path = workspace / name
                    self.assertTrue(path.is_file() and not path.is_symlink())
                    self.assertTrue(all(line.startswith("#") for line in path.read_text().splitlines()))
                    mounts = [arg for arg in args if f"target={workspace}/{name}" in arg]
                    self.assertEqual(mounts, [f"type=bind,source={path},target={path},readonly"])
                # .aiignore は AI が作っても非表示が増えるだけのため作らない。
                self.assertFalse((workspace / ".aiignore").exists())
                self.assertFalse(any(f"target={workspace}/.aiignore" in arg for arg in args))
                # 作成した設定ファイルは次回の起動でそのまま読め、既定値で起動する。
                args = self.run_workspace_launcher(workspace, "codex", False)
                self.assertEqual(sum(f"target={workspace}/.aimount" in arg for arg in args), 1)

    def test_missing_configs_are_created_only_in_writable_additional_directories(self):
        workspace = self.root / "workspace"
        workspace.mkdir()
        for mode in (":ro", ":rw", ""):
            additional = self.root / f"additional{mode.replace(':', '-')}"
            additional.mkdir()
            (workspace / ".aimount").write_text(f"{additional}:/workspace/additional{mode}\n")
            with self.subTest(mode=mode):
                args = self.run_workspace_launcher(workspace, "codex", False)
                for name in (".aicontainer", ".aimount"):
                    mounts = [arg for arg in args if f"target=/workspace/additional/{name}" in arg]
                    if mode == ":ro":
                        self.assertFalse((additional / name).exists())
                        self.assertEqual(mounts, [])
                    else:
                        self.assertTrue((additional / name).is_file())
                        self.assertEqual(mounts, [
                            f"type=bind,source={additional}/{name},target=/workspace/additional/{name},readonly"])

    def test_non_regular_hook_and_mount_configs_abort_before_docker(self):
        for name in (".aimount", ".aicontainer"):
            for kind in ("directory", "dangling symlink"):
                workspace = self.root / f"workspace {name} {kind}"
                workspace.mkdir()
                if kind == "directory":
                    (workspace / name).mkdir()
                else:
                    (workspace / name).symlink_to(self.root / "missing")
                with self.subTest(name=name, kind=kind):
                    result = subprocess.run(["bash", "-c", 'source "$1"; aicontainer codex',
                                             "test", str(LAUNCHER)], cwd=workspace, env=self.env,
                                            text=True, capture_output=True, timeout=10)
                    self.assertNotEqual(result.returncode, 0)
                    self.assertFalse(self.calls.exists())
                    self.assertFalse((self.root / "missing").exists())

    def test_config_created_by_ai_after_dump_is_not_overwritten_or_followed(self):
        workspace = self.root / "workspace"
        workspace.mkdir()
        result = subprocess.run(["bash", "-c", 'source "$1"; aicontainer dump codex',
                                 "test", str(LAUNCHER)], cwd=workspace, env=self.env,
                                text=True, capture_output=True, timeout=10)
        self.assertEqual(result.returncode, 0, result.stderr)
        script = result.stdout[result.stdout.index("(\n"):]
        target = self.root / "outside"
        for swap in ("symlink", "parent"):
            with self.subTest(swap=swap):
                for name in (".aicontainer", ".aimount"):
                    if (workspace / name).is_symlink() or (workspace / name).exists():
                        (workspace / name).unlink()
                if swap == "symlink":
                    (workspace / ".aimount").symlink_to(target)
                else:
                    workspace.rename(self.root / "moved")
                    (self.root / "elsewhere").mkdir()
                    workspace.symlink_to(self.root / "elsewhere")
                execution = subprocess.run(["bash"], input=script, cwd=self.root, env=self.env,
                                           text=True, capture_output=True, timeout=10)
                self.assertNotEqual(execution.returncode, 0)
                self.assertFalse(target.exists())
                self.assertFalse((self.root / "elsewhere" / ".aicontainer").exists())
                self.assertFalse(self.calls.exists())

    def test_hidden_config_files_are_not_exposed_by_readonly_mounts(self):
        workspace = self.root / "workspace"
        workspace.mkdir()
        additional = self.root / "additional"
        additional.mkdir()
        names = (".aicontainer", ".aimount", ".aiignore")
        for directory in (workspace, additional):
            (directory / ".aicontainer").write_text("")
            (directory / ".aimount").write_text("")
            (directory / ".aiignore").write_text("\n".join(names) + "\n")
        hidden = workspace / "hidden"
        hidden.mkdir()
        for name in names:
            (hidden / name).write_text("")
        with (workspace / ".aiignore").open("a") as ignore:
            ignore.write("hidden\n")
        (workspace / ".aimount").write_text(
            f"{additional}:/workspace/additional\n{hidden}:{hidden}\n")
        for dump in (False, True):
            with self.subTest(dump=dump):
                args = self.run_workspace_launcher(workspace, "codex", dump)
                for destination in (workspace, "/workspace/additional"):
                    for name in names:
                        target = f"target={destination}/{name}"
                        mounts = [arg for arg in args if target in arg]
                        self.assertEqual(mounts, [f"type=bind,source=/dev/null,{target},readonly"])
                self.assertIn(f"type=tmpfs,target={hidden},tmpfs-size=0", args)
                self.assertFalse(any(f"target={hidden}/" in arg for arg in args))

    def test_explicit_config_file_mounts_override_defaults_without_duplicates(self):
        self.config.write_text("")
        (self.root / ".aiignore").write_text("")
        names = (".aicontainer", ".aimount", ".aiignore")
        for mode in ("", ":ro", ":rw"):
            (self.root / ".aimount").write_text("".join(
                f"{self.root}/{name}:{self.root}/{name}{mode}\n" for name in names))
            for dump in (False, True):
                with self.subTest(mode=mode, dump=dump):
                    args = self.run_workspace_launcher(self.root, "codex", dump)
                    for name in names:
                        mount = f"type=bind,source={self.root}/{name},target={self.root}/{name}"
                        if mode == ":ro":
                            mount += ",readonly"
                        mounts = [arg for arg in args if f"target={self.root}/{name}" in arg]
                        self.assertEqual(mounts, [mount])

    def test_aimount_literal_relative_and_absolute_paths_are_not_shell_commands(self):
        workspace = self.root / "workspace 日本語"
        workspace.mkdir()
        for absolute in (False, True):
            for suffix in ("data  日本語", "'single'", '"double"',
                           "$(touch injected)", "`touch injected`"):
                source = workspace / suffix
                source.mkdir(exist_ok=True)
                target = f"/workspace/{suffix}"
                source_text = str(source) if absolute else suffix
                (workspace / ".aimount").write_text(f"{source_text}:{target}\n")
                for dump in (False, True):
                    with self.subTest(absolute=absolute, suffix=suffix, dump=dump):
                        args = self.run_workspace_launcher(workspace, "codex", dump)
                        self.assertIn(f"type=bind,source={source.resolve()},target={target}", args)

    def test_aimount_environment_expansion_preserves_path_bytes_and_required_errors(self):
        workspace = self.root / "workspace"
        workspace.mkdir()
        source = self.root / 'data  日本語 "quotes" $(touch injected)'
        source.mkdir()
        target = "/workspace/data  日本語 'quotes' `touch injected`"
        self.env.update(MOUNT_SOURCE=str(source), MOUNT_TARGET=target)
        for entry in ("$MOUNT_SOURCE:$MOUNT_TARGET", "${MOUNT_SOURCE?}:${MOUNT_TARGET:?missing}",
                      "${MISSING_SOURCE:-$MOUNT_SOURCE}:${MISSING_TARGET:-$MOUNT_TARGET}"):
            (workspace / ".aimount").write_text(entry + "\n")
            for dump in (False, True):
                with self.subTest(entry=entry, dump=dump):
                    args = self.run_workspace_launcher(workspace, "codex", dump)
                    self.assertIn(f"type=bind,source={source},target={target}", args)
        (workspace / ".aimount").write_text("${MISSING_REQUIRED_PATH:?required path}:/workspace/data\n")
        events_before = self.docker_events()
        result = subprocess.run(["bash", "-c", 'source "$1"; aicontainer codex',
                                 "test", str(LAUNCHER)], cwd=workspace, env=self.env,
                                text=True, capture_output=True, timeout=10)
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("required path", result.stdout + result.stderr)
        self.assertEqual(self.docker_events(), events_before)

    def test_aiignore_preserves_workspace_and_additional_mount_target_paths(self):
        workspace = self.root / 'workspace 日本語 "quotes" $(touch injected)'
        workspace.mkdir()
        additional = self.root / "additional data"
        additional.mkdir()
        self.env["MOUNT_SOURCE"] = str(additional)
        target = "/workspace/mounted  日本語 'quote' `touch injected`"
        self.env["MOUNT_TARGET"] = target
        entries = ("hidden  directory $(touch injected)", "secret 'file' `touch injected`")
        for root in (workspace, additional):
            (root / entries[0]).mkdir()
            (root / entries[1]).write_text("secret")
            (root / ".aiignore").write_text("\n".join(entries) + "\n")
        for mode in ("", ":ro", ":rw"):
            (workspace / ".aimount").write_text(f"$MOUNT_SOURCE:$MOUNT_TARGET{mode}\n")
            for dump in (False, True):
                with self.subTest(mode=mode, dump=dump):
                    args = self.run_workspace_launcher(workspace, "codex", dump)
                    for mount_target in (str(workspace), target):
                        self.assertIn(f"type=tmpfs,target={mount_target}/{entries[0]},tmpfs-size=0", args)
                        self.assertIn(f"type=bind,source=/dev/null,target={mount_target}/{entries[1]},readonly", args)

    def test_nested_aiignore_files_are_applied_recursively(self):
        workspace = self.root / "workspace [glob] *?"
        additional = self.root / "additional"
        self.env["MOUNT_SOURCE"] = str(additional)
        for root in (workspace, additional):
            nested = root / "a" / "b [x]" / "line\nbreak"
            nested.mkdir(parents=True)
            (nested / "secret.txt").write_text("secret")
            (nested / ".aiignore").write_text("secret.txt\n")
        (workspace / ".aimount").write_text("$MOUNT_SOURCE:/workspace/additional\n")
        for dump in (False, True):
            with self.subTest(dump=dump):
                args = self.run_workspace_launcher(workspace, "codex", dump)
                for destination in (str(workspace), "/workspace/additional"):
                    target = f"{destination}/a/b [x]/line\nbreak/secret.txt"
                    self.assertIn(f"type=bind,source=/dev/null,target={target},readonly", args)

    def test_aiignore_in_hidden_directories_is_not_scanned_but_git_is(self):
        workspace = self.root / "workspace"
        hidden = workspace / "vendor [1]"
        nested_hidden = workspace / "sub" / "build"
        for directory in (hidden / "pkg", nested_hidden / "pkg", workspace / ".git" / "pkg",
                          workspace / "sub" / "build-other"):
            directory.mkdir(parents=True)
            (directory / "secret.txt").write_text("secret")
            (directory / ".aiignore").write_text("secret.txt\n")
        (workspace / ".aiignore").write_text("vendor [1]\n")
        (workspace / "sub" / ".aiignore").write_text("./build/\n")
        # 非表示のディレクトリの中は読めなくても探索しないため、起動できる。
        os.chmod(hidden, 0)
        self.addCleanup(os.chmod, hidden, 0o755)
        args = self.run_workspace_launcher(workspace, "codex", False)
        self.assertIn(f"type=tmpfs,target={workspace}/vendor [1],tmpfs-size=0", args)
        self.assertIn(f"type=tmpfs,target={workspace}/sub/build,tmpfs-size=0", args)
        self.assertIn(f"type=bind,source=/dev/null,target={workspace}/sub/build-other/secret.txt,readonly", args)
        # .git の中身はコンテナから見え、非表示のディレクトリを移せるため探索する。
        self.assertIn(f"type=bind,source=/dev/null,target={workspace}/.git/pkg/secret.txt,readonly", args)
        for skipped in ("vendor [1]/pkg", "sub/build/pkg"):
            self.assertFalse(any(f"target={workspace}/{skipped}/" in arg for arg in args), skipped)

    def test_newlines_in_directory_names_do_not_prune_other_directories(self):
        workspace = self.root / "workspace"
        for name in ("p\nq", "p", "trail\n"):
            (workspace / name / "h" / "pkg").mkdir(parents=True)
            (workspace / name / "h" / "pkg" / ".aiignore").write_text("secret.txt\n")
            (workspace / name / "h" / "pkg" / "secret.txt").write_text("secret")
        (workspace / "p\nq" / ".aiignore").write_text("h\n")
        (workspace / "trail\n" / ".aiignore").write_text("h\n")
        args = self.run_workspace_launcher(workspace, "codex", False)
        for name in ("p\nq", "trail\n"):
            self.assertIn(f"type=tmpfs,target={workspace}/{name}/h,tmpfs-size=0", args)
            self.assertFalse(any(f"target={workspace}/{name}/h/" in arg for arg in args), name)
        self.assertIn(f"type=bind,source=/dev/null,target={workspace}/p/h/pkg/secret.txt,readonly", args)

    def test_nested_aiignore_files_are_readonly_unless_hidden_or_overlapped(self):
        workspace = self.root / "workspace"
        additional = self.root / "additional"
        for directory in (workspace / "sub", workspace / "hidden", workspace / "over",
                          additional / "deep"):
            directory.mkdir(parents=True)
            (directory / ".aiignore").write_text("secret\n")
        (workspace / ".aiignore").write_text("hidden\n")
        (workspace / ".aimount").write_text(
            f"{additional}:/workspace/additional\n{additional}:{workspace}/over\n")
        for dump in (False, True):
            with self.subTest(dump=dump):
                args = self.run_workspace_launcher(workspace, "codex", dump)
                for source, target in ((workspace / "sub", workspace / "sub"),
                                       (additional / "deep", "/workspace/additional/deep"),
                                       (additional / "deep", f"{workspace}/over/deep")):
                    mount = f"type=bind,source={source}/.aiignore,target={target}/.aiignore,readonly"
                    self.assertEqual(args.count(mount), 1, args)
                self.assertFalse(any(f"target={workspace}/hidden/.aiignore" in arg for arg in args))
                # .aimount で重ねた場所に、ワークスペース側の .aiignore を被せない。
                self.assertFalse(any(f"source={workspace}/over/.aiignore" in arg for arg in args))

    def test_prune_list_of_one_mount_does_not_skip_another_mount(self):
        workspace = self.root / "workspace"
        workspace.mkdir()
        data = self.root / "data"
        (data / "big" / "inner").mkdir(parents=True)
        (data / ".aiignore").write_text("big/inner\n")
        (data / "big" / "inner" / ".aiignore").write_text("secret\n")
        (data / "big" / "inner" / "secret").write_text("secret")
        (workspace / ".aimount").write_text(f"{data}:/mnt/data\n{data}/big:/mnt/big\n")
        args = self.run_workspace_launcher(workspace, "codex", False)
        self.assertIn("type=tmpfs,target=/mnt/data/big/inner,tmpfs-size=0", args)
        self.assertIn("type=bind,source=/dev/null,target=/mnt/big/inner/secret,readonly", args)

    def test_symlinked_aiignore_aborts_before_docker(self):
        workspace = self.root / "workspace"
        (workspace / "sub").mkdir(parents=True)
        (workspace / "rules").write_text("key\n")
        for path in (workspace / "sub" / ".aiignore", workspace / ".aiignore"):
            with self.subTest(path=path):
                # リンク先のホストのファイルをマウントさせない。
                path.symlink_to(workspace / "rules")
                try:
                    result = subprocess.run(["bash", "-c", 'source "$1"; aicontainer codex',
                                             "test", str(LAUNCHER)], cwd=workspace, env=self.env,
                                            text=True, capture_output=True, timeout=10)
                finally:
                    path.unlink()
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("シンボリックリンクは使えない", result.stderr)
                self.assertFalse(self.calls.exists())

    def test_dump_aborts_when_config_file_is_swapped_after_scan(self):
        workspace = self.root / 'workspace "q" $(touch injected)'
        (workspace / "x").mkdir(parents=True)
        (workspace / "x" / ".aiignore").write_text("secret\n")
        secret = self.root / "id_rsa"
        secret.write_text("secret")
        result = subprocess.run(["bash", "-c", 'source "$1"; aicontainer dump codex',
                                 "test", str(LAUNCHER)], cwd=workspace, env=self.env,
                                text=True, capture_output=True, timeout=10)
        self.assertEqual(result.returncode, 0, result.stderr)
        script = result.stdout[result.stdout.index("(\n"):]
        for swap in ("file", "parent"):
            with self.subTest(swap=swap):
                if swap == "file":
                    (workspace / "x" / ".aiignore").unlink()
                    (workspace / "x" / ".aiignore").symlink_to(secret)
                else:
                    (workspace / "x" / ".aiignore").unlink()
                    (workspace / "x").rename(workspace / "moved")
                    (workspace / "elsewhere").mkdir()
                    (workspace / "elsewhere" / ".aiignore").symlink_to(secret)
                    (workspace / "x").symlink_to("elsewhere")
                execution = subprocess.run(["bash"], input=script, cwd=workspace, env=self.env,
                                           text=True, capture_output=True, timeout=10)
                self.assertNotEqual(execution.returncode, 0)
                self.assertIn("スキャン後に変わった", execution.stderr)
                self.assertFalse(self.calls.exists())
                self.assertFalse((workspace / "injected").exists())

    def test_symlinked_hook_and_mount_configs_abort_in_writable_directories(self):
        (self.root / "empty").write_text("")
        for name in (".aimount", ".aicontainer"):
            workspace = self.root / f"workspace{name}"
            workspace.mkdir()
            (workspace / name).symlink_to(self.root / "empty")
            with self.subTest(name=name):
                result = subprocess.run(["bash", "-c", 'source "$1"; aicontainer codex',
                                         "test", str(LAUNCHER)], cwd=workspace, env=self.env,
                                        text=True, capture_output=True, timeout=10)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("シンボリックリンク", result.stderr)
                self.assertFalse(self.calls.exists())

    def test_symlinked_configs_in_readonly_directories_are_not_mounted(self):
        workspace = self.root / "workspace"
        workspace.mkdir()
        additional = self.root / "additional"
        additional.mkdir()
        (self.root / "empty").write_text("")
        (additional / ".aicontainer").symlink_to(self.root / "empty")
        (workspace / ".aimount").write_text(f"{additional}:/workspace/additional:ro\n")
        args = self.run_workspace_launcher(workspace, "codex", False)
        self.assertFalse(any("target=/workspace/additional/.aicontainer" in arg for arg in args))

    def test_configs_reachable_through_other_writable_mounts_are_readonly_there_too(self):
        workspace = self.root / 'proj "q" $(touch injected)'
        sub = workspace / "sub"
        sub.mkdir(parents=True)
        (sub / ".aiignore").write_text("")
        nested = sub / "deep"
        nested.mkdir()
        (nested / ".aiignore").write_text("")
        (workspace / ".aimount").write_text(f"{sub}:/sub\n{workspace}:/alias\n")
        for dump in (False, True):
            with self.subTest(dump=dump):
                args = self.run_workspace_launcher(workspace, "codex", dump)
                expected = {
                    # 同じディレクトリを別の場所にも rw で渡すと、そちらにも読み取り専用で重ねる。
                    f"{workspace}/.aicontainer": ("/alias/.aicontainer",),
                    f"{workspace}/.aimount": ("/alias/.aimount",),
                    # ワークスペース内の追加マウントの設定ファイルは、他のマウント先からも見える。
                    f"{sub}/.aicontainer": (f"{workspace}/sub/.aicontainer", "/alias/sub/.aicontainer"),
                    f"{sub}/.aiignore": (f"{workspace}/sub/.aiignore", "/alias/sub/.aiignore"),
                    f"{nested}/.aiignore": (f"{workspace}/sub/deep/.aiignore", "/sub/deep/.aiignore",
                                            "/alias/sub/deep/.aiignore"),
                }
                for source, aliases in expected.items():
                    for alias in aliases:
                        mounts = [arg for arg in args if f",target={alias}," in arg
                                  or arg.endswith(f",target={alias}")]
                        self.assertEqual(mounts, [f"type=bind,source={source},target={alias},readonly"])

    def test_writable_parent_of_workspace_aborts_unless_readonly_or_overlapped(self):
        grandparent = self.root / 'gp "q" $(touch injected)'
        workspace = grandparent / "parent" / "proj"
        workspace.mkdir(parents=True)
        cases = {
            "rw": (f"{grandparent}:/ws\n", False),
            "rw-symlink": (f"{self.root}/link:/ws\n", False),
            "ro": (f"{grandparent}:/ws:ro\n", True),
            # マウント先の直下の1階層目がマウントで覆われていれば、移動できない。
            "overlapped-first": (f"{grandparent}:/ws\n{grandparent}/parent:/ws/parent:ro\n", True),
            "hidden-first": (f"{grandparent}:/ws\n", True),
            # 中にマウントや非表示を含むディレクトリは移動できるため、深い階層では防げない。
            "overlapped-deep": (f"{grandparent}:/ws\n{workspace}:/ws/parent/proj\n", False),
            "hidden-deep": (f"{grandparent}:/ws\n", False),
            # ホストと同じパスに渡すと、1階層目がワークスペース自体のマウント先と重なる。
            "same-path-parent": (f"{workspace.parent}:{workspace.parent}\n", True),
            "same-path-grandparent": (f"{grandparent}:{grandparent}\n", False),
        }
        (self.root / "link").symlink_to(grandparent)
        for name, (lines, ok) in cases.items():
            with self.subTest(case=name):
                hidden = {"hidden-first": "parent\n", "hidden-deep": "parent/proj\n"}
                (grandparent / ".aiignore").write_text(hidden.get(name, ""))
                (workspace / ".aimount").write_text(lines)
                if self.calls.exists():
                    self.calls.unlink()
                if ok:
                    self.run_workspace_launcher(workspace, "codex", False)
                    continue
                result = subprocess.run(["bash", "-c", 'source "$1"; aicontainer codex',
                                         "test", str(LAUNCHER)], cwd=workspace, env=self.env,
                                        text=True, capture_output=True, timeout=10)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn(":ro を付けてください", result.stderr)
                self.assertFalse(self.calls.exists())
                self.assertFalse((workspace / "injected").exists())

    def test_aliases_hidden_or_overlapped_by_other_mounts_are_not_covered(self):
        workspace = self.root / "proj"
        sub = workspace / "sub"
        sub.mkdir(parents=True)
        other = self.root / "other"
        other.mkdir()
        (workspace / ".aiignore").write_text("sub/.aimount\n")
        (sub / ".aimount").write_text("")
        for overlap in (False, True):
            with self.subTest(overlap=overlap):
                lines = f"{workspace}:/alias\n{sub}:/sub\n" + (f"{other}:/alias/sub:ro\n" if overlap else "")
                (workspace / ".aimount").write_text(lines)
                args = self.run_workspace_launcher(workspace, "codex", False)
                # 非表示にしたパスは /dev/null のまま、設定ファイルで再公開しない。
                self.assertEqual([arg for arg in args if f"target={workspace}/sub/.aimount" in arg],
                                 [f"type=bind,source=/dev/null,target={workspace}/sub/.aimount,readonly"])
                covered = [arg for arg in args if "target=/alias/sub/.aicontainer" in arg]
                if overlap:
                    # 別のマウントが重なる場所には、このディレクトリの設定ファイルを置かない。
                    self.assertEqual(covered, [])
                else:
                    self.assertEqual(covered, [
                        f"type=bind,source={sub}/.aicontainer,target=/alias/sub/.aicontainer,readonly"])

    def test_parent_relative_entries_are_cleaned_like_docker(self):
        workspace = self.root / "workspace"
        for directory in ("b", "c"):
            (workspace / directory).mkdir(parents=True)
        (workspace / "c" / ".aiignore").write_text("secret\n")
        (workspace / "b" / ".aiignore").write_text("../c\n")
        args = self.run_workspace_launcher(workspace, "codex", False)
        self.assertIn(f"type=tmpfs,target={workspace}/c,tmpfs-size=0", args)
        # 非表示のディレクトリの中に読み取り専用マウントを作らない。
        self.assertFalse(any(f"target={workspace}/c/" in arg for arg in args))

    def test_aimount_target_with_trailing_slash_is_treated_as_overlap(self):
        workspace = self.root / "workspace"
        (workspace / "x" / "sub").mkdir(parents=True)
        (workspace / "x" / "sub" / ".aiignore").write_text("secret\n")
        other = self.root / "other"
        other.mkdir()
        (workspace / ".aimount").write_text(f"{other}:{workspace}//x/\n")
        args = self.run_workspace_launcher(workspace, "codex", False)
        self.assertIn(f"type=bind,source={other},target={workspace}/x", args)
        self.assertFalse(any(f"target={workspace}/x/sub/.aiignore" in arg for arg in args))

    def test_same_path_written_differently_is_hidden_once(self):
        workspace = self.root / "workspace"
        (workspace / "sub" / "x").mkdir(parents=True)
        (workspace / ".aiignore").write_text("sub//x/\n./sub/x\n")
        (workspace / "sub" / ".aiignore").write_text("x\n")
        args = self.run_workspace_launcher(workspace, "codex", False)
        targets = [arg for arg in args if arg.startswith(f"type=tmpfs,target={workspace}/sub/x")]
        self.assertEqual(targets, [f"type=tmpfs,target={workspace}/sub/x,tmpfs-size=0"])

    def test_broken_or_unreadable_aiignore_aborts_before_docker(self):
        workspace = self.root / "workspace"
        (workspace / "a").mkdir(parents=True)
        (workspace / "z").mkdir()
        (workspace / "z" / ".aiignore").write_text("x\n")
        cases = [("dangling nested", workspace / "a" / ".aiignore", "symlink"),
                 ("dangling root", workspace / ".aiignore", "symlink")]
        if os.geteuid() != 0:
            cases.append(("unreadable nested", workspace / "a" / ".aiignore", "chmod"))
        for name, path, kind in cases:
            with self.subTest(case=name):
                if kind == "symlink":
                    path.symlink_to("missing")
                else:
                    path.write_text("x\n")
                    os.chmod(path, 0)
                try:
                    result = subprocess.run(["bash", "-c", 'source "$1"; aicontainer codex',
                                             "test", str(LAUNCHER)], cwd=workspace, env=self.env,
                                            text=True, capture_output=True, timeout=10)
                finally:
                    path.unlink()
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("起動を中止します", result.stderr)
                self.assertFalse(self.calls.exists())

    @unittest.skipIf(os.geteuid() == 0, "root は権限のないディレクトリも読める")
    def test_unreadable_directory_aborts_before_docker(self):
        workspace = self.root / "workspace"
        locked = workspace / "locked"
        locked.mkdir(parents=True)
        os.chmod(locked, 0)
        self.addCleanup(os.chmod, locked, 0o755)
        for command in (("codex",), ("dump", "codex")):
            with self.subTest(command=command):
                result = subprocess.run(["bash", "-c", 'source "$1"; aicontainer "${@:2}"',
                                         "test", str(LAUNCHER), *command], cwd=workspace,
                                        env=self.env, text=True, capture_output=True, timeout=10)
                self.assertNotEqual(result.returncode, 0)
                self.assertIn("最後まで確認できなかった", result.stderr)
                self.assertFalse(self.calls.exists())


if __name__ == "__main__":
    unittest.main()
