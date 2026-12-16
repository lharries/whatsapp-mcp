#!/usr/bin/env python3
"""Check local WhatsApp MCP setup without reading or printing message data."""

import argparse
import json
import os
import re
import shutil
import socket
import subprocess
import sys
import urllib.error
import urllib.request
from pathlib import Path


ROOT = Path(__file__).resolve().parent.parent
MIN_PYTHON = (3, 11)


class Report:
    def __init__(self):
        self.failures = 0
        self.warnings = 0

    def add(self, status, label, detail):
        print(f"{status:<5} {label}: {detail}")
        self.failures += status == "FAIL"
        self.warnings += status == "WARN"


def run_version(command, pattern):
    try:
        result = subprocess.run(command, capture_output=True, text=True, timeout=5, check=False)
    except (OSError, subprocess.TimeoutExpired):
        return None, "not available"
    output = (result.stdout + " " + result.stderr).strip()
    match = re.search(pattern, output)
    return (match.group(1), output) if result.returncode == 0 and match else (None, output or "version unavailable")


def version_tuple(value):
    return tuple(int(part) for part in value.split("."))


def check_project(report):
    required = (
        ROOT / "whatsapp-bridge" / "go.mod",
        ROOT / "whatsapp-mcp-server" / "main.py",
        ROOT / "whatsapp-mcp-server" / "whatsapp.py",
    )
    missing = [str(path.relative_to(ROOT)) for path in required if not path.is_file()]
    if missing:
        report.add("FAIL", "Project files", "missing " + ", ".join(missing))
    else:
        report.add("PASS", "Project files", "bridge and MCP server files are present")

    store = ROOT / "whatsapp-bridge" / "store"
    writable = store if store.exists() else store.parent
    if writable.exists() and os.access(writable, os.W_OK):
        state = "exists and is writable" if store.exists() else "will be created on first bridge start"
        report.add("PASS", "Bridge data path", f"{store} ({state})")
    else:
        report.add("FAIL", "Bridge data path", f"{writable} is not writable")


def check_runtime(report):
    py = f"{sys.version_info.major}.{sys.version_info.minor}.{sys.version_info.micro}"
    if sys.version_info[:2] >= MIN_PYTHON:
        report.add("PASS", "Python", py)
    else:
        report.add("FAIL", "Python", f"{py}; install Python 3.11 or newer")

    uv = shutil.which("uv")
    report.add("PASS" if uv else "WARN", "uv", uv or "not found; install it to follow the documented MCP launch command")

    go_mod = ROOT / "whatsapp-bridge" / "go.mod"
    go_required = "1.0"
    if go_mod.is_file():
        match = re.search(r"(?m)^go\s+(\d+\.\d+(?:\.\d+)?)\s*$", go_mod.read_text(encoding="utf-8"))
        if match:
            go_required = match.group(1)
    go_version, _ = run_version(["go", "version"], r"\bgo(\d+\.\d+(?:\.\d+)?)\b")
    if go_version is None:
        report.add("FAIL", "Go", "not found; install Go " + go_required + " or newer")
        cgo = None
    elif version_tuple(go_version) < version_tuple(go_required):
        report.add("FAIL", "Go", f"{go_version}; this checkout requires Go {go_required} or newer")
        cgo, _ = run_version(["go", "env", "CGO_ENABLED"], r"\b([01])\b")
    else:
        report.add("PASS", "Go", go_version)
        cgo, _ = run_version(["go", "env", "CGO_ENABLED"], r"\b([01])\b")

    c_compiler = next((shutil.which(name) for name in ("gcc", "cc", "clang") if shutil.which(name)), None)
    if c_compiler is None and os.name == "nt":
        roots = []
        if os.environ.get("MSYS2_ROOT"):
            roots.append(Path(os.environ["MSYS2_ROOT"]))
        roots.extend((Path("C:/msys64"), Path(os.environ.get("LOCALAPPDATA", "")) / "Programs" / "msys64"))
        c_compiler = next((str(root / "ucrt64" / "bin" / "gcc.exe") for root in roots
                           if (root / "ucrt64" / "bin" / "gcc.exe").is_file()), None)
    if not c_compiler:
        report.add("FAIL", "CGO compiler", "not found; install a C compiler (Windows: MSYS2 UCRT64 GCC)")
    elif go_version is None:
        report.add("INFO", "CGO compiler", f"{Path(c_compiler).name} found; install Go to check CGO readiness")
    elif cgo == "1":
        report.add("PASS", "CGO compiler", f"{Path(c_compiler).name}; CGO_ENABLED=1")
    else:
        report.add("FAIL", "CGO compiler", f"{c_compiler} is present, but Go reports CGO_ENABLED={cgo or 'unknown'}; add its folder to PATH and set CGO_ENABLED=1")


