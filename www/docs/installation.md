# Install or upgrade File Browser 4.0.3

Choose [Docker Compose](#fresh-compose-installation), [native Linux](https://github.com/Kosztyk/filebrowser/blob/V4.0.3/NATIVE_INSTALL.md) or the [systemd jail upgrade](https://github.com/Kosztyk/filebrowser/blob/V4.0.3/native-install/jail/README.md). If a server already has users, shares or files, start with [the upgrade checklist](#upgrade-an-existing-installation).

## Fresh Compose installation

Use Docker with BuildKit and Compose v2 on a Linux host. Run the following in a fresh directory. Set `FILEBROWSER_PORT` before the first start. The default `8000:80` publishes on all interfaces.

```bash
git clone --branch V4.0.3 --depth 1 https://github.com/Kosztyk/filebrowser.git
cd filebrowser
echo 'FILEBROWSER_PORT=127.0.0.1:8000' > .env
docker compose config --quiet
docker compose up -d --wait --build filebrowser
curl -fsS http://127.0.0.1:8000/health
```

The standard build uses `Dockerfile.source` and needs network access to download base images and dependencies. The container runs as UID and GID 1000. Starting only `filebrowser` is sufficient. Running `docker compose up -d` also starts the optional Redis compatibility service. The upload journal is local to the File Browser instance. The legacy `redisCacheUrl` setting has no effect.

### Use the full ZIP offline

Download `filebrowser-4.0.3-full.zip` and `SHA256SUMS` from [V4.0.3](https://github.com/Kosztyk/filebrowser/releases/tag/V4.0.3). Transfer both to a new directory on a Linux AMD64 or ARM64 host with Docker and Compose installed. Keep the ZIP structure intact.

```bash
sha256sum --check --ignore-missing SHA256SUMS &&
unzip -q filebrowser-4.0.3-full.zip &&
cd filebrowser-4.0.3-full &&
sha256sum --check --quiet SHA256SUMS &&
echo 'FILEBROWSER_PORT=127.0.0.1:8000' > .env &&
sh start-offline.sh
```

The script selects `Dockerfile.offline` and the bundled executables. It starts only File Browser and requires no registry pull. Use the same script to recreate the offline image. Plain `docker compose up` selects the source build by default.

### First login

```bash
docker compose ps
docker compose logs filebrowser 2>&1 | grep 'randomly generated password'
```

Open [http://127.0.0.1:8000](http://127.0.0.1:8000) on the host. A fresh database creates `admin` and prints a random password once. Change it in the account settings and protect the logs. If a previously configured server asks you to initialize a new account, stop it and check the database mount before making changes.

Use a TLS reverse proxy for remote access. Allow the request methods and headers used by resumable uploads and range downloads. Test a representative large file through the actual proxy before opening access.

## Upgrade an existing installation

When upgrading from 4.0.2, keep the same data paths, database and upload journal. The directory fix requires no schema migration or cache cleanup.

### 1. Identify your current storage

For a native service, follow [the Linux guide](https://github.com/Kosztyk/filebrowser/blob/V4.0.3/NATIVE_INSTALL.md). For Compose, record your image, version, project name, port binding, environment files and current mounts. Substitute your container name if it differs.

```bash
docker inspect filebrowser --format '{{.Config.Image}}'
docker inspect filebrowser --format '{{range .Mounts}}{{println .Destination .Type .Name .Source}}{{end}}'
docker port filebrowser
```

The new project name defaults to `filebrowser`. Older deployments may use project-prefixed names such as `myproject_filebrowser-database` and a host port of 8080. Docker creates an empty named volume if a specified name does not exist.

| Container path | What to preserve | 4.0.3 default volume | Override in `.env` |
| --- | --- | --- | --- |
| `/srv` | Served files, history and related hidden directories | `filebrowser_filebrowser` | `FILEBROWSER_DATA_VOLUME` |
| `/database` | Main database, upload journal, artifacts and any storage metadata | `filebrowser_database` | `FILEBROWSER_DB_VOLUME` |
| `/config` | Server settings, including `settings.json` | `filebrowser_config` | `FILEBROWSER_CONFIG_VOLUME` |

For named volumes, set each override to the actual volume name and confirm it with `docker volume inspect NAME`. For bind mounts, reproduce the original mount sources, destinations and read-only flags in Compose. Preserve nested mounts and check permissions as the service user. Avoid recursively changing ownership on shared storage.

### 2. Make a consistent backup

1. Keep the old image, Compose files and private environment files. Build the new image in a clean checkout before downtime with `docker compose build filebrowser`.
2. Pause access, finish transfers, background jobs and office edits, then run `docker compose stop filebrowser` from the old project.
3. Snapshot or back up **all three mounts** and any additional data mounts together. Verify the backup can be restored. Keep `filebrowser.db`, `filebrowser.db.uploads.db` and `filebrowser.db.uploads.db.artifacts/` together. For S3, follow the [object storage backup procedure](object-storage.md#backup-and-isolated-restore) before changing any backend settings.
4. Test on independent copies if possible. Each data tree, journal and bucket prefix must have a single writer.

### 3. Start and verify

Check the resolved mounts and port in the new project with `docker compose config` in a private terminal. If a stopped container from a different project still owns the name `filebrowser`, keep it under a temporary name or change the new container name before starting. Never use `down -v` during an upgrade.

```bash
docker compose up -d --no-build --pull never --wait filebrowser
docker compose exec -T filebrowser /bin/filebrowser version
docker compose ps
```

Use the existing account. Check scopes and permissions, open a known share, upload and download a disposable file and test each enabled integration. Check retention limits and the large-file scan policy in the [Workspace guide](workspace.md#administrator-reference) before resuming traffic.

### Rollback

Pause traffic and stop the new server. Preserve the 4.0.3 state separately for investigation. Restore the original image, configuration and matching cold backup, including the previous database, journal, artifacts and data. Restore any original container name and port settings. Start the prior project and verify login, shares and a sample download. Reconcile any user writes since the backup before restoring data. Reverting an application database alone cannot reverse filesystem writes or requests already sent to external services.
