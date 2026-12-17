#!/usr/bin/env python3
"""In-place upgrade and rollback for a native Linux File Browser 3.3.1 jail."""
import argparse
import fcntl
import hashlib
import http.client
import json
import os
from pathlib import Path
import platform
import re
import shutil
import stat
import subprocess
import sys
import tempfile
import time
from urllib.parse import quote

SYSROOT = Path("/")
HERE = Path(__file__).resolve().parent
UNIT = "filebrowser.service"
BIN = "usr/local/bin/filebrowser"
DB = "root/filebrowser.db"
JOURNAL = DB + ".uploads.db"
ART = JOURNAL + ".artifacts"
CONFIG = "etc/filebrowser.json"
SERVICE = "etc/systemd/system/" + UNIT
SETTINGS = (CONFIG, "etc/filebrowser.env", SERVICE, SERVICE+".d")
STATE = (DB, JOURNAL, ART, BIN)
BASE = "var/backups/filebrowser-jail"
OLD = "File Browser v3.3.1/directory-fix"
RELEASE = "4.0.3"
NEW = f"File Browser v{RELEASE}/security-review"
HEALTH_PATH = "/health"
WAIT = 45

def need(ok, msg):
    if not ok:
        raise RuntimeError(msg)

def say(*fields):
    print(*fields, flush=True)

def sha(path):
    digest = hashlib.sha256()
    with path.open("rb") as f:
        for buf in iter(lambda: f.read(1024*1024), b""):
            digest.update(buf)
    return digest.hexdigest()

def version(binary):
    return subprocess.check_output([str(binary),"version"], stderr=subprocess.PIPE,
                                   text=True, timeout=15).strip()

def target():
    arch = {"x86_64": "amd64", "amd64": "amd64",
            "aarch64": "arm64", "arm64": "arm64"}.get(platform.machine().lower())
    need(arch, "This kit supports Linux x86_64 and aarch64.")
    # The full release shares the native installer assets. The jail ZIP
    # puts the assets next to this script. Rollback uses only its cold copy.
    package = HERE.parent if HERE.name == "jail" and HERE.parent.name == "native-install" else HERE
    manifest = package / "binaries.json"
    need(manifest.is_file() and not manifest.is_symlink(),
         "Missing release manifest. Extract the jail or full release ZIP.")
    metadata = json.loads(manifest.read_text())
    need(isinstance(metadata, dict) and metadata.get("version") == RELEASE,
         "Expected a 4.0.3 release manifest.")
    key = f"linux-{arch}/filebrowser"
    binaries = metadata.get("binaries")
    need(isinstance(binaries, dict) and isinstance(binaries.get(key), str)
         and re.fullmatch(r"[a-f0-9]{64}", binaries[key]),
         "Missing or invalid checksum for " + key)
    exe = package / key
    need(exe.resolve() == exe and exe.is_file() and sha(exe) == binaries[key],
         "The bundled 4.0.3 executable failed verification.")
    if not os.access(exe, os.X_OK):
        exe.chmod(0o755)
    need(version(exe)==NEW, "Unexpected bundled version.")
    return exe

def ctl(*args, check=True):
    result = subprocess.run(["systemctl", *args], text=True, capture_output=True)
    if check and result.returncode:
        raise RuntimeError("systemctl " + args[0] + " failed. Check the service log privately.")
    return result

def state():
    res = ctl("is-active", UNIT, check=False)
    return res.stdout.strip()

def stop():
    ctl("stop", UNIT)
    need(state() in ("inactive","failed"), "The service did not stop.")

def health():
    client = http.client.HTTPConnection("127.0.0.1", 8080, timeout=2)
    try:
        client.request("GET", HEALTH_PATH)
        resp = client.getresponse()
        return resp.status == 200 and json.loads(resp.read(8192)).get("status") == "OK"
    except (OSError, ValueError, AttributeError, http.client.HTTPException):
        return False
    finally:
        client.close()