def config_paths():
    home = Path.home()
    if sys.platform == "win32":
        appdata = Path(os.environ.get("APPDATA", home / "AppData" / "Roaming"))
        return [appdata / "Claude" / "claude_desktop_config.json", home / ".cursor" / "mcp.json"]
    if sys.platform == "darwin":
        return [home / "Library" / "Application Support" / "Claude" / "claude_desktop_config.json", home / ".cursor" / "mcp.json"]
    return [home / ".config" / "Claude" / "claude_desktop_config.json", home / ".cursor" / "mcp.json"]


def check_client_configs(report, explicit_path=None):
    paths = [Path(explicit_path).expanduser()] if explicit_path else config_paths()
    found = 0
    for path in paths:
        if not path.is_file():
            continue
        found += 1
        try:
            data = json.loads(path.read_text(encoding="utf-8"))
        except (OSError, UnicodeDecodeError, json.JSONDecodeError):
            report.add("FAIL", "MCP client config", f"{path} is unreadable or is not valid JSON")
            continue
        servers = data.get("mcpServers", {}) if isinstance(data, dict) else {}
        if not isinstance(servers, dict):
            report.add("FAIL", "MCP client config", f"{path} has an invalid mcpServers field")
            continue
        entry = servers.get("whatsapp")
        if entry is None:
            report.add("INFO", "MCP client config", f"{path} has no whatsapp server entry")
            continue
        if not isinstance(entry, dict):
            report.add("FAIL", "MCP client config", f"{path} has an invalid whatsapp server entry")
            continue
        command = entry.get("command")
        args = entry.get("args", [])
        if not isinstance(command, str) or not command or not isinstance(args, list):
            report.add("FAIL", "MCP client config", f"{path} has an invalid command or args field")
            continue
        command_exists = Path(command).expanduser().is_file() if Path(command).is_absolute() else bool(shutil.which(command))
        if not command_exists:
            report.add("FAIL", "MCP client command", f"configured executable is unavailable in {path}")
            continue
        directory = None
        for index, arg in enumerate(args[:-1]):
            if arg == "--directory" and isinstance(args[index + 1], str):
                directory = Path(args[index + 1]).expanduser()
                break
        if directory is not None and not (directory / "main.py").is_file():
            report.add("FAIL", "MCP server path", f"configured server directory in {path} does not contain main.py")
        elif directory is not None:
            report.add("PASS", "MCP client config", f"{path} points to an available executable and server directory")
        else:
            report.add("PASS", "MCP client config", f"{path} has a whatsapp entry and its executable is available")
    if explicit_path and found == 0:
        report.add("FAIL", "MCP client config", f"{paths[0]} does not exist")
    elif not explicit_path and found == 0:
        report.add("INFO", "MCP client config", "no standard Claude Desktop or Cursor config file was found")


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def check_bridge(report, port):
    address = ("127.0.0.1", port)
    try:
        with socket.create_connection(address, timeout=1):
            pass
    except OSError:
        report.add("WARN", "WhatsApp bridge", f"nothing is listening on 127.0.0.1:{port}; start the bridge after setup")
        return

    opener = urllib.request.build_opener(NoRedirect)
    request = urllib.request.Request(f"http://127.0.0.1:{port}/api/health", method="GET")
    try:
        with opener.open(request, timeout=2) as response:
            if response.status != 200:
                report.add("WARN", "WhatsApp bridge", f"port {port} responded with HTTP {response.status}, but health check failed")
                return
            status = json.loads(response.read().decode("utf-8"))
    except urllib.error.HTTPError as error:
        report.add("WARN", "WhatsApp bridge", f"port {port} is occupied, but the health route returned HTTP {error.code}")
        return
    except (OSError, json.JSONDecodeError, UnicodeDecodeError):
        report.add("WARN", "WhatsApp bridge", f"port {port} is occupied, but did not return a valid local health response")
        return

    if not isinstance(status, dict):
        report.add("WARN", "WhatsApp bridge", f"port {port} returned an unexpected health response")
        return

    report.add("PASS", "WhatsApp bridge", f"reachable on 127.0.0.1:{port}")
    if status.get("authenticated") and status.get("connected"):
        report.add("PASS", "WhatsApp session", "authenticated and connected")
    elif not status.get("authenticated"):
        report.add("WARN", "WhatsApp session", "not paired; complete the QR login in the bridge terminal")
    else:
        report.add("WARN", "WhatsApp session", "paired but disconnected; check the bridge terminal and network")


def main():
    parser = argparse.ArgumentParser(description="Check local WhatsApp MCP prerequisites and bridge readiness without exposing message data.")
    parser.add_argument("--port", type=int, default=8080, help="local bridge API port (default: 8080)")
    parser.add_argument("--config", help="optional MCP client JSON config path to validate")
    args = parser.parse_args()
    if not 1 <= args.port <= 65535:
        parser.error("--port must be between 1 and 65535")

    report = Report()
    print("WhatsApp MCP setup check")
    check_project(report)
    check_runtime(report)
    check_client_configs(report, args.config)
    check_bridge(report, args.port)
    print(f"\nSummary: {report.failures} failure(s), {report.warnings} warning(s).")
    return 1 if report.failures else 0


if __name__ == "__main__":
    raise SystemExit(main())
