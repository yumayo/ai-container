"""CLI の配置先をテスト用に差し替え、Go バイナリをビルドする。"""

import json
import os
from pathlib import Path
import shutil
import subprocess


SOURCE = Path(__file__).resolve().parents[1] / "docker/aicontainer"
GO_AVAILABLE = shutil.which("go") is not None


def make_entrypoint(root, *, prompt=None, tool_directory=None, firewall_directory=None, hidden_paths=None):
    source = (SOURCE / "entrypoint.go").read_text()
    firewall_paths = [] if firewall_directory is None else [
        ("firewallDNSFile", "/etc/aicontainer/dns", firewall_directory / "dns"),
        ("firewallIPsFile", "/etc/aicontainer/ips", firewall_directory / "ips"),
        ("firewallHostsFile", "/etc/hosts", firewall_directory / "hosts"),
    ]
    for name, original, replacement in (("promptFile", "/etc/aicontainer/system-prompt.md", prompt),
                                         ("toolDirectory", "/usr/local/lib/aicontainer/bin", tool_directory),
                                         ("hiddenPathsFile", "/etc/aicontainer/hidden-paths", hidden_paths),
                                         *firewall_paths):
        if replacement is not None:
            literal = json.dumps(str(replacement), ensure_ascii=False)
            source = source.replace(f'var {name} = "{original}"', f"var {name} = {literal}")
    filename = root / "entrypoint.go"
    filename.write_text(source)
    binary = root / "entrypoint"
    result = subprocess.run(["go", "build", "-trimpath", "-ldflags=-s -w", "-o", str(binary), str(filename)],
                            env=dict(os.environ, CGO_ENABLED="0", GOTOOLCHAIN="local", GOPROXY="off", GOWORK="off"),
                            text=True, capture_output=True, timeout=120)
    if result.returncode != 0:
        raise AssertionError(result.stdout + result.stderr)
    return binary
