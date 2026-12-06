"""Run an HTTP preview against the service and CLI from a release archive."""

import json
import os
import secrets
import shutil
import socket
import subprocess
import sys
import tempfile
import time
import urllib.error
import urllib.request
from pathlib import Path


def test_archive(archive, key):
    with tempfile.TemporaryDirectory(prefix="douyin-cli-smoke-") as tmp:
        work = Path(tmp).resolve()
        bundle = work / "bundle"
        shutil.unpack_archive(archive, bundle)
        service = bundle / ("douyinLive.exe" if os.name == "nt" else "douyinLive")
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]

        env = dict(
            os.environ,
            APP_API_KEY=key,
            APP_CLI_AUTO_UPDATE="false",
            APP_CLI_ACCOUNTS_DIR=str(work / "accounts"),
        )
        item_id = "9007199254740993"
        query = {"command": "video text", "data": {"item_id": item_id}, "dry_run": True}
        headers = {"Content-Type": "application/json"}
        if key:
            headers["Authorization"] = f"Bearer {key}"
        request = urllib.request.Request(
            f"http://127.0.0.1:{port}/api/v1/cli/run",
            data=json.dumps(query).encode(),
            headers=headers,
        )
        http = urllib.request.build_opener(urllib.request.ProxyHandler({}))
        command = [service, "--config", bundle / "config.example.yaml", "--port", str(port)]
        with subprocess.Popen(command, cwd=work, env=env) as proc:
            try:
                deadline = time.monotonic() + 10
                while True:
                    if proc.poll() is not None:
                        raise RuntimeError(f"packaged service exited with {proc.returncode}")
                    try:
                        with http.open(request, timeout=35) as response:
                            result = json.load(response)
                            if response.status != 200 or result["ok"] is not True:
                                raise AssertionError(result)
                        break
                    except urllib.error.URLError as exc:
                        if not isinstance(exc.reason, ConnectionRefusedError) or time.monotonic() >= deadline:
                            raise
                        time.sleep(0.1)
                preview = result["data"]
                if preview["submitted"] is not False or preview["body"]["item_id"] != item_id:
                    raise AssertionError(preview)
                origin = f"http://127.0.0.1:{port}/api/v1/cli"

                def check(path, payload=None):
                    data = None if payload is None else json.dumps(payload).encode()
                    req = urllib.request.Request(origin + path, data=data, headers=headers)
                    with http.open(req, timeout=35) as res:
                        assert res.headers.get("Cache-Control") == "no-store"
                        return json.load(res)["data"]

                assert check("/accounts")["total"] == 0
                version = check("/run", {"command": "version"})["version"]
                assert version
                capabilities = urllib.request.Request(
                    f"http://127.0.0.1:{port}/api/v1/capabilities", headers=headers
                )
                deadline = time.monotonic() + 65
                while True:
                    with http.open(capabilities, timeout=10) as res:
                        cli = json.load(res)["data"]["cli"]
                    discovery = cli["discovery"]
                    if discovery["status"] != "scanning":
                        break
                    if time.monotonic() >= deadline:
                        raise AssertionError("command discovery did not finish")
                    time.sleep(0.2)
                assert discovery["status"] == "ready", discovery
                assert discovery["version"] == version
                commands = set(cli["commands"])
                leaves = set()

                def subcommands(topic):
                    help_text = check("/run", {"command": "help", "topic": topic})["help"]
                    assert "Usage:" in help_text
                    section = help_text.partition("Available Commands:\n")[2].split("\n\n", 1)[0]
                    return [line.split()[0] for line in section.splitlines() if line.strip()]

                # Compare the installed help tree with discovery and keep execution mappings independent.
                def check_help_tree(topic):
                    children = subcommands(topic)
                    if not children:
                        leaves.add(topic)
                    for child in children:
                        check_help_tree((topic + " " + child).strip())

                check_help_tree("")
                assert sorted(leaves) == discovery["commands"]
                assert sorted(leaves - commands) == discovery["new_commands"]
                assert {"version", "auth login --complete", "self update --check"} <= commands
                page = check("/run", {"command": "video list", "options": {"count": 1}, "dry_run": True})
                assert page["submitted"] is False and page["body"]["Count"] == 1 and page["body"]["MaxTime"] > 0
                text = check("/run", {"command": "video text", "options": {"video_id": item_id}, "dry_run": True})
                assert text["body"]["item_id"] == item_id
                for name in ("video list", "user favorites", "video parse"):
                    payload = {"command": name, "dry_run": True}
                    if name == "video parse":
                        payload["data"] = {"item_id": item_id}
                    assert check("/run", payload)["submitted"] is False
                try:
                    check("/run", {"command": "auth status", "account_id": "unregistered"})
                except urllib.error.HTTPError as exc:
                    assert exc.code == 404 and json.load(exc)["error"]["code"] == "cli_account_not_found"
                else:
                    raise AssertionError("unregistered account was accepted")
            finally:
                proc.terminate()
                try:
                    proc.wait(timeout=8)
                except subprocess.TimeoutExpired:
                    proc.kill()
    mode = "Bearer" if key else "anonymous"
    print(f"{archive.name}: CLI discovery, version and four previews passed ({mode})")


if __name__ == "__main__":
    archive_path, = sys.argv[1:]
    archive = Path(archive_path).resolve(strict=True)
    test_archive(archive, "")
    test_archive(archive, secrets.token_hex(24))
