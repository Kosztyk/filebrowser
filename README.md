<p align="center">
  <img src="branding/banner.png" alt="File Browser" width="510">
</p>

# File Browser 4.0.3

[![Release](https://img.shields.io/badge/release-V4.0.3-0969da)](https://github.com/Kosztyk/filebrowser/releases/tag/V4.0.3)
[![Continuous Integration](https://github.com/Kosztyk/filebrowser/actions/workflows/ci.yaml/badge.svg?branch=master)](https://github.com/Kosztyk/filebrowser/actions/workflows/ci.yaml)
[![License](https://img.shields.io/badge/license-Apache%202.0-188038)](LICENSE)

Manage a folder on your server from a browser. Browse, preview, edit and share files, collect uploads from guests, or automate large transfers from the command line. This is the **Kosztyk fork** of [File Browser](https://github.com/filebrowser/filebrowser). It has its own releases and upgrade instructions.

[Download 4.0.3](https://github.com/Kosztyk/filebrowser/releases/tag/V4.0.3) · [Install or upgrade](docs/installation.md) · [Workspace guide](docs/workspace.md) · [Documentation](docs/README.md)

## Fixed in 4.0.3

Reopening a folder after browsing several others could show “Something really went wrong.” File Browser now rebuilds a missing directory index automatically. Existing installations can keep their database, upload journal and mounts. See the [release notes](docs/releases/4.0.3.md) for upgrade and verification steps.

## What's new since 3.3.1

Open **Workspace** in the sidebar. The folder-first list, grid, gallery and context menus are still available under **Back to files**.

| Task | What you can do in 4.0.3 |
| --- | --- |
| Resume a large transfer | Reselect the original file to verify the bytes already on the server. Compare conflicting text, keep both copies or replace with history. Prepare a ZIP once and resume downloading it. |
| Recover a file | Restore a deleted folder from the recycle bin or an overwritten file from version history. See how retained copies, uploads and archives count toward a quota. |
| Find files | Build a metadata index for your scope, filter by folder, name, type and size, then pin frequent results to Favorites. |
| Request uploads | Give guests an expiring upload-only link to a folder. Limit extensions, file count and bytes. Review submissions, rotate a link or revoke it. Erugo invitations remain a separate option. |
| Automate work | Issue a scoped, expiring API token and use the [Python client](docs/transfers.md) for resumable transfers, SHA-256 checks, batch retries and job status. |
| Review security | Inspect scan results for the current file version, rescan quarantined files and test saved integrations. Set an explicit policy for oversized uploads. |
| Choose storage | Keep local disk or use an [S3-compatible backend](docs/object-storage.md) with a dedicated prefix and local metadata. Switching backends leaves existing files on disk. |

ConvertX conversions, Collabora Online editing over WOPI, ClamAV scanning and Erugo sharing are optional. See the [integration guide](docs/integrations.md) for requirements and connection tests.

## Start a fresh instance with Docker Compose

For an **existing installation**, [check your volumes and make a backup first](docs/installation.md#upgrade-an-existing-installation). The 4.0.3 defaults differ from the 3.3.1 Compose example.

For a new local instance, use Docker with BuildKit and Compose v2. The commands below build this fork from the release tag and bind to the local machine.

```bash
git clone --branch V4.0.3 --depth 1 https://github.com/Kosztyk/filebrowser.git
cd filebrowser
echo 'FILEBROWSER_PORT=127.0.0.1:8000' > .env
docker compose up -d --build --wait filebrowser
docker compose logs filebrowser 2>&1 | grep 'randomly generated password'
```

Open [http://127.0.0.1:8000](http://127.0.0.1:8000). On an empty database, sign in as `admin` using the password from the log and change it immediately. Treat the log as private. Existing databases retain their accounts.

The [Compose file](docker-compose.yaml) uses [Dockerfile.source](Dockerfile.source). Without a port override it publishes port **8000 on all interfaces**. Keep the loopback binding for a local reverse proxy. File Browser runs independently of the optional Redis service.

## Choose a release file

Download your asset and `SHA256SUMS` from [V4.0.3](https://github.com/Kosztyk/filebrowser/releases/tag/V4.0.3). GitHub’s automatic source archives omit compiled programs.

| Release file | Use it for |
| --- | --- |
| `filebrowser-4.0.3-full.zip` | [Source and offline Compose](docs/installation.md), built web assets, Linux binaries, native tools and documentation in one folder |
| `filebrowser-jail-4.0.3.zip` | [In-place systemd jail upgrade and rollback](native-install/jail/README.md) from `v3.3.1/directory-fix` |
| `linux-amd64-filebrowser.tar.gz` or `linux-arm64-filebrowser.tar.gz` | [Native Linux installation](NATIVE_INSTALL.md) with the web interface embedded |

## Build from source

Use Go 1.27.5, Node.js 26.13.0, pnpm 12.16.1 and Task 3.54.0 in a clean checkout. The release marker is `VERSION.txt` so case-insensitive filesystems can also store `version/version.go`.

```bash
task build
./filebrowser version
go test -race -count=1 ./...
```

See [build and packaging](docs/build.md) for the full check list, release layout and checksum verification.

## Security

Run with the minimum filesystem permissions needed. Keep the command runner disabled, limit access to service APIs and use TLS and authentication for remote access. Protect the database, transfer journal and configuration separately from the served files. Follow the [security policy](SECURITY.md) and review [upstream advisories](https://github.com/filebrowser/filebrowser/security/advisories).

[Release notes](docs/releases/4.0.3.md) · [Fork changelog](CHANGELOG_CUSTOM.md) · [Contributing](CONTRIBUTING.md) · [Apache License 2.0](LICENSE)
