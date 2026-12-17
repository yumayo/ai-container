""".aiignore で隠したパスを、コンテナ内の Git の変更から除外する処理を検証する。"""

import json
import os
from pathlib import Path
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import unittest

from entrypoint_fixture import GO_AVAILABLE, make_entrypoint

GIT_AVAILABLE = shutil.which("git") is not None


def git(repository, *arguments, stdin=None):
    return subprocess.run(["git", "-c", "user.name=test", "-c", "user.email=test@example.invalid", *arguments],
                          cwd=repository, input=stdin, text=True, capture_output=True, check=True).stdout


def tags(repository):
    entries = git(repository, "ls-files", "-z", "-t").split("\0")
    return {entry[2:]: entry[0] for entry in entries if entry}


@unittest.skipUnless(GO_AVAILABLE and GIT_AVAILABLE, "Go か Git が未導入のため、Git の除外のテストを省略")
class EntrypointGitTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(prefix="ai entrypoint git 日本語 ")
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.hidden = self.root / "hidden-paths"
        self.runner = make_entrypoint(self.root, hidden_paths=self.hidden)
        self.events = self.root / "events.jsonl"
        sudo = self.root / "sudo"
        sudo.write_text("#!/bin/sh\nexit 0\n")
        sudo.chmod(0o755)
        # AI ツールの代わりに、コンテナ内で見える Git の状態を記録する。
        self.command = self.root / "mock-command"
        self.command.write_text(f"#!{sys.executable}\n" + '''
import json, os, pathlib, subprocess, sys, time
status = subprocess.run(["git", "status", "--porcelain"], capture_output=True, text=True).stdout
diff = subprocess.run(["git", "diff", "--name-only"], capture_output=True, text=True).stdout
with pathlib.Path(os.environ["ENTRYPOINT_TEST_EVENTS"]).open("a") as events:
    events.write(json.dumps({"status": status, "diff": diff, "pid": os.getpid()}) + "\\n")
if len(sys.argv) > 1 and sys.argv[1] == "sleep":
    time.sleep(30)
sys.exit(17)
''')
        self.command.chmod(0o755)
        self.env = dict(os.environ, PATH=f"{self.root}:{os.environ['PATH']}", ENTRYPOINT_TEST_EVENTS=str(self.events),
                        GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull)
        self.env.pop("FIREWALL_MODE", None)

        self.repository = self.root / "repo 日本語"
        (self.repository / "dir" / "nested").mkdir(parents=True)
        for name in ("secret.txt", "public.txt", "dir/a.txt", "dir/nested/b.txt", "dir/user.txt", "secret.txt.bak"):
            (self.repository / name).write_text(name + "\n")
        git(self.repository, "init", "-q")
        git(self.repository, "add", ".")
        git(self.repository, "commit", "-q", "-m", "initial")
        # 利用者が自分で立てた skip-worktree は、隠したパスの中でも触らない。
        git(self.repository, "update-index", "--skip-worktree", "dir/user.txt")
        # コンテナ内の見え方を再現する。ファイルは空に、ディレクトリは空になる。
        (self.repository / "secret.txt").write_text("")
        shutil.rmtree(self.repository / "dir")
        (self.repository / "dir").mkdir()
        self.hidden.write_text(json.dumps([str(self.repository / "secret.txt"), str(self.repository / "dir")]))

    def start(self, *arguments):
        return subprocess.Popen([str(self.runner), str(self.command), *arguments], cwd=self.repository, env=self.env,
                                stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)

    def events_list(self):
        return [json.loads(line) for line in self.events.read_text().splitlines()]

    def record(self):
        return self.repository / ".git" / "aicontainer-skip-worktree"

    def test_hidden_paths_are_excluded_while_running_and_restored_after_exit(self):
        process = self.start()
        stdout, stderr = process.communicate(timeout=30)
        self.assertEqual(process.returncode, 17, stdout + stderr)
        event = self.events_list()[0]
        self.assertEqual(event["status"], "")
        self.assertEqual(event["diff"], "")
        self.assertNotEqual(event["pid"], process.pid)
        self.assertIn("隠したパスを Git の変更から除外しました: 3 件", stdout)
        # 終了後は、ホストの Git で隠したパスの変更を確認できる状態に戻る。
        self.assertEqual(tags(self.repository), {"secret.txt": "H", "public.txt": "H", "dir/a.txt": "H",
                                                 "dir/nested/b.txt": "H", "dir/user.txt": "S", "secret.txt.bak": "H"})
        self.assertFalse(self.record().exists())
        self.assertIn(" M secret.txt", git(self.repository, "status", "--porcelain"))

    def test_changes_outside_hidden_paths_remain_visible(self):
        (self.repository / "public.txt").write_text("changed\n")
        (self.repository / "secret.txt.bak").write_text("changed\n")
        process = self.start()
        process.communicate(timeout=30)
        self.assertEqual(self.events_list()[0]["status"], " M public.txt\n M secret.txt.bak\n")

    def test_leftover_record_is_cleared_on_exit(self):
        # 前回の異常終了で残ったビットと記録を再現する。
        git(self.repository, "update-index", "--skip-worktree", "public.txt")
        self.record().write_text("public.txt\0missing.txt\0")
        process = self.start()
        process.communicate(timeout=30)
        self.assertEqual(tags(self.repository)["public.txt"], "H")
        self.assertEqual(tags(self.repository)["dir/user.txt"], "S")
        self.assertFalse(self.record().exists())

    def test_bits_are_restored_even_if_record_is_removed(self):
        # AI が記録ファイルを消しても、起動時に立てたビットは終了時に解除する。
        self.command.write_text(f"#!/bin/sh\nrm -f '{self.record()}'\nexit 3\n")
        process = self.start()
        stdout, stderr = process.communicate(timeout=30)
        self.assertEqual(process.returncode, 3, stdout + stderr)
        self.assertEqual(tags(self.repository)["secret.txt"], "H")
        self.assertEqual(tags(self.repository)["dir/a.txt"], "H")

    def test_termination_request_is_forwarded_and_bits_are_restored(self):
        process = self.start("sleep")
        deadline = time.monotonic() + 20
        while not (self.events.exists() and self.events.read_text()):
            self.assertLess(time.monotonic(), deadline)
            time.sleep(0.05)
        process.send_signal(signal.SIGTERM)
        stdout, stderr = process.communicate(timeout=30)
        self.assertEqual(process.returncode, 128 + signal.SIGTERM, stdout + stderr)
        self.assertEqual(tags(self.repository)["secret.txt"], "H")
        self.assertFalse(self.record().exists())

    def test_configured_fsmonitor_is_not_executed(self):
        # 前回の AI が .git/config に外部コマンドを仕込んでも、起動処理の git では実行しない。
        marker = self.root / "fsmonitor-ran"
        hook = self.root / "fsmonitor"
        hook.write_text(f"#!/bin/sh\ntouch '{marker}'\nexit 1\n")
        hook.chmod(0o755)
        git(self.repository, "config", "core.fsmonitor", str(hook))
        self.env["PATH"] = f"{self.root}:/usr/bin:/bin"
        process = subprocess.Popen([str(self.runner), "true"], cwd=self.repository, env=self.env,
                                   stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        stdout, stderr = process.communicate(timeout=30)
        self.assertEqual(process.returncode, 0, stdout + stderr)
        self.assertFalse(marker.exists())
        self.assertEqual(tags(self.repository)["secret.txt"], "H")

    def test_repository_hooks_are_not_executed(self):
        marker = self.root / "hook-ran"
        hook = self.repository / ".git" / "hooks" / "post-index-change"
        hook.write_text(f"#!/bin/sh\ntouch '{marker}'\n")
        hook.chmod(0o755)
        # git status も index を書いてフックを起動するため、git を使わないコマンドで確かめる。
        process = subprocess.Popen([str(self.runner), "true"], cwd=self.repository, env=self.env,
                                   stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        stdout, stderr = process.communicate(timeout=30)
        self.assertEqual(process.returncode, 0, stdout + stderr)
        self.assertIn("除外しました: 3 件", stdout)
        self.assertFalse(marker.exists())
        self.assertEqual(tags(self.repository)["secret.txt"], "H")

    def test_paths_outside_repository_are_ignored(self):
        outside = self.root / "outside"
        outside.mkdir()
        self.hidden.write_text(json.dumps([str(outside / "secret.txt")]))
        process = subprocess.Popen([str(self.runner), str(self.command)], cwd=outside, env=self.env,
                                   stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)
        stdout, stderr = process.communicate(timeout=30)
        self.assertEqual(process.returncode, 17, stdout + stderr)
        # 後始末が不要なら、従来どおりコマンドに置き換わる。
        self.assertEqual(self.events_list()[0]["pid"], process.pid)

    def test_unreadable_list_does_not_block_launch(self):
        self.hidden.write_text("not json")
        process = self.start()
        stdout, stderr = process.communicate(timeout=30)
        self.assertEqual(process.returncode, 17, stdout + stderr)
        self.assertIn("隠したパスの一覧を読めない", stdout)
        self.assertEqual(self.events_list()[0]["pid"], process.pid)


if __name__ == "__main__":
    unittest.main()
