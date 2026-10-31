"""起動プロファイルの引数・環境変数を、ネットワークなしで実 CLI の代役へ渡す。"""

import json
import os
import pty
from pathlib import Path
import select
import signal
import subprocess
import sys
import tempfile
import time
import unittest

from entrypoint_fixture import GO_AVAILABLE, make_entrypoint


@unittest.skipUnless(GO_AVAILABLE, "Go コンパイラが未導入のため、Go バイナリの動作テストを省略")
class LaunchProfileTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="ai profile 日本語 ")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.bin = self.root / "tool bin"
        self.bin.mkdir()
        self.profile = self.root / "profile with spaces.json"
        self.record = self.root / "received.json"
        self.secret = "secret-token-for-profile-tests"
        mock = f"#!{sys.executable}\n" + '''
import json, os, pathlib, sys
pathlib.Path(os.environ["PROFILE_TEST_RECORD"]).write_text(json.dumps({
    "arguments": sys.argv[1:], "token": os.environ.get("MASTERDATAEDITOR_MCP_TOKEN"),
    "cwd": os.getcwd(), "stdin": sys.stdin.read(), "existing": os.environ["PROFILE_TEST_EXISTING"]
}))
print("tool stdout")
print("tool stderr", file=sys.stderr)
sys.exit(17)
'''
        for tool in ("claude", "codex"):
            path = self.bin / tool
            path.write_text(mock)
            path.chmod(0o755)
        self.prompt = self.root / "system-prompt.md"
        self.prompt.write_text('Container instructions with "quotes"\n')
        self.runner = make_entrypoint(self.root, prompt=self.prompt, tool_directory=self.bin)
        self.env = dict(os.environ, PROFILE_TEST_RECORD=str(self.record),
                        PROFILE_TEST_EXISTING="kept", AICONTAINER_CODEX_MODE="restricted")

    def run_profile(self, profile, tool="codex", *arguments):
        self.profile.write_text(json.dumps(profile))
        return subprocess.run([str(self.runner), "--launch-profile", str(self.profile), tool, *arguments],
                              cwd=self.root, env=self.env, input="stdin payload\n",
                              text=True, capture_output=True)

    def test_arguments_environment_stdio_and_exit_status_are_preserved(self):
        extra = ["--mcp-config", "two words", "", '"quoted"',
                 "$(touch injected)", "`touch injected`", "日本語\nnext"]
        for tool in ("claude", "codex"):
            with self.subTest(tool=tool):
                result = self.run_profile({"arguments": extra, "environment": {
                    "MASTERDATAEDITOR_MCP_TOKEN": self.secret}}, tool, "--continue")
                self.assertEqual(result.returncode, 17, result.stdout + result.stderr)
                self.assertEqual(result.stdout, "tool stdout\n")
                log, tool_stderr = result.stderr.splitlines()
                self.assertTrue(log.startswith("aicontainer: exec: "))
                self.assertNotIn(self.secret, log)
                self.assertEqual(tool_stderr, "tool stderr")
                record = json.loads(self.record.read_text())
                if tool == "claude":
                    injected = ["--append-system-prompt-file", str(self.prompt)]
                else:
                    injected = ["-c", "developer_instructions=" + json.dumps(self.prompt.read_text()),
                                "-c", 'web_search="disabled"', "-c", "features.apps=false",
                                "-c", "features.worktrees=false", "--no-daemon"]
                self.assertEqual(record["arguments"], [*injected, "--continue", *extra])
                self.assertEqual(record["token"], self.secret)
                self.assertEqual(record["existing"], "kept")
                self.assertEqual(record["cwd"], str(self.root))
                self.assertEqual(record["stdin"], "stdin payload\n")
        self.assertFalse((self.root / "injected").exists())

    def test_invalid_profiles_and_tools_do_not_launch_or_print_secret_values(self):
        invalid = [None, [], {}, {"arguments": [], "environment": {}, "extra": self.secret},
                   {"arguments": [42], "environment": {}},
                   {"arguments": [None], "environment": {}},
                   {"arguments": None, "environment": {}},
                   {"Arguments": [], "environment": {}},
                   {"arguments": ["\0"], "environment": {}},
                   {"arguments": [], "environment": {"NOT VALID": self.secret}},
                   {"arguments": [], "environment": {"TOKEN": 42}},
                   {"arguments": [], "environment": {"TOKEN": None}},
                   {"arguments": [], "environment": {"TOKEN": "\0"}},
                   {"arguments": [], "environment": []},
                   {"arguments": [""] * 1001, "environment": {}},
                   {"arguments": [], "environment": {f"VAR_{i}": "" for i in range(1001)}},
                   {"arguments": [self.secret + "x" * 1048576], "environment": {}}]
        for profile in invalid:
            with self.subTest(profile=profile):
                result = self.run_profile(profile)
                self.assertNotEqual(result.returncode, 0)
                self.assertFalse(self.record.exists())
                self.assertNotIn(self.secret, result.stdout + result.stderr)
        result = self.run_profile({"arguments": [], "environment": {}}, "bash")
        self.assertNotEqual(result.returncode, 0)
        self.assertFalse(self.record.exists())

    def test_malformed_and_missing_files_do_not_echo_contents(self):
        self.profile.write_text('{"arguments": ["' + self.secret + '"]')
        for existing in (True, False):
            if not existing:
                self.profile.unlink()
            result = subprocess.run([str(self.runner), "--launch-profile", str(self.profile), "codex"],
                                    env=self.env, text=True, capture_output=True)
            self.assertNotEqual(result.returncode, 0)
            self.assertNotIn(self.secret, result.stdout + result.stderr)
            self.assertFalse(self.record.exists())

    def test_tool_startup_failures_do_not_echo_secret_values(self):
        result = self.run_profile({"arguments": [], "environment": {"TOKEN": self.secret + "x" * 140000}})
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("コマンドを起動できません", result.stderr)
        self.assertNotIn(self.secret, result.stdout + result.stderr)
        self.assertFalse(self.record.exists())
        (self.bin / "codex").unlink()
        result = self.run_profile({"arguments": [self.secret], "environment": {}})
        self.assertNotEqual(result.returncode, 0)
        self.assertIn("コマンドを起動できません", result.stderr)
        self.assertNotIn(self.secret, result.stdout + result.stderr)
        self.assertFalse(self.record.exists())

    def run_terminal_signal(self, signal_to_parent):
        tool = self.bin / "codex"
        tool.write_text(f"#!{sys.executable}\n" + '''
import signal, sys
def interrupt(signum, frame):
    print("TOOL_INTERRUPT", flush=True)
def terminate(signum, frame):
    print("TOOL_TERMINATE", flush=True)
    sys.exit(17)
signal.signal(signal.SIGINT, interrupt)
signal.signal(signal.SIGTERM, terminate)
print("TOOL_READY", flush=True)
while True:
    signal.pause()
''')
        tool.chmod(0o755)
        self.profile.write_text(json.dumps({"arguments": [], "environment": {}}))
        pid, terminal = pty.fork()
        if pid == 0:
            os.chdir(self.root)
            command = [str(self.runner), "--launch-profile", str(self.profile), "codex"]
            os.execvpe(command[0], command, self.env)
        received = bytearray()

        def read_until(marker, seconds):
            deadline = time.monotonic() + seconds
            while time.monotonic() < deadline:
                if marker is not None and marker in received:
                    return
                ready, _, _ = select.select([terminal], [], [], min(0.05, max(0, deadline - time.monotonic())))
                if ready:
                    try:
                        value = os.read(terminal, 4096)
                    except OSError:
                        return
                    if not value:
                        return
                    received.extend(value)

        try:
            read_until(b"TOOL_READY", 5)
            self.assertIn(b"TOOL_READY", received)
            if signal_to_parent:
                os.kill(pid, signal.SIGTERM)
                read_until(b"TOOL_TERMINATE", 5)
                self.assertEqual(received.count(b"TOOL_TERMINATE"), 1)
            else:
                # プロセス置換後の CLI が、端末の SIGINT を 1 回だけ受け取る。
                os.write(terminal, b"\x03")
                read_until(b"TOOL_INTERRUPT", 5)
                self.assertIn(b"TOOL_INTERRUPT", received)
                read_until(None, 0.5)
                self.assertEqual(received.count(b"TOOL_INTERRUPT"), 1, received.decode(errors="replace"))
        finally:
            try:
                os.killpg(pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            os.close(terminal)
            os.waitpid(pid, 0)

    def test_terminal_control_c_reaches_tool_once(self):
        self.run_terminal_signal(False)

    def test_sigterm_sent_only_to_parent_reaches_tool(self):
        self.run_terminal_signal(True)


if __name__ == "__main__":
    unittest.main()
