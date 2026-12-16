#!/usr/bin/env python3
"""Exercise the packaged binary against loopback S3 with no external credentials.
The fixture implements the required object operations, not signature validation.
Uses a disposable DB, temporary empty roots and a synthetic payload.
"""
import base64
import collections
import hashlib
import io
import itertools
import json
import os
from pathlib import Path
import random
import secrets
import signal
import socket
import subprocess
import tarfile
import tempfile
import threading
import time
import urllib.parse as parse
import urllib.request as request
from urllib.error import HTTPError
import xml.etree.ElementTree as ET
from email.utils import formatdate
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

binary = Path(os.environ.get("FILEBROWSER_TEST_BINARY", "./fb")).resolve()
MB = 1 << 20
objects = {}
uploads = {}
counter = itertools.count(1)
stats = collections.Counter()
complete = []
lock = threading.Lock()
bucket = "test-bucket"


def tag(data):
    return '"' + hashlib.md5(data).hexdigest() + '"'


def read_chunks(stream):
    chunks = []
    while True:
        size = int(stream.readline().split(b";", 1)[0].strip(), 16)
        if size == 0:
            while stream.readline().strip():
                pass
            return b"".join(chunks)
        chunks.append(stream.read(size))
        assert stream.read(2) == b"\r\n"


def span(header, body):
    if not header:
        return 0, len(body) - 1
    low, high = header.removeprefix("bytes=").split("-")
    return int(low), min(len(body) - 1, int(high) if high else len(body) - 1)