def check_host():
    global HEALTH_PATH
    need(os.geteuid()==0 and platform.system()=="Linux" and Path("/run/systemd/system").is_dir(),
         "Run as root inside the current Linux jail with systemd.")
    for tool in ("systemctl","cp"):
        need(shutil.which(tool), "Missing program "+tool)
    path = ctl("show", "-p", "FragmentPath", "--value", UNIT).stdout.strip()
    need(path=="/"+SERVICE, "The active systemd unit is not /"+SERVICE)
    cfg = {k.lower():v for k,v in json.loads((SYSROOT / CONFIG).read_text()).items()}
    need(cfg.get("database","/"+DB)=="/"+DB and cfg.get("root","/mnt/data")=="/mnt/data",
         "Review the configured root or database. Expected /mnt/data and /"+DB)
    base = str(cfg.get("baseurl") or "").strip("/")
    HEALTH_PATH = "/" + (quote(base, safe="/%") + "/" if base else "") + "health"

def process_ok(warn=False):
    pid = ctl("show","-p","MainPID","--value",UNIT).stdout.strip()
    if not pid.isdigit() or int(pid)<=1:
        return False
    proc = Path("/proc")/pid
    try:
        if not (proc/"exe").samefile(SYSROOT/BIN):
            return False
        args = (proc/"cmdline").read_bytes().split(b"\0")
        if warn and any(a==b"--password" or a.startswith(b"--password=") for a in args):
            say("Notice: the unit passes a password on the command line. Keep logs private.")
        args = [os.fsdecode(a) for a in args]
        for i,arg in enumerate(args):
            opt,sep,val=arg.partition("=")
            if opt in ("--config","-c") and (val if sep else args[i+1]) != str(SYSROOT / CONFIG):
                return False
        for fd in (proc/"fd").iterdir():
            try:
                if fd.samefile(SYSROOT/DB):
                    return True
            except FileNotFoundError:
                pass
    except (OSError, IndexError):
        return False
    return False

def start_and_test(expected):
    try:
        ctl("start",UNIT)
    except RuntimeError:
        # A previous failing version may have triggered systemd rate limiting.
        ctl("reset-failed",UNIT,check=False)
        ctl("start",UNIT)
    end = time.monotonic() + WAIT
    hits = 0
    while time.monotonic() < end:
        if state()=="active" and process_ok() and health():
            hits += 1
            if hits==3:
                need(version(SYSROOT/BIN)==expected, "Unexpected version after restart.")
                say(expected, "| active | HTTP health OK")
                return
        else:
            hits = 0
        time.sleep(1)
    raise RuntimeError("The live process, database or HTTP health check failed.")

def valid_paths(root, names, required):
    for name in names:
        p = root/name
        need(p.resolve()==p and not p.is_symlink(), "Refusing symbolic path "+str(p))
        if not p.exists():
            need(name not in required, "Required file missing "+str(p))
            continue
        if name in (ART, SERVICE+".d"):
            need(p.is_dir() and not p.is_mount(), "Expected an ordinary directory "+str(p))
        else:
            need(p.is_file() and not p.is_mount(), "Expected an ordinary file "+str(p))
        if name in (DB,BIN):
            need(p.stat().st_size>0, "Empty file "+str(p))

def layout():
    need(not any(os.path.lexists(SYSROOT/(DB+s)) for s in (".objects.db",".objects.db.tails")),
         "This kit is for filesystem storage only. Object storage state is present.")
    valid_paths(SYSROOT, STATE+SETTINGS, (BIN,DB,CONFIG,SERVICE))
    need(not (SYSROOT/ART).exists() or (SYSROOT/JOURNAL).exists(), "Orphaned upload artifacts.")
    parent = SYSROOT/BASE
    need(parent.resolve()==parent,"Refusing a linked backup location.")
    if parent.exists():
        st = parent.stat()
        need(parent.is_dir() and st.st_uid==os.geteuid() and st.st_mode & 0o077==0,
             "The backup folder must be private and owned by the operator.")

def scan(root, names, compute=True):
    records = {}
    def add(p):
        s = p.lstat()
        key = str(p.relative_to(root))
        common=[s.st_uid, s.st_gid, s.st_mode]
        if stat.S_ISDIR(s.st_mode):
            need(not p.is_mount(), "Unexpected nested mount "+str(p))
            records[key]=common
            for child in p.iterdir():
                add(child)
        elif stat.S_ISREG(s.st_mode):
            records[key]=common+[s.st_size,sha(p) if compute else None]
        else:
            raise RuntimeError("Unexpected special file or link "+str(p))
    for name in names:
        p=root/name
        if os.path.lexists(p):
            add(p)
    return records

