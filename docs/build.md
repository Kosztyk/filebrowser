# Build and verify 4.0.3

Use a clean checkout with Go 1.27.5, Node.js 26.13.0, pnpm 12.16.1 and Task 3.54.0. The backend embeds the production frontend. Build the frontend before compiling a standalone executable.

```bash
task build
./filebrowser version
go mod verify
go test -race -count=1 ./...
go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...
python3 -m unittest discover -s native-install -p 'test_*.py'
python3 validation/cli_edges.py
python3 validation/smoke-transfer.py
```

In `frontend/`, run `pnpm run lint`, `pnpm run test` and `pnpm audit --audit-level=low`. Install the Playwright Chromium browser and its system dependencies with `pnpm exec playwright install --with-deps chromium` on a disposable development host before running `pnpm run test:browser`.

For the documentation, use a Python 3.15 virtual environment and run these commands from the root of the checkout.

```bash
python -m pip install --require-hashes -r www/requirements.txt
python -m mkdocs build --strict --config-file www/mkdocs.yml
```

## Release assets

After `task build`, use `python3 tools/package-release.py` on Ubuntu Linux AMD64 or ARM64 with Python 3.12+, the system CA package and the Go version above. The tool requires a clean tracked tree and a new `release-assets/` directory. Move any existing output aside first.

The script reads the committed files from `git archive HEAD`, adds the built frontend, compiles both Linux targets and the offline entrypoint, and records the commit and executable hashes in `binaries.json`. The native release version suffix is `security-review`. The source-built Docker image reports `docker-source`. A local Task build reports the short commit ID.

```bash
cd release-assets
sha256sum --check SHA256SUMS
unzip -tq filebrowser-4.0.3-full.zip
unzip -tq filebrowser-jail-4.0.3.zip
```

The full ZIP has the repository layout under `filebrowser-4.0.3-full/`. The jail kit extracts to `fb-jail/`. Both ZIPs have an internal checksum file, and the release has a separate checksum file covering all four downloads. Verify the external checksum before extraction.

The [CI workflow](../.github/workflows/ci.yaml) builds and starts the source and offline Compose images, compares the executables in the ZIP and tar archives and runs a transfer against the packaged executable. A release commit on `master` with subject `release: File Browser 4.0.3` publishes the checked artifacts and matching notes under `V4.0.3` after every required job passes. Publishing to a container registry is separate.
