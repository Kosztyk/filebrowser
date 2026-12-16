#!/usr/bin/env python3
"""File Browser durable transfer client. Python 3.10+, standard library only."""
import argparse
import base64
import hashlib
import json
import os
import posixpath
import http.client
import sys
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path


class TransferError(Exception):
    pass


class SameOriginRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        if urllib.parse.urlsplit(req.full_url)[:2] != urllib.parse.urlsplit(newurl)[:2]:
            raise TransferError("Refusing to forward credentials to another origin")
        return super().redirect_request(req, fp, code, msg, headers, newurl)


class Client:
    def __init__(self, args):
        self.args = args
        parsed = urllib.parse.urlsplit(args.server)
        if parsed.scheme not in ("https", "http") or not parsed.hostname or parsed.username or parsed.password or parsed.query or parsed.fragment:
            raise TransferError("Use an HTTP(S) server URL, including its base path if configured")
        if parsed.scheme == "http" and parsed.hostname not in ("localhost", "127.0.0.1", "::1") and not args.allow_http:
            raise TransferError("Use HTTPS or explicitly pass --allow-http for a trusted HTTP server")
        self.server = args.server.rstrip("/")
        self.token = os.environ.get("FB_API_TOKEN", "")
        if args.token_file:
            p = Path(args.token_file)
            if p.is_symlink() or (os.name != "nt" and p.stat().st_mode & 0o077):
                raise TransferError("Token file must be a regular private file (chmod 600)")
            self.token = p.read_text().strip()
        if not self.token.startswith("fbk_"):
            raise TransferError("Set FB_API_TOKEN or provide --token-file with a scoped API token")
        self.opener = urllib.request.build_opener(SameOriginRedirect())
        self.path = Path(args.state).expanduser()
        self.state = {"server": self.server, "items": {}}
        if self.path.exists():
            if self.path.is_symlink():
                raise TransferError("Refusing a symlink for the state file")
            self.state = json.loads(self.path.read_text())
            if self.state.get("server") != self.server:
                raise TransferError("This state file belongs to a different server")
        self.state.setdefault("items", {})

    def save(self):
        self.path.parent.mkdir(mode=0o700, parents=True, exist_ok=True)
        fd, name = tempfile.mkstemp(prefix=".fb-state-", dir=self.path.parent)
        try:
            with os.fdopen(fd, "w") as out:
                os.chmod(name, 0o600)
                json.dump(self.state, out, indent=2)
                out.write("\n")
                out.flush()
                os.fsync(out.fileno())
            os.replace(name, self.path)
        finally:
            if os.path.exists(name):
                os.unlink(name)

    def request(self, method, path, data=None, headers=None, retries=True):
        url = self.server + path
        if not path.startswith("/api/"):
            raise TransferError("Unexpected API path")
        request_headers = {"Authorization": "Bearer " + self.token, **(headers or {})}
        for attempt in range(6 if retries else 1):
            try:
                return self.opener.open(urllib.request.Request(url, data=data, method=method, headers=request_headers), timeout=self.args.timeout)
            except urllib.error.HTTPError as exc:
                if exc.code not in (429, 500, 502, 503, 504) or not retries or attempt == 5:
                    detail = exc.read(4096).decode(errors="replace")
                    raise TransferError(f"HTTP {exc.code}: {detail or exc.reason}") from exc
                delay = min(30, max(1, int(exc.headers.get("Retry-After", 2 ** attempt))))
            except (urllib.error.URLError, TimeoutError, ConnectionError) as exc:
                if not retries or attempt == 5:
                    raise TransferError("Connection failed; the checkpoint was kept") from exc
                delay = min(20, 2 ** attempt)
            time.sleep(delay)
        raise TransferError("Request did not complete")

    def json(self, method, path, body=None, headers=None):
        payload = None if body is None else json.dumps(body).encode()
        with self.request(method, path, payload, {"Content-Type": "application/json", **(headers or {})}) as response:
            raw = response.read(4 * 1024 * 1024 + 1)
            if len(raw) > 4 * 1024 * 1024:
                raise TransferError("API response exceeded its client limit")
            return json.loads(raw) if raw else None

    def item(self, kind, *parts):
        key = hashlib.sha256(json.dumps([kind, *parts]).encode()).hexdigest()
        return self.state["items"].setdefault(key, {"kind": kind})

    def upload(self, source, destination, conflict="stop", row=None):
        source = Path(source).expanduser().resolve()
        if not source.is_file():
            raise TransferError(f"Upload source is not a file: {source}")
        destination = remote_path(destination)
        row = row if row is not None else self.item("upload", str(source), destination)
        stat = source.stat()
        stamp = [stat.st_size, stat.st_mtime_ns, stat.st_ctime_ns]
        if row.get("stamp") != stamp or not row.get("sha256"):
            digest = hash_file(source)
            if (row.get("id") or row.get("creating")) and row.get("sha256") != digest:
                raise TransferError("Local file changed; cancel the old session or use a new state file")
            row.update(stamp=stamp, sha256=digest, source=str(source), destination=destination)
            self.save()
        if not row.get("id"):
            if row.get("creating") and row.get("creation"):
                headers, query, metadata = row["creation"]
                if metadata.get("sha256") != row["sha256"] or headers.get("Idempotency-Key") != row.get("operation"):
                    raise TransferError("Saved creation does not match this transfer; check the session or use a new state file")
            else:
                context = self.json("POST", "/api/conflicts/", {"paths": [destination]})[0]
                if context["exists"] and conflict == "skip":
                    row["status"] = "skipped"
                    self.save()
                    return row
                if context["exists"] and conflict == "stop":
                    raise TransferError("Destination exists; choose --conflict replace, keep-both or skip")
                metadata = {"filename": source.name, "modified": str(stat.st_mtime_ns // 1000000), "sha256": row["sha256"]}
                row.setdefault("operation",os.urandom(16).hex())
                headers = {"Idempotency-Key":row["operation"],"Tus-Resumable": "1.0.0", "Upload-Length": str(stat.st_size), "Upload-Metadata": ",".join(k + " " + base64.b64encode(v.encode()).decode() for k, v in metadata.items())}
                if "version" in context:
                    headers["Upload-Expected-Version"] = base64.b64encode(json.dumps(context["version"]).encode()).decode()
                query = urllib.parse.urlencode({"override": str(conflict == "replace").lower(), "conflict": conflict})
                row["creation"] = [headers, query, metadata]
            # Replay only the original keyed POST. Searching by path, size and
            # mtime can select a different transfer, even a completed one.
            row["creating"] = True
            self.save()
            with self.request("POST", "/api/tus" + quote_path(destination) + "?" + query, headers=headers) as response:
                location = urllib.parse.urlsplit(urllib.parse.urljoin(self.server + "/", response.headers.get("Location", "")))
                server = urllib.parse.urlsplit(self.server)
                expected = server.path.rstrip("/") + "/api/uploads/"
                upload_id = location.path.removeprefix(expected)
                if (location[:2] != server[:2] or location.query or location.fragment
                        or not location.path.startswith(expected) or len(upload_id) != 32
                        or any(c not in "0123456789abcdef" for c in upload_id)):
                    raise TransferError("Server returned an unexpected upload location")
                row["id"] = upload_id
                row.pop("creating", None)
                self.save()
        path = "/api/uploads/" + row["id"]
        info = self.json("GET", path)
        if info["status"] == "failed" and info.get("canRetry"):
            info = self.json("POST", path + "/retry")
        if info["status"] in ("failed", "infected", "rejected", "cancelled", "expired"):
            raise TransferError(info.get("message") or f"Upload {info['status']}")
        offset = info["offset"]
        if info["length"] != stat.st_size or not 0 <= offset <= stat.st_size:
            raise TransferError("Saved session size or offset does not match the local file")
        if offset and (not info.get("prefixSha256") or hash_file(source, offset) != info["prefixSha256"]):
            raise TransferError("Local contents do not match the server's durable prefix")
        if info["status"] == "paused":
            resumed = self.json("POST", path + "/resume")
            if resumed["offset"] != offset:
                raise TransferError("Upload advanced while resuming; rerun to verify the new prefix")
        started, start_bytes = time.monotonic(), offset
        with source.open("rb") as content:
            while offset < stat.st_size:
                content.seek(offset)
                block = content.read(min(self.args.chunk_size, stat.st_size - offset))
                if not block:
                    raise TransferError("Local file was truncated during upload")
                try:
                    with self.request("PATCH", path, block, {"Content-Type": "application/offset+octet-stream", "Tus-Resumable": "1.0.0", "Upload-Offset": str(offset)}, retries=False) as response:
                        advanced = int(response.headers.get("Upload-Offset", "-1"))
                except TransferError:
                    # HEAD/GET resolves a lost PATCH response without resending
                    # acknowledged bytes or assuming the failed request was empty.
                    info = self.json("GET", path)
                    if info["status"] in ("failed", "infected", "rejected", "cancelled", "expired"):
                        raise TransferError(info.get("message") or info["status"])
                    if info["offset"] == offset:
                        raise
                    advanced = info["offset"]
                if not offset < advanced <= offset + len(block):
                    raise TransferError("Invalid upload offset or no progress; rerun to verify the server checkpoint")
                offset = advanced
                row.update(offset=offset, status="uploading")
                self.save()
                report(source.name, offset, stat.st_size, started, start_bytes)
        while True:
            info = self.json("GET", path)
            if info["status"] == "ready" and (info["offset"] != stat.st_size or info.get("sha256") != row["sha256"]):
                raise TransferError("Server's published length or SHA-256 does not match this transfer")
            row.update(offset=info["offset"], status=info["status"], result=info.get("scan"), message=info.get("message"))
            self.save()
            if info["status"] == "ready":
                print(f"\nPublished {info['path']} · SHA-256 {info.get('sha256', '')}", file=sys.stderr)
                return row
            if info["status"] not in ("received", "scanning", "committing", "uploading"):
                raise TransferError(info.get("message") or f"Upload {info['status']}")
            print(f"\rProcessing: {info['status']} · scan {info['scan']['status']}       ", end="", file=sys.stderr, flush=True)
            time.sleep(2)

    def download(self, destination, api_path, expected_sha=None):
        target = Path(destination).expanduser().resolve()
        target.parent.mkdir(parents=True, exist_ok=True)
        partial = target.with_name(target.name + ".fb-part")
        if target.exists() and not self.args.overwrite:
            raise TransferError("Local destination exists; use --overwrite to replace it")
        if partial.is_symlink():
            raise TransferError("Refusing a symlink for the partial download")
        row = self.item("download", api_path, str(target))
        with self.request("HEAD", api_path) as head:
            etag, modified, size = head.headers.get("ETag"), head.headers.get("Last-Modified"), int(head.headers.get("Content-Length", -1))
        validator = etag or modified
        offset = partial.stat().st_size if partial.exists() else 0
        if offset and (not validator or row.get("validator") != validator
                       or row.get("size", size) != size or size >= 0 and offset > size):
            # Discard stale bytes before saving the new validator. An interrupt
            # after save() can now never associate old bytes with a new version.
            # This also handles a replacement whose length is exactly zero.
            with partial.open("wb") as out:
                os.fsync(out.fileno())
            offset = 0
        row.update(validator=validator, size=size, destination=str(target), status="downloading")
        self.save()
        if offset != size or size < 0:
            headers = {"Range": "bytes=" + str(offset) + "-", "If-Range": validator} if offset else {}
            with self.request("GET", api_path, headers=headers) as response:
                if response.status != 206:
                    offset = 0
                elif not response.headers.get("Content-Range", "").startswith(f"bytes {offset}-"):
                    raise TransferError("Unexpected Content-Range; partial download was preserved")
                current_validator = response.headers.get("ETag") or response.headers.get("Last-Modified")
                if current_validator != validator:
                    raise TransferError("Remote file changed during download; retry to start from its new version")
                started, start_bytes = time.monotonic(), offset
                with partial.open("r+b" if offset else "wb") as out:
                    out.seek(offset)
                    while True:
                        block = response.read(1024 * 1024)
                        if not block:
                            break
                        out.write(block)
                        offset += len(block)
                        report(target.name, offset, size, started, start_bytes)
                    out.flush()
                    os.fsync(out.fileno())
        if size >= 0 and offset != size:
            raise TransferError("Download was interrupted; rerun this command to resume")
        if not partial.exists():
            partial.touch()
        if expected_sha and hash_file(partial) != expected_sha.lower():
            row.update(status="failed", validator=None)
            self.save()
            raise TransferError("Downloaded SHA-256 does not match; partial file was kept")
        os.replace(partial, target)
        row.update(status="ready", offset=offset)
        self.save()
        print(f"\nDownloaded {target}", file=sys.stderr)
        return row

    def folder(self, source, destination):
        source = remote_path(source)
        row = self.item("folder", source, str(Path(destination).resolve()))
        if not row.get("job"):
            row.setdefault("operation", os.urandom(16).hex())
            self.save()
            job = self.json("POST", "/api/downloads", {"items": [source], "name": Path(destination).name}, {"Idempotency-Key": row["operation"]})
            row["job"] = job["id"]
            self.save()
        while True:
            job = self.json("GET", "/api/jobs/" + row["job"])
            row["status"] = job["state"]
            self.save()
            if job["state"] == "succeeded":
                return self.download(destination, "/api/downloads/" + row["job"], job["result"].get("sha256"))
            if job["state"] not in ("queued", "running"):
                raise TransferError(job.get("message") or "Archive preparation stopped")
            print(f"\rPreparing archive: {job['phase']} · {job['completed']} bytes", end="", file=sys.stderr, flush=True)
            time.sleep(2)


def quote_path(path):
    return urllib.parse.quote(path, safe="/")


def remote_path(path):
    if "\x00" in path or "\\" in path or not path.startswith("/"):
        raise TransferError("Remote paths must be absolute slash-separated file paths")
    return posixpath.normpath(path)


def hash_file(path, length=None):
    digest = hashlib.sha256()
    with Path(path).open("rb") as content:
        remaining = length
        while remaining is None or remaining > 0:
            block = content.read(4 * 1024 * 1024 if remaining is None else min(remaining, 4 * 1024 * 1024))
            if not block:
                if remaining:
                    raise TransferError("Local file was truncated during verification")
                break
            digest.update(block)
            if remaining is not None:
                remaining -= len(block)
    return digest.hexdigest()


def report(name, offset, size, started, start_bytes):
    elapsed = max(0.001, time.monotonic() - started)
    rate = max(0, offset - start_bytes) / elapsed
    eta = max(0, size - offset) / rate if rate and size >= 0 else 0
    print(f"\r{name}: {offset:,}/{size if size >= 0 else '?'} bytes · {rate / 1048576:.1f} MiB/s · {eta:.0f}s remaining     ", end="", file=sys.stderr, flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--server", required=True)
    parser.add_argument("--token-file")
    parser.add_argument("--state", default="~/.local/state/filebrowser-transfer/state.json")
    parser.add_argument("--allow-http", action="store_true")
    parser.add_argument("--timeout", type=int, default=120)
    parser.add_argument("--chunk-size", type=int, default=8 * 1024 * 1024)
    parser.add_argument("--overwrite", action="store_true", help="Allow replacing a local download destination")
    sub = parser.add_subparsers(dest="command", required=True)
    upload = sub.add_parser("upload")
    upload.add_argument("source")
    upload.add_argument("destination")
    upload.add_argument("--conflict", choices=("stop", "replace", "keep-both", "skip"), default="stop")
    download = sub.add_parser("download")
    download.add_argument("source")
    download.add_argument("destination")
    download.add_argument("--sha256")
    folder = sub.add_parser("folder")
    folder.add_argument("source")
    folder.add_argument("destination")
    batch = sub.add_parser("batch")
    batch.add_argument("manifest", help="JSON array of source/destination upload entries")
    batch.add_argument("--retry-failed", action="store_true")
    batch.add_argument("--conflict", choices=("stop", "replace", "keep-both", "skip"), default="stop")
    jobs = sub.add_parser("jobs")
    jobs.add_argument("id", nargs="?")
    jobs.add_argument("--action", choices=("retry", "cancel", "dismiss"))
    args = parser.parse_args()
    if not 1024 <= args.chunk_size <= 32 * 1024 * 1024 or not 1 <= args.timeout <= 86400:
        parser.error("Use a chunk size of 1 KiB–32 MiB and a timeout of 1–86400 seconds")
    client = None
    try:
        client = Client(args)
        if args.command == "upload":
            client.upload(args.source, args.destination, args.conflict)
        elif args.command == "download":
            client.download(args.destination, "/api/raw" + quote_path(remote_path(args.source)), args.sha256)
        elif args.command == "folder":
            client.folder(args.source, args.destination)
        elif args.command == "jobs":
            if args.action and not args.id:
                raise TransferError("Specify the job ID for an action")
            path = "/api/jobs" + ("/" + urllib.parse.quote(args.id, safe="") if args.id else "")
            result = client.json("POST" if args.action else "GET", path + ("?action=" + args.action if args.action else ""))
            print(json.dumps(result, indent=2))
        elif args.command == "batch":
            manifest = json.loads(Path(args.manifest).read_text())
            if not isinstance(manifest, list) or len(manifest) > 100000:
                raise TransferError("Batch manifest must be an array with at most 100000 entries")
            errors = 0
            for entry in manifest:
                row = client.item("upload", str(Path(entry["source"]).expanduser().resolve()), remote_path(entry["destination"]))
                if row.get("status") in ("ready", "skipped") or args.retry_failed and row.get("status") != "failed":
                    continue
                try:
                    client.upload(entry["source"], entry["destination"], args.conflict, row)
                except TransferError as exc:
                    row.update(status="failed", message=str(exc))
                    client.save()
                    errors += 1
                    print(str(exc), file=sys.stderr)
            if errors:
                raise TransferError(f"{errors} batch item(s) failed; use batch --retry-failed to retry only these items")
        return 0
    except KeyboardInterrupt:
        if client:
            client.save()
        print("\nPaused locally. Rerun the same command with the same state file to resume.", file=sys.stderr)
        return 130
    except (TransferError, OSError, ValueError, KeyError, http.client.HTTPException) as exc:
        print("ERROR: " + str(exc), file=sys.stderr)
        return 1


if __name__ == "__main__":
    sys.exit(main())
