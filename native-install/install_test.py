#!/usr/bin/env python3
"""Install the packaged Filebrowser 4.0.3 on the NEW native Linux test machine."""
import argparse
import json
import os
from pathlib import Path
import platform
import shutil
import subprocess
import sys
import tempfile

import filebrowser_migrate as migration

PACKAGE = Path(__file__).resolve().parent


def selected_binary():
    if platform.system() != "Linux":
        raise RuntimeError("Use this installer on the new Linux machine")
    arch = {"x86_64": "amd64", "amd64": "amd64", "aarch64": "arm64", "arm64": "arm64"}.get(platform.machine().lower())
    if not arch:
        raise RuntimeError("Packaged executables support Linux amd64 and arm64; build from source for this CPU")
    name = "linux-" + arch + "/filebrowser"
    binary = PACKAGE / name
    if not (PACKAGE / "binaries.json").is_file() or not binary.is_file():
        raise RuntimeError("Extract filebrowser-4.0.3-full.zip from the GitHub release to use the native installer")
    manifest = json.loads((PACKAGE / "binaries.json").read_text())
    if manifest.get("version") != "4.0.3" or migration.sha256(binary) != manifest["binaries"].get(name):
        raise RuntimeError("The packaged executable checksum is invalid")
    # Python's ZIP extractor does not restore executable mode automatically.
    binary.chmod(0o755)
    version = subprocess.check_output([str(binary), "version"], text=True).strip()
    if "v4.0.3/" not in version:
        raise RuntimeError("The packaged executable has an unexpected version")
    print("Packaged executable: " + version, flush=True)
    return binary


def install_binary(source):
    destination = migration.local("/usr/local/bin/filebrowser")
    with tempfile.NamedTemporaryFile(dir=destination.parent, delete=False) as temporary:
        staged = Path(temporary.name)
        with source.open("rb") as original:
            shutil.copyfileobj(original, temporary)
        temporary.flush()
        os.fsync(temporary.fileno())
    staged.chmod(0o755)
    staged.replace(destination)


def upgrade_existing(binary):
    for name in migration.FIXED:
        if not migration.local(name).is_file():
            raise RuntimeError("Restore your backup first; missing " + name)
    if migration.local(migration.DATABASE).stat().st_size == 0:
        raise RuntimeError("The database is empty; restore it before upgrading")
    directory = migration.local("/var/backups/filebrowser-upgrade")
    directory.mkdir(parents=True, exist_ok=True, mode=0o700)
    rollback = Path(tempfile.mkdtemp(prefix="before-4.0.3-", dir=directory))
    was_active = migration.active()
    state_paths=[migration.UPLOAD_JOURNAL,migration.UPLOAD_JOURNAL+".artifacts",migration.OBJECT_DATABASE,migration.OBJECT_DATABASE+".tails"]
    saved = False
    replacing = False
    try:
        migration.systemctl("stop", migration.SERVICE)
        if migration.active():
            raise RuntimeError("Filebrowser did not stop")
        for name in migration.FIXED:
            output = rollback / name.lstrip("/")
            output.parent.mkdir(parents=True, exist_ok=True)
            shutil.copy2(migration.local(name), output)
        for logical in state_paths:
            source=migration.local(logical)
            if not source.exists(): continue
            if source.is_symlink(): raise RuntimeError("State sidecars must not be symbolic links")
            target=rollback/logical.lstrip("/");target.parent.mkdir(parents=True,exist_ok=True)
            if source.is_dir(): shutil.copytree(source,target)
            elif source.is_file(): shutil.copy2(source,target)
            else: raise RuntimeError("Unexpected state sidecar type")
        saved = True
        replacing = True
        install_binary(binary)
        if was_active:
            migration.systemctl("start", migration.SERVICE)
            if not migration.active():
                raise RuntimeError("The upgraded service did not start")
    except BaseException:
        if saved and replacing:
            migration.systemctl("stop", migration.SERVICE)
            shutil.copy2(rollback / "root/filebrowser.db", migration.local(migration.DATABASE))
            for logical in state_paths:
                target=migration.local(logical);saved_state=rollback/logical.lstrip("/")
                if target.is_symlink(): target.unlink()
                elif target.is_dir(): shutil.rmtree(target)
                elif target.exists(): target.unlink()
                if saved_state.is_dir(): shutil.copytree(saved_state,target)
                elif saved_state.is_file(): shutil.copy2(saved_state,target)
            install_binary(rollback / "usr/local/bin/filebrowser")
        if was_active:
            migration.systemctl("start", migration.SERVICE)
        raise
    print("Upgraded executable installed. Rollback copies: " + str(rollback))
    if not was_active:
        print("The service remains stopped. Start it with systemctl start filebrowser when ready.")


def main():
    os.umask(0o077)
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    restore = commands.add_parser("restore", help="restore an old backup and install 4.0.3 before first start")
    restore.add_argument("backup_archive")
    restore.add_argument("--object-prefix",help="new isolated prefix for a portable S3 TEST restore")
    restore.add_argument("--keep-existing-data", action="store_true",
                         help="state-only backup: leave existing /mnt/data and mounted folders unchanged")
    commands.add_parser("upgrade", help="upgrade a backup already restored on this TEST machine")
    args = parser.parse_args()
    if os.geteuid() != 0:
        raise RuntimeError("Run as root or with sudo on the new TEST machine")
    binary = selected_binary()
    if args.command == "restore":
        migration.restore(args.backup_archive, str(binary), keep_existing_data=args.keep_existing_data,object_prefix=args.object_prefix)
        print("Filebrowser 4.0.3 is installed at /usr/local/bin/filebrowser.")
        print("The restored original executable was replaced before the service was started.")
    else:
        upgrade_existing(binary)


if __name__ == "__main__":
    try:
        main()
    except (RuntimeError, OSError, ValueError, subprocess.CalledProcessError) as error:
        print("ERROR: " + str(error), file=sys.stderr)
        sys.exit(1)
