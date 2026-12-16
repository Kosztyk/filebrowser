# File Browser 4.0.2

This release of the Kosztyk fork adds a recycle bin, upload-only links and scoped API tokens to the folder-first interface from 3.3.1. Open **Workspace** in the sidebar to get started.

## Changes since V3.3.1

- **Transfers and jobs** — Resume uploads after verifying the existing bytes. Compare conflicting text, keep both files or replace with history. Prepare ZIP downloads and retry failed transfers separately.
- **Recovery and storage** — Restore deleted folders and previous file versions. Review quota usage across retained copies, partial uploads and prepared archives. The default history policy now keeps up to ten prior versions for 30 days.
- **Search and favorites** — Build an index of names and metadata, filter by folder, type or size and pin frequently used results.
- **File requests** — Collect files directly into a folder with expiring, upload-only links. Set file count, extension and size limits. Erugo reverse-share invitations remain available.
- **Automation** — Scope and revoke expiring API tokens. Use the Python transfer client to resume uploads and downloads, verify checksums, retry a batch or check jobs.
- **Security and integrations** — Review per-version scan results, quarantine and oversized-file policies. Check saved connections to ClamAV, ConvertX, Erugo and Collabora.
- **Optional S3-compatible storage** — Use a dedicated prefix with local namespace metadata and a single writer. Existing local files stay in place.
- **Build fixes** — The release marker is now `VERSION.txt` to prevent collisions with `version/` on case-insensitive filesystems. Small language modules load even when the build has no gzip copy. Updated Vite and both affected semver dependency lines.

## Which download do I need?

| File | Purpose |
| --- | --- |
| `filebrowser-4.0.2-full.zip` | Complete source, documentation, `docker-compose.yaml`, source and offline Docker builds, native tools and both Linux binaries |
| `filebrowser-jail-4.0.2.zip` | In-place upgrade with rollback for a matching `v3.3.1/directory-fix` systemd jail |
| `linux-amd64-filebrowser.tar.gz` | Standalone Linux x86-64 binary with embedded UI |
| `linux-arm64-filebrowser.tar.gz` | Standalone Linux ARM64 binary with embedded UI |
| `SHA256SUMS` | SHA-256 checksums for the four files above |

Verify the downloaded files against `SHA256SUMS` before extracting. Use the full ZIP for offline Docker. GitHub’s automatic source archives omit compiled executables.

## Before upgrading

Record the current mounts and port. The Compose defaults now use port 8000 and named volumes `filebrowser_filebrowser`, `filebrowser_database` and `filebrowser_config`. Match your existing volumes explicitly. Pause traffic and keep a verified cold backup of the executable or image, configuration, database, upload journal, artifacts and served files. Restore matching state when rolling back.

[Install and upgrade](https://github.com/Kosztyk/filebrowser/blob/V4.0.2/docs/installation.md) · [Jail rollback](https://github.com/Kosztyk/filebrowser/blob/V4.0.2/native-install/jail/README.md) · [Workspace](https://github.com/Kosztyk/filebrowser/blob/V4.0.2/docs/4.0.2.md) · [Transfer client](https://github.com/Kosztyk/filebrowser/blob/V4.0.2/docs/transfers.md) · [Object storage](https://github.com/Kosztyk/filebrowser/blob/V4.0.2/docs/object-storage.md) · [Full comparison](https://github.com/Kosztyk/filebrowser/compare/V3.3.1...V4.0.2)

[Earlier fork releases](https://github.com/Kosztyk/filebrowser/blob/master/CHANGELOG_CUSTOM.md)