def size(records):
    return sum((v[3] if len(v)>3 else 0)+4096 for v in records.values())

def room(required):
    directory=SYSROOT/BASE
    while not directory.exists():
        directory=directory.parent
    free=shutil.disk_usage(directory).free
    say("Backup disk free %.1f MiB, estimated reserve %.1f MiB" %
        (free/1048576,required/1048576))
    need(free>=required, "Insufficient space on backup filesystem.")

def syncdir(path):
    fd=os.open(str(path),os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)

def save_text(path, data):
    with tempfile.NamedTemporaryFile(mode="w",dir=path.parent,delete=False) as f:
        f.write(data)
        f.flush()
        os.fsync(f.fileno())
    os.replace(f.name,path)
    syncdir(path.parent)

def clone(source,destination):
    subprocess.run(["cp","-a","--reflink=auto","--",str(source),str(destination)],check=True)

def snapshot(label):
    need(state() in ("inactive","failed"), "A cold backup requires a stopped service.")
    layout()
    root = SYSROOT/BASE
    root.mkdir(mode=0o700,parents=True,exist_ok=True)
    records = scan(SYSROOT, STATE+SETTINGS)
    room(size(records)+64*1024*1024)
    point = Path(tempfile.mkdtemp(prefix=label+"-"+time.strftime("%Y%m%d-%H%M%S")+"-",dir=root))
    for name in STATE+SETTINGS:
        if name in records:
            dest=point/name
            dest.parent.mkdir(parents=True,exist_ok=True)
            clone(SYSROOT/name,dest)
    need(scan(point, STATE+SETTINGS)==records,"The cold copy failed verification.")
    need(state() in ("inactive","failed"), "A process restarted during backup.")
    for name in records:
        p=point/name
        if p.is_file():
            with p.open("rb") as f:
                os.fsync(f.fileno())
    save_text(point/"manifest.json",json.dumps(records,sort_keys=True,indent=2)+"\n")
    syncdir(root)
    say("Verified private backup",point)
    return point

def remember(point):
    save_text(SYSROOT/BASE/"LAST", point.name+" "+sha(point/"manifest.json")+"\n")

def recovery_point():
    base=SYSROOT/BASE
    marker=base/"LAST"
    need(marker.is_file() and not marker.is_symlink(),"No 3.3.1 restore point recorded.")
    name,digest=marker.read_text().strip().split()
    need(re.fullmatch(rf"before-{re.escape(RELEASE)}-[A-Za-z0-9_-]+",name), "Invalid backup name.")
    point=base/name
    need(point.resolve()==point and point.is_dir(),"Missing backup directory.")
    mf=point/"manifest.json"
    need(mf.is_file() and not mf.is_symlink() and sha(mf)==digest,"Invalid backup manifest.")
    valid_paths(point, STATE+SETTINGS, (DB,BIN,CONFIG,SERVICE))
    need(scan(point,STATE+SETTINGS)==json.loads(mf.read_text()),"Restore point failed verification.")
    return point

def install(source):
    live=SYSROOT/BIN
    with tempfile.TemporaryDirectory(dir=live.parent,prefix=".fb-new-") as tmp:
        staged=Path(tmp)/"filebrowser"
        shutil.copyfile(source,staged)
        staged.chmod(0o755)
        with staged.open("rb") as f:
            os.fsync(f.fileno())
        need(sha(staged)==sha(source) and version(staged)==NEW,"Staged binary verification failed.")
        staged.replace(live)
        syncdir(live.parent)

def restore_state(point):
    need(state() in ("inactive","failed"),"Stop File Browser before recovering.")
    valid_paths(SYSROOT,STATE,())
    expected=scan(point,STATE)
    need(DB in expected and BIN in expected,"Incomplete recovery point.")
    # Stage and verify the full replacement before changing the first live file.
    from contextlib import ExitStack
    with ExitStack() as stack:
        staged={}
        for name in STATE:
            path=SYSROOT/name
            tmp=Path(stack.enter_context(tempfile.TemporaryDirectory(dir=path.parent,prefix=".fb-recover-")))
            staged[name]=tmp
            if name in expected:
                dst=tmp/name
                dst.parent.mkdir(parents=True,exist_ok=True)
                clone(point/name,dst)
                need(scan(tmp,(name,))==scan(point,(name,)), "Staged restore mismatch.")
        changed=[]
        try:
            for name in STATE:
                path=SYSROOT/name
                tmp=staged[name]
                if path.exists():
                    path.replace(tmp/"previous")
                changed.append(name)
                if name in expected:
                    (tmp/name).replace(path)
                syncdir(path.parent)
            need(scan(SYSROOT,STATE)==expected, "Restored state verification failed.")
        except BaseException:
            for name in reversed(changed):
                path=SYSROOT/name
                tmp=staged[name]
                if path.exists():
                    path.replace(tmp/"failed")
                if (tmp/"previous").exists():
                    (tmp/"previous").replace(path)
            raise
    say("Restored executable, database and matching transfer state.")

