# Upgrade File Browser 3.3.1 to 4.0.3 inside a Linux jail

Use this helper to upgrade a running **File Browser v3.3.1/directory-fix** service in place. It keeps the original executable for rollback. Run the commands as root **inside the jail**. The host, a Docker application container and a fresh installation are outside this procedure.

## Check the installation

The helper requires Linux AMD64 or ARM64, systemd, Python 3.8+, GNU coreutils and filesystem storage. File Browser must answer plain HTTP on `127.0.0.1:8080`. The health check includes the base URL from the JSON configuration.

| Item | Expected location |
| --- | --- |
| Executable | `/usr/local/bin/filebrowser` |
| Database | `/root/filebrowser.db` |
| Transfer state, if present | `/root/filebrowser.db.uploads.db` and its `.artifacts` directory |
| Configuration | `/etc/filebrowser.json` and optional `/etc/filebrowser.env` |
| Unit | `/etc/systemd/system/filebrowser.service` and optional `.d` directory |
| Served files | `/mnt/data` |

Confirm your datasets and permissions before upgrading. Keep an independent backup of the jail and snapshots of the served files. The helper excludes `/mnt/data` from its backups. Keep the service files, logs and backups private.

Download **one** ZIP and the external `SHA256SUMS` from the 4.0.3 GitHub release. Place them together in a fresh private directory inside the jail. In that directory, choose the matching block.

**Jail ZIP**

```bash
umask 077
sha256sum --check --ignore-missing SHA256SUMS &&
python3 -m zipfile -e filebrowser-jail-4.0.3.zip . &&
cd fb-jail &&
sha256sum -c SHA256SUMS &&
python3 filebrowser.py check
```

**Full ZIP**

```bash
umask 077
sha256sum --check --ignore-missing SHA256SUMS &&
python3 -m zipfile -e filebrowser-4.0.3-full.zip . &&
cd filebrowser-4.0.3-full &&
sha256sum -c SHA256SUMS &&
cd native-install/jail &&
python3 filebrowser.py check
```

Keep the extracted directory structure intact. The helper reads `binaries.json` and the selected Linux executable from `fb-jail/` in the jail ZIP or `native-install/` in the full ZIP. GitHub's automatic source archives lack those release assets.

The check leaves the service running. It verifies the installed version, process, open database, local HTTP response, packaged executable and available space. It also checks the application files for incompatible layouts and object storage state. Resolve failures before proceeding.

## Upgrade and verify

Pause incoming traffic, let active jobs finish and keep the service running. Stay in the directory containing `filebrowser.py` for the remaining commands.

```bash
python3 filebrowser.py upgrade &&
python3 filebrowser.py status
```

The helper stops File Browser, verifies a cold backup, replaces the executable and restarts the service. It requires three consecutive successful checks of the running process, database and HTTP response. If replacement or startup fails, it attempts to restore 3.3.1. The upgrade command returns an error even if automatic rollback succeeds.

Expect `File Browser v4.0.3/security-review` and a healthy service. Test login, permissions, a share and a download at the existing URL. Use a disposable file for any write test. Resume traffic when satisfied.

## Roll back to 3.3.1

Keep traffic paused. Reverting the database discards later changes to accounts, shares, settings and transfer records from the active service. File writes, deletions and external actions persist. Reconcile any changes made since the backup before reverting.

```bash
python3 filebrowser.py rollback &&
python3 filebrowser.py status
```

Rollback verifies the saved 3.3.1 backup before stopping 4.0.3. It also works when 4.0.3 is stopped and its installation is intact. It saves the current state, restores the old program, database and matching transfer state, then starts and checks 3.3.1. If recovery fails after the safety copy, the helper attempts to reinstate 4.0.3. It restarts that version if previously active.

Keep the complete private directory `/var/backups/filebrowser-jail/` and the helper script. Rollback uses the saved executable and backup manifest independently of the release binaries.

- `LAST` identifies the verified `before-4.0.3-*` backup for recovery.
- `before-rollback-*` retains the 4.0.3 state saved before manual recovery.
- Each backup also saves configuration, service files and any local overrides. Rollback leaves the live configuration and service files in place. Avoid unrelated configuration changes during the upgrade.

If interrupted, preserve every copy. Check `python3 filebrowser.py status`, `/usr/local/bin/filebrowser version`, `systemctl is-active filebrowser` and the private service log before taking further action.
