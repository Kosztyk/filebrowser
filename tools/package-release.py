#!/usr/bin/env python3
"""Build Linux release assets from a clean Git checkout after the frontend build."""
import hashlib
import io
import json
import os
from pathlib import Path
import platform
import shutil
import ssl
import subprocess
import tarfile
import tempfile
import zipfile

BUILD = "security-review"
PKG = "github.com/filebrowser/filebrowser/v2/version"
MACHINES = {"amd64": 62, "arm64": 183}


def require(ok, message):
    if not ok:
        raise SystemExit(message)


def sha(path):
    with path.open("rb") as stream:
        return hashlib.file_digest(stream, "sha256").hexdigest()


def manifest(root):
    sums = root / "SHA256SUMS"
    files = sorted(p for p in root.rglob("*") if p.is_file() and p != sums)
    sums.write_text("".join(f"{sha(p)}  {p.relative_to(root)}\n" for p in files))
    return files + [sums]


def bundle(root, target):
    with zipfile.ZipFile(target, "w", zipfile.ZIP_DEFLATED) as z:
        for path in manifest(root):
            z.write(path, path.relative_to(root.parent))
    with zipfile.ZipFile(target) as z:
        require(z.testzip() is None, f"Corrupt archive: {target}")


def runtime_files(runtime):
    # The system-wide CA bundle may include private, locally installed roots.
    enabled = set(Path("/etc/ca-certificates.conf").read_text().splitlines())
    roots = Path("/usr/share/ca-certificates/mozilla")
    certs = [ssl.PEM_cert_to_DER_cert(p.read_text()) for p in sorted(roots.glob("*.crt"))
             if not p.is_symlink() and f"mozilla/{p.name}" in enabled]
    require(certs, "No enabled Mozilla certificates found")
    ca = runtime / "etc/ssl/certs/ca-certificates.crt"
    ca.parent.mkdir(parents=True, exist_ok=True)
    ca.write_text("".join(ssl.DER_cert_to_PEM_cert(der) for der in certs))
    licenses = runtime / "licenses"
    shutil.copyfile("/usr/share/doc/ca-certificates/copyright", licenses / "ca-certificates.txt")
    shutil.copyfile("/usr/share/common-licenses/MPL-2.0", licenses / "MPL-2.0.txt")
    goroot = Path(subprocess.check_output(["go", "env", "GOROOT"], text=True).strip())
    shutil.copyfile(goroot / "lib/time/zoneinfo.zip", runtime / "zoneinfo.zip")
    with tarfile.open(runtime / "writable.tar", "w") as archive:
        for name in ("config", "database", "srv", "tmp"):
            entry = tarfile.TarInfo(name + "/")
            entry.type, entry.uid, entry.gid = tarfile.DIRTYPE, 1000, 1000
            entry.mode = 0o1777 if name == "tmp" else 0o755
            archive.addfile(entry)


def build(root, arch, path, package, flags):
    path.parent.mkdir(parents=True, exist_ok=True)
    env = dict(os.environ, GOOS="linux", GOARCH=arch, CGO_ENABLED="0", GOAMD64="v1", GOARM64="v8.0")
    subprocess.run(["go", "build", "-trimpath", "-buildvcs=false", "-mod=readonly",
                    "-ldflags=-s -w " + flags, "-o", str(path), package], check=True, cwd=root, env=env)
    with path.open("rb") as stream:
        header = stream.read(20)
    require(header[:6] == b"\x7fELF\x02\x01" and int.from_bytes(header[18:20], "little") == MACHINES[arch],
            f"Unexpected ELF architecture for {path.name} ({arch})")
    path.chmod(0o755)


def package(work):
    commit = subprocess.check_output(["git", "rev-parse", "HEAD"], text=True).strip()
    tree = subprocess.check_output(["git", "ls-tree", "-rz", "--full-tree", commit])
    source_sha = hashlib.sha256(tree).hexdigest()
    version = Path("VERSION.txt").read_text().strip()
    require(version == "4.0.3", "Expected VERSION.txt to contain 4.0.3")
    full, jail, assets = work / f"filebrowser-{version}-full", work / "fb-jail", work / "release-assets"
    jail.mkdir()
    assets.mkdir()
    raw = subprocess.check_output(["git", "archive", "--format=tar", commit])
    with tarfile.open(fileobj=io.BytesIO(raw)) as archive:
        require(all(m.isfile() or m.isdir() for m in archive), "Unexpected link in source tree")
        archive.extractall(full, filter="data")
    dist = Path("frontend/dist")
    require((dist / "index.html").is_file() and any((dist / "assets").glob("*.js")),
            "Build the production frontend first")
    require(not any(p.is_symlink() for p in dist.rglob("*")), "Unexpected frontend symlink")
    shutil.copytree(dist, full / dist, dirs_exist_ok=True)
    runtime_files(full / "runtime")
    native = full / "native-install"
    flags = f"-X {PKG}.Version={version} -X {PKG}.CommitSHA={BUILD} -X {PKG}.SourceSHA={source_sha}"
    binaries = {}
    for arch in MACHINES:
        key = f"linux-{arch}/filebrowser"
        binary = native / key
        build(full, arch, binary, ".", flags)
        build(full, arch, full / f"runtime/init/linux-{arch}/fb-init", "./runtime/init/fb-init.go", "-buildid=")
        binaries[key] = sha(binary)
        (jail / key).parent.mkdir()
        shutil.copy2(binary, jail / key)
        with tarfile.open(assets / f"linux-{arch}-filebrowser.tar.gz", "w:gz") as archive:
            archive.add(binary, "filebrowser")
            archive.add(full / "LICENSE", "LICENSE")
    host = {"x86_64": "amd64", "aarch64": "arm64"}[platform.machine()]
    actual = subprocess.check_output([native / f"linux-{host}/filebrowser", "version"], text=True)
    require(actual.strip() == f"File Browser v{version}/{BUILD}", "Unexpected native version")
    metadata = dict(version=version, build_id=BUILD, git_commit=commit,
                    source_tree_sha256=source_sha, binaries=binaries)
    for folder in (jail, native):
        meta = folder / "binaries.json"
        meta.write_text(json.dumps(metadata, indent=2) + "\n")
        for key, digest in json.loads(meta.read_text())["binaries"].items():
            require(sha(folder / key) == digest, f"Checksum mismatch: {key}")
    for name in ("filebrowser.py", "README.md"):
        shutil.copy2(native / "jail" / name, jail / name)
    shutil.copy2(full / "LICENSE", jail / "LICENSE")
    bundle(full, assets / f"{full.name}.zip")
    bundle(jail, assets / f"filebrowser-jail-{version}.zip")
    manifest(assets)
    assets.rename("release-assets")


if __name__ == "__main__":
    os.environ.update(GOTOOLCHAIN="local", GOWORK="off", GOFLAGS="")
    require(subprocess.check_output(["go", "env", "GOVERSION"], text=True).strip() == "go1.27.5",
            "Use Go 1.27.5")
    # Vite may remove the tracked .gitkeep while replacing the build output.
    status = ["git", "status", "--porcelain", "--untracked-files=no", "--", ".", ":(exclude)frontend/dist/**"]
    require(not subprocess.check_output(status), "Commit tracked changes before building release assets")
    require(not Path("release-assets").exists(), "Move the existing release-assets directory first")
    with tempfile.TemporaryDirectory(dir=".") as scratch:
        package(Path(scratch).resolve())
