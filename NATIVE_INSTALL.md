# File Browser 4.0.3 on Linux

Download one asset and `SHA256SUMS` from this repository's 4.0.3 GitHub release. The release binaries include the web interface. GitHub's automatic source archives omit compiled executables and `binaries.json`.

| Goal | Release asset |
| --- | --- |
| Install a Linux executable | `linux-amd64-filebrowser.tar.gz` for x86_64 or `linux-arm64-filebrowser.tar.gz` for aarch64 |
| Upgrade an existing 3.3.1/directory-fix systemd jail with rollback | `filebrowser-jail-4.0.3.zip` or `filebrowser-4.0.3-full.zip` |
| Use the packaged native test installer or inspect the source | `filebrowser-4.0.3-full.zip` |

## Fresh installation

Work as an unprivileged user in a new private directory containing only the selected archive and the release checksum file. Check `uname -m`. For ARM64, set `arch=arm64` below.

```bash
arch=amd64
sha256sum --check --ignore-missing SHA256SUMS &&
tar -xzf "linux-${arch}-filebrowser.tar.gz" filebrowser &&
./filebrowser version
```

With the full ZIP, use Python 3.8+ to extract and select the same executable.

```bash
arch=amd64
sha256sum --check --ignore-missing SHA256SUMS &&
python3 -m zipfile -e filebrowser-4.0.3-full.zip . &&
cd filebrowser-4.0.3-full &&
sha256sum -c SHA256SUMS &&
install -m 0755 "native-install/linux-${arch}/filebrowser" ./filebrowser &&
./filebrowser version
```

Confirm `File Browser v4.0.3/security-review`. For a private first run on an empty installation, keep the database outside the served directory.

```bash
umask 077
mkdir demo-files demo-state &&
./filebrowser --address 127.0.0.1 --port 8080 \
  --root "$PWD/demo-files" --database "$PWD/demo-state/filebrowser.db"
```

Open `http://127.0.0.1:8080` locally. Sign in as `admin` with the password printed at first startup and change it promptly. For persistent operation, install the binary in a trusted location and run it as a dedicated service account with access to the intended files and state directories.

## Existing installations

**Native 4.0.2 services** — Use the standalone archive for your architecture. This also applies to an existing 4.0.2 build with the directory fix. Verify the checksum and version as above, then follow the native service procedure below. Keep the existing database and upload journal in place. After restarting, open nine different folders in quick succession and revisit the first one to check the fix.

**Jail running 3.3.1/directory-fix** — Follow the [jail upgrade and rollback guide](native-install/jail/README.md) inside the existing jail. The helper expects the documented filesystem layout and local HTTP on port 8080. Both release ZIPs support the same commands.

**Other native services** — Record the active unit, configuration, executable, data root and database paths. Pause writes, stop the service and keep a cold backup of the previous executable, database, adjacent upload journal, artifacts, configuration and any object storage state. Protect the served data separately. Test the verified binary on an isolated copy before replacing the service executable. Preserve the existing paths, account and arguments. Verify startup, login, permissions and transfers before reopening access. To revert, stop writes and restore the old executable with its matching state.

## Test host helper in the full ZIP

`install-native-test.sh` targets a specific staging layout with `/usr/local/bin/filebrowser`, `/root/filebrowser.db`, `/etc/filebrowser.json`, `/etc/filebrowser.env` and `/etc/systemd/system/filebrowser.service`. From the verified full ZIP root, run `sudo bash install-native-test.sh upgrade` only on a matching test host. It saves copies under `/var/backups/filebrowser-upgrade/`, restarts a previously active service and attempts recovery on immediate startup failure.

For a clean test host, `sudo bash install-native-test.sh restore /path/to/backup.tar.gz` accepts a trusted backup created by `native-install/filebrowser_migrate.py` with its adjacent `.sha256` file. Restore installs 4.0.3 immediately and leaves the service stopped. Review the paths and settings before starting it. A state-only backup omits the served files, upload journal and artifacts. The jail helper manages separate backups and provides its own rollback command.
