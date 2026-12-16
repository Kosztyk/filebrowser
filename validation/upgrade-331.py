#!/usr/bin/env python3
"""Exercise the 3.3.1 or 4.0.1 to 4.x data upgrade using two real Linux binaries.

Set FILEBROWSER_BASELINE_BINARY and FILEBROWSER_TEST_BINARY to their paths.
Use FILEBROWSER_BASELINE_VERSION=4.0.1 for a version 4.0.1 starting archive.
Only a fresh temporary database, test accounts, data root and localhost are used.
"""
import base64
import hashlib
import io
import json
import os
from pathlib import Path
import random
import secrets
import shutil
import signal
import socket
import subprocess
import tempfile
import time
import urllib.error
import urllib.request
import zipfile
from contextlib import contextmanager


def digest(data):
    return hashlib.sha256(data).hexdigest()


def exercise(tmp):
    config, db, root = tmp / "config.json", tmp / "accounts.db", tmp / "data"
    config.write_text("{}")
    root.mkdir()
    (root / "folder").mkdir()
    fixture = b"nested archive fixture\n"
    (root / "folder" / "sample.txt").write_bytes(fixture)
    flags = ["--config", config, "--database", db]
    # Avoid loading any local File Browser configuration, secrets or proxy.
    env = {"HOME": str(tmp), "TMPDIR": str(tmp), "PATH": os.defpath}
    opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))

    def native(binary, *args):
        p = subprocess.run([binary, *flags, *args], cwd=tmp, env=env,
                           capture_output=True, timeout=30)
        if p.returncode:
            raise RuntimeError(p.stderr.decode(errors="replace")[-2000:])
        return p.stdout.decode().strip()

    def binary_for(variable, name, prefix):
        binary = tmp / name
        shutil.copyfile(Path(os.environ[variable]).resolve(), binary)
        binary.chmod(0o700)
        version = native(binary, "version")
        print(version, "SHA-256", digest(binary.read_bytes()), flush=True)
        assert version.startswith("File Browser v" + prefix), version
        return binary

    baseline = os.environ.get("FILEBROWSER_BASELINE_VERSION","3.3.1")
    assert baseline in ("3.3.1","4.0.1")
    old = binary_for("FILEBROWSER_BASELINE_BINARY", "old", baseline+"/")
    new = binary_for("FILEBROWSER_TEST_BINARY", "new", "4.")
    native(old, "config", "init", "--root", root, "--disableExec=true")
    owner, observer = [
        {"username": name, "password": secrets.token_hex(18)}
        for name in ("migration-owner", "migration-observer")
    ]
    for user in (owner, observer):
        native(old, "users", "add", user["username"], user["password"],
               "--perm.admin=false", "--perm.execute=false")

    base, token = "", ""

    @contextmanager
    def running(binary):
        nonlocal base, token
        with socket.socket() as sock:
            sock.bind(("127.0.0.1", 0))
            port = sock.getsockname()[1]
        base, token = f"http://127.0.0.1:{port}", ""
        log = tmp / (binary.name + ".log")
        args = [binary, *flags, "--address", "127.0.0.1", "--port", str(port)]
        with log.open("ab") as out:
            server = subprocess.Popen(args, cwd=tmp, env=env, stdout=out, stderr=out)
            try:
                for _ in range(150):
                    if server.poll() is not None:
                        raise RuntimeError(log.read_text()[-2000:])
                    try:
                        with opener.open(base + "/health", timeout=1) as resp:
                            if resp.status == 200:
                                break
                    except OSError:
                        pass
                    time.sleep(.1)
                else:
                    raise RuntimeError("Server startup timed out")
                yield
            finally:
                if server.poll() is None:
                    server.send_signal(signal.SIGINT)
                    try:
                        server.wait(timeout=10)
                    except subprocess.TimeoutExpired:
                        server.kill()
                        server.wait()
                        raise

    def call(method, path, body=None, headers=None, expected=(200,)):
        assert path.startswith("/api/")
        hdr = {"X-Auth": token, **(headers or {})}
        if isinstance(body, dict):
            hdr["Content-Type"] = "application/json"
            body = json.dumps(body).encode()
        query = urllib.request.Request(base + path, method=method, data=body, headers=hdr)
        try:
            response = opener.open(query, timeout=30)
        except urllib.error.HTTPError as error:
            response = error
        with response:
            data = response.read()
            assert response.status in expected, (method, path, response.status, data[:256])
            return data, response.headers

    def login(user):
        nonlocal token
        token = ""
        token = call("POST", "/api/login", user)[0].decode()
        assert token

    def get(path):
        return json.loads(call("GET", path)[0])

    def wait(path, field, target):
        for _ in range(200):
            state = get(path)
            if state[field] == target:
                return state
            if state[field] in {"failed", "cancelled", "needs_review", "expired"}:
                break
            time.sleep(.1)
        raise AssertionError((path, state))

    first, second = b"original contents", b"edited text"
    payload = random.Random(331).randbytes((12 << 20) + 99)
    # A non-block-aligned prefix also exercises the SHA-256 partial block.
    offset = (5 << 20) + 17
    tus = {"Tus-Resumable": "1.0.0"}

    def patch(lo, hi):
        hdr = {**tus, "Upload-Offset": str(lo), "Content-Type": "application/offset+octet-stream"}
        _, head = call("PATCH", location, payload[lo:hi], hdr, (204,))
        assert int(head["Upload-Offset"]) == hi

    with running(old):
        login(observer)
        login(owner)
        call("POST", "/api/resources/notes.txt", b"", expected=(200, 201))
        for value in (first, second):
            call("PUT", "/api/resources/notes.txt", value)
        previous = next(v for v in get("/api/history/notes.txt") if v["size"] == len(first))
        work = {"items": ["/folder"], "name": "folder.zip"}
        job = json.loads(call("POST", "/api/downloads", work, expected=(202,))[0])["id"]
        wait("/api/jobs/" + job, "state", "succeeded")
        download = "/api/downloads/" + job
        archive, head = call("GET", download)
        etag = head["ETag"]
        assert etag == '"' + digest(archive) + '"'
        with zipfile.ZipFile(io.BytesIO(archive)) as pack:
            assert pack.testzip() is None
            assert pack.read(next(n for n in pack.namelist() if n.endswith("sample.txt"))) == fixture
        checksum = base64.b64encode(digest(payload).encode()).decode()
        meta = {**tus, "Upload-Length": str(len(payload)), "Upload-Metadata": "sha256 " + checksum}
        location = call("POST", "/api/tus/partial.bin", b"", meta, (201,))[1]["Location"]
        location = location.removeprefix(base)
        assert location.startswith("/api/uploads/")
        patch(0, offset)
        call("POST", location + "/pause", {})
        paused = get(location)
        assert paused["status"] == "paused" and paused["offset"] == offset
        assert not (root / "partial.bin").exists()
        if baseline == "3.3.1":
            assert not paused.get("prefixSha256")
        else:
            assert paused.get("prefixSha256") == digest(payload[:offset])
        print("PASS", baseline, "created two users, files, version history, prepared ZIP and paused upload")

    with running(new):
        login(observer)
        call("GET", download, expected=(403, 404))
        call("GET", location, expected=(403, 404))
        login(owner)
        assert call("GET", "/api/raw/folder/sample.txt")[0] == fixture
        assert call("GET", "/api/raw/notes.txt")[0] == second
        assert any(v["id"] == previous["id"] for v in get("/api/history/notes.txt"))
        history = "/api/history/notes.txt?id=" + previous["id"]
        assert call("GET", history)[0] == first
        print("PASS both users, owner-only transfer access, current files and previous contents")
        assert get("/api/jobs/" + job)["state"] == "succeeded"
        assert any(a["job"]["id"] == job and a["available"] for a in get("/api/downloads"))
        assert call("GET", download)[0] == archive
        tail, head = call("GET", download, headers={"Range": "bytes=17-", "If-Range": etag},
                          expected=(206,))
        assert tail == archive[17:] and head["ETag"] == etag
        print("PASS pre-upgrade ZIP, original job ID, byte range and ETag")
        recovered = get(location)
        assert recovered["status"] == "paused" and recovered["offset"] == offset
        assert not (root / "partial.bin").exists()
        assert recovered.get("prefixSha256") == digest(payload[:offset]), "Missing or incorrect recovered prefix"
        assert any(item == recovered for item in get("/api/uploads"))
        print("PASS paused SHA-256 verified before resume for", offset, "bytes")
        call("POST", location + "/resume", {})
        assert int(call("HEAD", location, headers=tus)[1]["Upload-Offset"]) == offset
        patch(offset, len(payload))
        ready = wait(location, "status", "ready")
        assert ready["sha256"] == digest(payload) and ready["offset"] == len(payload)
        assert (root / "partial.bin").read_bytes() == payload
        assert call("GET", "/api/raw/partial.bin")[0] == payload
        print("PASS resumed", len(payload), "bytes and verified disk/HTTP SHA-256", digest(payload))
        call("POST", history, {})
        assert call("GET", "/api/raw/notes.txt")[0] == first
        print("PASS pre-upgrade version restored")


if __name__ == "__main__":
    if not __debug__:
        raise SystemExit("Run Python without -O so validation assertions are enabled")
    with tempfile.TemporaryDirectory(prefix="filebrowser-upgrade-331-") as directory:
        exercise(Path(directory))
