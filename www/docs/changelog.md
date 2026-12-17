# File Browser 4.0.3

This patch fixes a folder browsing error in the Kosztyk fork. Opening several folders and then returning to an earlier one could display “Something really went wrong” and repeatedly return HTTP 409 from `GET /api/resources`. The error could persist across a service restart.

## What changed

File Browser keeps a small set of directory indexes. A completed indexing job could outlive its index, causing a fresh request to select a listing that no longer existed. The server now checks that the index still exists and rebuilds it when needed, including when another request removes it during lookup.

Clients paging through an explicitly requested snapshot still receive HTTP 409 if that snapshot is obsolete. Retry from offset zero without the old snapshot to avoid mixing pages from different listings.

## Upgrading from 4.0.2

Keep a verified backup and preserve your existing database, upload journal, configuration and mounts. This fix requires no schema migration, database reset or manual cache cleanup. For an existing native Linux service, use the standalone archive for your architecture. The jail helper targets installations running `v3.3.1/directory-fix`.

To verify the fix, open nine different folders within ten minutes, then return to the first. Its contents should load normally. The regression test also checks recovery after a restart and repeated requests with the same idempotency key.

## Which download do I need?

| File | Purpose |
| --- | --- |
| `filebrowser-4.0.3-full.zip` | Complete source, documentation, `docker-compose.yaml`, source and offline Docker builds, native tools and both Linux binaries |
| `filebrowser-jail-4.0.3.zip` | In-place upgrade with rollback for a matching `v3.3.1/directory-fix` systemd jail |
| `linux-amd64-filebrowser.tar.gz` | Standalone Linux x86-64 binary with embedded UI |
| `linux-arm64-filebrowser.tar.gz` | Standalone Linux ARM64 binary with embedded UI |
| `SHA256SUMS` | SHA-256 checksums for the four files above |

Verify the downloaded files against `SHA256SUMS` before extracting. Use the full ZIP for offline Docker. GitHub’s automatic source archives omit compiled executables.

[Install or upgrade](https://github.com/Kosztyk/filebrowser/blob/V4.0.3/docs/installation.md) · [Native Linux](https://github.com/Kosztyk/filebrowser/blob/V4.0.3/NATIVE_INSTALL.md) · [Jail rollback](https://github.com/Kosztyk/filebrowser/blob/V4.0.3/native-install/jail/README.md) · [Changes since 4.0.2](https://github.com/Kosztyk/filebrowser/compare/V4.0.2...V4.0.3)

## Previous release

[File Browser 4.0.2](https://github.com/Kosztyk/filebrowser/blob/V4.0.2/docs/releases/4.0.2.md) introduced Workspace, upload-only links, scoped API tokens and optional S3 storage.
