"""コンテナ初期化とコマンド起動を、sudo・Dockerなしで検証する。"""

import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

from entrypoint_fixture import GO_AVAILABLE, make_entrypoint


@unittest.skipUnless(GO_AVAILABLE, "Go コンパイラが未導入のため、Go バイナリの動作テストを省略")
class EntrypointTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="ai entrypoint 日本語 ")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.runner = make_entrypoint(self.root)
        self.events = self.root / "events.jsonl"
        sudo = self.root / "sudo"
        sudo.write_text(f"#!{sys.executable}\n" + '''
import json, os, pathlib, sys
with pathlib.Path(os.environ["ENTRYPOINT_TEST_EVENTS"]).open("a") as events:
    events.write(json.dumps({"firewall": sys.argv[1:]}) + "\\n")
sys.exit(int(os.environ.get("ENTRYPOINT_TEST_FIREWALL_EXIT", "0")))
''')
        sudo.chmod(0o755)
        self.command = self.root / "mock command"
        self.command.write_text(f"#!{sys.executable}\n" + '''
import json, os, pathlib, sys
with pathlib.Path(os.environ["ENTRYPOINT_TEST_EVENTS"]).open("a") as events:
    events.write(json.dumps({"arguments": sys.argv[1:], "pid": os.getpid(),
                            "cwd": os.getcwd(), "stdin": sys.stdin.read(),
                            "existing": os.environ["ENTRYPOINT_TEST_EXISTING"]}) + "\\n")
print("command stdout")
print("command stderr", file=sys.stderr)
sys.exit(17)
''')
        self.command.chmod(0o755)
        self.env = dict(os.environ, PATH=f"{self.root}:{os.environ['PATH']}",
                        ENTRYPOINT_TEST_EVENTS=str(self.events), ENTRYPOINT_TEST_EXISTING="kept")
        self.env.pop("FIREWALL_MODE", None)

    def run_entrypoint(self, *arguments):
        process = subprocess.Popen([str(self.runner), *arguments], cwd=self.root, env=self.env,
                                   stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        stdout, stderr = process.communicate("stdin payload\n", timeout=10)
        events = [json.loads(line) for line in self.events.read_text().splitlines()]
        return process, stdout, stderr, events

    def test_initialization_precedes_command_and_preserves_pid_and_arguments(self):
        extra = ["two words", "", "日本語\nnext", "$(touch injected)", "`touch injected`"]
        for mode in (None, "codex"):
            for command in (str(self.command), self.command.name):
                with self.subTest(mode=mode, command=command):
                    self.events.unlink(missing_ok=True)
                    if mode is not None:
                        self.env["FIREWALL_MODE"] = mode
                    process, stdout, stderr, events = self.run_entrypoint(command, *extra)
                    self.assertEqual(process.returncode, 17, stdout + stderr)
                    self.assertEqual(events[0], {"firewall": ["/usr/local/lib/aicontainer/entrypoint", "--init-firewall", mode or "claude"]})
                    self.assertEqual(events[1], {"arguments": extra, "pid": process.pid,
                                                "cwd": str(self.root), "stdin": "stdin payload\n", "existing": "kept"})
                    self.assertIn("Firewall initialization complete", stdout)
                    self.assertTrue(stdout.endswith("command stdout\n"), stdout)
                    self.assertEqual(stderr, "command stderr\n")
                    self.assertFalse((self.root / "injected").exists())

    def test_failed_firewall_prevents_command(self):
        self.env["ENTRYPOINT_TEST_FIREWALL_EXIT"] = "23"
        process, stdout, stderr, events = self.run_entrypoint(str(self.command))
        self.assertEqual(process.returncode, 1)
        self.assertEqual(len(events), 1)
        self.assertNotIn("initialization complete", stdout)
        self.assertIn("Firewall initialization failed", stderr)

    def test_missing_command_reports_failure(self):
        process, stdout, stderr, events = self.run_entrypoint("no-such-aicontainer-command")
        self.assertEqual(process.returncode, 127, stdout + stderr)
        self.assertEqual(len(events), 1)
        self.assertIn("コマンドを起動できません", stderr)


if __name__ == "__main__":
    unittest.main()