def check():
    check_host()
    layout()
    exe=target()
    current=version(SYSROOT/BIN)
    say("Current",current)
    need(current==OLD, "Expected "+OLD+". This kit only upgrades that release.")
    need(state()=="active" and process_ok(warn=True),
         "Expected the active File Browser process using /usr/local/bin/filebrowser and /root/filebrowser.db.")
    need(health(), "Health check failed before upgrade. Verify local HTTP on 127.0.0.1:8080 and the configured base URL.")
    reserve=size(scan(SYSROOT,STATE+SETTINGS,compute=False))
    room(3*reserve+128*1024*1024)
    need(shutil.disk_usage((SYSROOT/BIN).parent).free >= exe.stat().st_size+16777216, "Low space on executable disk.")
    need(shutil.disk_usage((SYSROOT/DB).parent).free >= reserve+16777216, "Low space for database recovery.")
    say("Ready for 4.0.3. The current service and database passed the checks.")
    return exe

def upgrade():
    exe=check()
    replacing=False
    try:
        stop()
        point=snapshot(f"before-{RELEASE}")
        need(version(SYSROOT/BIN)==OLD and sha(SYSROOT/BIN)==sha(point/BIN),"Unexpected backup version.")
        remember(point)
        replacing=True
        install(exe)
        start_and_test(NEW)
    except BaseException:
        if replacing:
            say("Upgrade failed. Attempting to restore the previous release.")
            stop()
            restore_state(recovery_point())
            start_and_test(OLD)
            say("Automatic rollback completed.")
        elif state() in ("inactive","failed"):
            start_and_test(OLD)
        raise
    say("Upgrade complete. Keep this folder and the backup until you have tested your account and files.")

def rollback():
    check_host()
    layout()
    point=recovery_point()
    need(version(SYSROOT/BIN)==NEW, "Manual rollback expects 4.0.3. Check the installed version first.")
    say("Selected",point)
    was_running=state()=="active"
    restoring=False
    try:
        stop()
        safety=snapshot("before-rollback")
        restoring=True
        restore_state(point)
        start_and_test(OLD)
    except BaseException:
        if restoring:
            say("Rollback failed. Attempting to reinstate the saved 4.0.3 state.")
            stop()
            restore_state(safety)
        if was_running and state() in ("inactive","failed"):
            start_and_test(NEW)
        raise
    say("Manual rollback complete. The discarded 4.0.3 state is retained at",safety)

def main():
    os.umask(0o077)
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("action",choices=("check","upgrade","status","rollback"))
    args=parser.parse_args()
    need(os.geteuid()==0 and Path("/run/systemd/system").is_dir(), "Use the root shell inside the current systemd jail.")
    with open("/run/filebrowser-jail-upgrade.lock","a") as lock:
        fcntl.flock(lock,fcntl.LOCK_EX | fcntl.LOCK_NB)
        if args.action=="status":
            check_host()
            say(version(SYSROOT/BIN),"|",state())
            ok = state()=="active" and process_ok() and health()
            say("Local HTTP health and live database", "OK" if ok else "FAILED")
            if (SYSROOT/BASE/"LAST").is_file():
                say("Verified 3.3.1 restore point",recovery_point())
            need(ok, "Review the service log privately.")
        else:
            {"check":check, "upgrade":upgrade, "rollback":rollback}[args.action]()

if __name__=="__main__":
    try:
        main()
    except (Exception, KeyboardInterrupt) as error:
        sys.exit("STOP: "+(str(error) or type(error).__name__)+". Check the version and service state before continuing.")
