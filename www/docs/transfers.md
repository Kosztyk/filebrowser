# Native transfer helper

Use [filebrowser-transfer.py](https://github.com/Kosztyk/filebrowser/blob/V4.0.3/tools/filebrowser-transfer.py) with Python 3.10 or later. It uses only the standard library. Run these commands from the repository root or the extracted full ZIP on your client.

```bash
python3 tools/filebrowser-transfer.py --help
```

Create an API token under Workspace → API tokens, scoped to an existing folder. For normal transfers choose read/upload/jobs. For replacement also choose write. For delete operations choose delete. The token cannot exceed its owner's current permissions. Store it privately, for example in `~/.config/filebrowser/token` with directory mode 700 and file mode 600. Do not put it in shell history, a shared script or a command-line argument. The helper accepts `--token-file` or environment variable `FB_API_TOKEN`. It never stores that secret in its state file.

```bash
python3 tools/filebrowser-transfer.py --server https://files.example.com \
  --token-file "$HOME/.config/filebrowser/token" \
  upload ./large.iso /incoming/large.iso
```

Replace the example URL and paths. Include your server's base URL in `--server`, for example `https://files.example.com/fb`. Remote paths are absolute **within your File Browser account scope**, and must also be inside the token's folder scope. The destination names the file, not just a directory.

## Resume and conflicts

Press Ctrl+C to stop locally. Rerun the same command with the same local state file. The helper queries the server's durable offset and verifies the received prefix before continuing. It computes a full SHA-256 before upload, so a large file has an initial local hashing phase. A changed source cannot reuse the old session. Server receipt and final publication/scanner state are reported separately.

The default state file is `~/.local/state/filebrowser-transfer/state.json`, private mode 600. Use `--state /private/path/state.json` before the command to isolate servers/batches. Keep it and the original upload source until completion. Never share it casually. The JSON includes file paths, upload IDs, hashes and checkpoints, but not API tokens. Closing the browser does not affect the helper. Token revoke/expiry or changed permissions stops work. Issue a suitable token and start a separately authorized transfer rather than broadening an old session.

Existing destinations stop by default. For the examples below, either set `FB_API_TOKEN` privately or add `--token-file "$HOME/.config/filebrowser/token"` before each subcommand. Choose a conflict policy for the upload.

```bash
python3 tools/filebrowser-transfer.py --server https://files.example.com \
  upload ./report.txt /incoming/report.txt --conflict replace
python3 tools/filebrowser-transfer.py --server https://files.example.com \
  upload ./report.txt /incoming/report.txt --conflict keep-both
python3 tools/filebrowser-transfer.py --server https://files.example.com \
  upload ./report.txt /incoming/report.txt --conflict skip
```

Replace preserves previous contents and uses a version guard. Keep-both chooses a new server name safely. The same state tracks the same transfer: use a new state file for an intentional new upload of a changed source. Creation has a persisted idempotency key, including recovery after a lost response.

## Downloads and prepared folders

```bash
python3 tools/filebrowser-transfer.py --server https://files.example.com \
  download /incoming/large.iso ./large.iso --sha256 EXPECTED_SHA256
python3 tools/filebrowser-transfer.py --server https://files.example.com \
  folder /photos ./photos.zip
```

Downloads use a neighboring `.fb-part` file and server validators/ranges. Rerun after interruption. A changed remote validator restarts the partial safely. A supplied SHA-256 must match before the final rename. Local destinations are protected unless `--overwrite` is explicitly supplied before `download`/`folder`. Prepared folder downloads persist their archive job and resume while the result remains available. Expired/removed archives need a new preparation/state entry. Folder archives are ZIPs.

## Batch retry and jobs

Create a JSON manifest, e.g. `uploads.json`:

```json
[
  {"source":"/home/alex/videos/a.mkv","destination":"/incoming/a.mkv"},
  {"source":"/home/alex/videos/b.mkv","destination":"/incoming/b.mkv"}
]
```

```bash
python3 tools/filebrowser-transfer.py --server https://files.example.com \
  --state ./private-batch-state.json batch uploads.json
python3 tools/filebrowser-transfer.py --server https://files.example.com \
  --state ./private-batch-state.json batch uploads.json --retry-failed
python3 tools/filebrowser-transfer.py --server https://files.example.com jobs
python3 tools/filebrowser-transfer.py --server https://files.example.com jobs JOB_ID
python3 tools/filebrowser-transfer.py --server https://files.example.com jobs JOB_ID --action cancel
```

Completed/skipped rows are not resubmitted. Processing failures retry their existing session when permitted. Failed-only retry applies only to rows marked failed in that state. Ctrl+C pauses the current local invocation. It does not cancel a server job already processing. Use Workspace or a supported jobs action to cancel that job. The helper exits with 0 for success, 1 for failure and 130 after an interruption.

The default chunk size is 8 MiB (allowed 1 KiB–32 MiB). `--chunk-size` and `--timeout` appear before the command. HTTP is allowed automatically only for localhost. Trusted LAN HTTP needs explicit `--allow-http`. Cross-origin redirects never receive credentials. Per-token request limits and server transfer/retention/capacity policies apply. Tiny chunks can hit a request limit. API credentials must be sent over a trusted connection.