class S3(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass

    def send(self, code, body=b"", **headers):
        if isinstance(body, str):
            body = body.encode()
            headers["Content-Type"] = "application/xml"
        self.send_response(code)
        self.send_header("x-amz-request-id", "fixture")
        self.send_header("Content-Length", str(len(body)))
        for key, value in headers.items():
            self.send_header(key, str(value))
        self.end_headers()
        if self.command != "HEAD" and body:
            try:
                self.wfile.write(body)
            except (BrokenPipeError, ConnectionResetError):
                pass

    def error(self, code, kind):
        stats[kind] += 1
        self.send(code, f"<Error><Code>{kind}</Code><Message>{kind}</Message><RequestId>fixture</RequestId></Error>")

    def serve(self):
        if self.headers.get("Transfer-Encoding") == "chunked":
            data = read_chunks(self.rfile)
        else:
            data = self.rfile.read(int(self.headers.get("Content-Length", "0")))
        if "aws-chunked" in self.headers.get("Content-Encoding", ""):
            data = read_chunks(io.BytesIO(data))
        with lock:
            response = self.process(data)
        if response:
            # Large transfers must not block other requests while holding the object lock.
            self.send(*response[:2], **response[2])

    def process(self, data):
        if not self.headers.get("Authorization", "").startswith("AWS4-HMAC-SHA256 "):
            return self.error(403, "AccessDenied")
        url = parse.urlsplit(self.path)
        path = parse.unquote(url.path)
        q = dict(parse.parse_qsl(url.query, keep_blank_values=True))
        method = self.command
        stats[method] += 1
        if path.rstrip("/") == "/" + bucket and method == "HEAD":
            return self.send(200)
        assert path.startswith("/" + bucket + "/")
        key = path.removeprefix("/" + bucket + "/")
        uid = q.get("uploadId")
        when = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
        if method == "POST" and "uploads" in q:
            uid = str(next(counter))
            uploads[uid] = key, {}
            stats["initiate"] += 1
            return self.send(200, f"<InitiateMultipartUploadResult><Bucket>{bucket}</Bucket><Key>{key}</Key><UploadId>{uid}</UploadId></InitiateMultipartUploadResult>")
        if uid:
            if uid not in uploads or uploads[uid][0] != key:
                return self.error(404, "NoSuchUpload")
            _, parts = uploads[uid]
            if method == "PUT":
                part = int(q["partNumber"])
                source = self.headers.get("X-Amz-Copy-Source")
                if source:
                    original = objects[parse.unquote(source).lstrip("/").removeprefix(bucket + "/")]
                    lo, hi = span(self.headers.get("X-Amz-Copy-Source-Range"), original)
                    data = original[lo:hi+1]
                    stats["copies"] += 1
                parts[part] = data
                stats["part"] += 1
                xml = f"<CopyPartResult><ETag>{tag(data)}</ETag><LastModified>{when}</LastModified></CopyPartResult>" if source else b""
                return self.send(200, xml, ETag=tag(data))
            if method == "GET":
                stats["list"] += 1
                xml = f"<ListPartsResult><Bucket>{bucket}</Bucket><Key>{key}</Key><UploadId>{uid}</UploadId><IsTruncated>false</IsTruncated>"
                for n, body in sorted(parts.items()):
                    xml += f"<Part><PartNumber>{n}</PartNumber><ETag>{tag(body)}</ETag><Size>{len(body)}</Size><LastModified>{when}</LastModified></Part>"
                return self.send(200, xml + "</ListPartsResult>")
            if method == "DELETE":
                del uploads[uid]
                stats["abort"] += 1
                return self.send(204)
            if method == "POST":
                nodes = ET.fromstring(data).findall("{*}Part")
                seq = []
                for i, node in enumerate(nodes):
                    part = int(node.findtext("{*}PartNumber"))
                    buf = parts.get(part)
                    if buf is None or tag(buf).strip('"') != node.findtext("{*}ETag").strip('"') or (i + 1 < len(nodes) and len(buf) < 5*MB):
                        return self.error(400, "InvalidPart")
                    seq.append(buf)
                assert seq
                body = objects[key] = b"".join(seq)
                complete.append([len(v) for v in seq])
                del uploads[uid]
                stats["complete"] += 1
                return self.send(200, f'<CompleteMultipartUploadResult><Bucket>{bucket}</Bucket><Key>{key}</Key><ETag>{tag(body)}</ETag></CompleteMultipartUploadResult>', ETag=tag(body))
        if method == "PUT":
            if self.headers.get("If-None-Match") == "*" and key in objects:
                return self.error(412, "PreconditionFailed")
            match = self.headers.get("If-Match")
            if match and (key not in objects or match.strip('"') != tag(objects[key]).strip('"')):
                return self.error(412, "PreconditionFailed")
            objects[key] = data
            return self.send(200, ETag=tag(data))
        if method == "DELETE":
            objects.pop(key, None)
            return self.send(204)
        assert method in ("HEAD", "GET")
        if key not in objects:
            return self.error(404, "NoSuchKey")
        body = objects[key]
        headers = {"Last-Modified": formatdate(usegmt=True), "Content-Type": "application/octet-stream", "ETag": tag(body)}
        if self.headers.get("Range"):
            lo, hi = span(self.headers.get("Range"), body)
            if lo > hi:
                return self.error(416, "InvalidRange")
            headers["Content-Range"] = f"bytes {lo}-{hi}/{len(body)}"
            stats["range"] += 1
            return 206, body[lo:hi+1], headers
        return 200, body, headers

    do_GET = do_HEAD = do_POST = do_PUT = do_DELETE = serve


def run_test(temp, endpoint):
    env = dict(os.environ, FILEBROWSER_S3_TEST_ACCESS_KEY_ID="test-access", FILEBROWSER_S3_TEST_SECRET_ACCESS_KEY="test-secret")
    account = {"username": "native-test", "password": secrets.token_hex(18)}
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    base = f"http://127.0.0.1:{port}"
    db = temp / "app.db"
    out = (temp / "log").open("w")
    proc, token = None, ""
    opener = request.build_opener(request.ProxyHandler({}))

    def native(*args):
        p = subprocess.run([binary, "--database", db, *args], env=env, cwd=temp, capture_output=True, timeout=60)
        if p.returncode:
            raise RuntimeError((p.stderr + p.stdout).decode()[-3000:])
        return p.stdout

    def configure(prefix):
        root = temp / prefix
        root.mkdir()
        native("config", "init", "--root", root, "--disableExec=true")
        native("users", "add", account["username"], account["password"], "--perm.admin=true", "--perm.execute=false")
        native("object-storage", "configure", "--enabled", "--endpoint", endpoint, "--bucket", bucket,
               "--prefix", prefix, "--allow-http", "--access-key-env", "FILEBROWSER_S3_TEST_ACCESS_KEY_ID", "--secret-key-env", "FILEBROWSER_S3_TEST_SECRET_ACCESS_KEY")

    def start():
        nonlocal proc
        proc = subprocess.Popen([binary, "--database", db, "--address", "127.0.0.1", "--port", str(port)],
                                cwd=temp, env=env, stdout=out, stderr=subprocess.STDOUT)
        for _ in range(150):
            try:
                with opener.open(base + "/health", timeout=1) as resp:
                    if resp.status == 200:
                        return
            except OSError:
                if proc.poll() is not None:
                    break
                time.sleep(.05)
        raise RuntimeError("Server startup failed")

    def stop():
        nonlocal proc
        if proc and proc.poll() is None:
            proc.send_signal(signal.SIGINT)
            try:
                proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()
                raise
        proc = None

    def call(method, path, body=None, headers=None, expected=200):
        assert path.startswith("/")
        hdr = {"X-Auth": token, **(headers or {})}
        if isinstance(body, dict):
            hdr["Content-Type"] = "application/json"
            body = json.dumps(body).encode()
        query = request.Request(base + path, method=method, data=body, headers=hdr)
        try:
            response = opener.open(query, timeout=45)
        except HTTPError as err:
            response = err
        with response:
            buf = response.read()
            assert response.status == expected, (method, path, response.status, buf[:500])
            return buf, response.headers

    def get(path):
        return json.loads(call("GET", path)[0])

    try:
        print("Testing", native("version").decode().strip(), "SHA-256", hashlib.sha256(binary.read_bytes()).hexdigest())
        configure("native-test")
        start()
        token = call("POST", "/api/login", account)[0].decode()
        probe = json.loads(call("POST", "/api/object-storage/test", {"config": get("/api/object-storage")["policy"]})[0])
        print("Provider probe", probe)
        assert probe["status"] == "ok" and probe["capabilities"]["multipartStatus"]
        assert stats["abort"] and stats["list"] and not uploads
        payload = random.Random(211).randbytes(35*MB + 123)
        checksum = hashlib.sha256(payload).hexdigest()
        tus = {"Tus-Resumable": "1.0.0", "Upload-Length": str(len(payload)),
               "Upload-Metadata": "filename " + base64.b64encode(b"large.bin").decode()}
        location = call("POST", "/api/tus/large.bin", b"", tus, 201)[1]["Location"].removeprefix(base)
        def patch(lo, hi):
            headers = {"Tus-Resumable": "1.0.0", "Upload-Offset": str(lo), "Content-Type": "application/offset+octet-stream"}
            call("PATCH", location, payload[lo:hi], headers, 204)
        patch(0, 9*MB)
        patch(9*MB, 18*MB)
        assert any(p.get(1) == payload[:16*MB] for _, p in uploads.values())
        stop()
        start()
        info = get(location)
        assert info["offset"] == 18*MB, info
        print("PASS restart recovered", info["offset"], "bytes including 16 MiB remote and 2 MiB tail")
        patch(18*MB, 27*MB)
        patch(27*MB, len(payload))
        for _ in range(160):
            info = get(location)
            if info["status"] in ("failed", "ready"):
                break
            time.sleep(.05)
        assert info["status"] == "ready", info
        assert [16*MB, 16*MB, 3*MB+123] in complete, complete
        for edge in (16*MB, 32*MB):
            lo, hi = edge - 24, edge + 27
            piece = call("GET", "/api/raw/large.bin", headers={"Range": f"bytes={lo}-{hi}"}, expected=206)[0]
            assert piece == payload[lo:hi+1]
        assert hashlib.sha256(call("GET", "/api/raw/large.bin")[0]).hexdigest() == checksum
        print("PASS multipart parts", complete, "range reads across both boundaries and full SHA-256", checksum)
        call("PUT", "/api/resources/large.bin", b"replacement")
        versions = get("/api/history/large.bin")
        assert versions[0]["size"] == len(payload)
        hist = "/api/history/large.bin?id=" + parse.quote(versions[0]["id"])
        assert call("GET", hist)[0] == payload
        call("DELETE", "/api/resources/large.bin", expected=204)
        trash = get("/api/trash")["items"]
        assert len(trash) == 1
        call("POST", "/api/trash/" + trash[0]["id"], {})
        stop()
        start()
        assert call("GET", "/api/raw/large.bin")[0] == b"replacement"
        print("PASS replacement, historical bytes, recycle, restore and second server restart")
        call("POST", hist, {})
        assert call("GET", "/api/raw/large.bin")[0] == payload
        print("PASS version restoration produced identical original bytes")
        stop()
        archive = temp / "portable.tar"
        native("object-storage", "export", "--output", archive)
        with tarfile.open(archive, "r") as pack:
            assert any(m.size == len(payload) and hashlib.sha256(pack.extractfile(m).read()).hexdigest() == checksum for m in pack.getmembers())
        print("PASS portable export with verified original SHA-256")
        db = temp / "restored.db"
        configure("restored-test")
        native("object-storage", "import", "--archive", archive)
        start()
        token = call("POST", "/api/login", account)[0].decode()
        assert call("GET", "/api/raw/large.bin")[0] == payload
        print("PASS isolated new-prefix import and identical downloaded contents")
        stop()
        assert not uploads
        print("S3 requests", dict(stats))
    except BaseException:
        print((temp / "log").read_text()[-3000:])
        raise
    finally:
        stop()
        out.close()


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="s3-native-") as directory, ThreadingHTTPServer(("127.0.0.1", 0), S3) as provider:
        threading.Thread(target=provider.serve_forever, daemon=True).start()
        try:
            run_test(Path(directory), "http://127.0.0.1:" + str(provider.server_port))
        finally:
            provider.shutdown()
