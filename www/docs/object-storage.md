# Optional S3-compatible storage

Local disk is the default. The backend is opt-in and **does not import your existing NAS tree**. Examples assume an existing native service with root `/mnt/data` and database `/root/filebrowser.db`. Leave those mounts in place. Use a separate empty root such as `/mnt/filebrowser-objects` on a disposable test installation. The server refuses to shadow existing files or nested mounts under a virtual root. External symlinks and command execution are not supported by this backend.

## Storage model and requirements

The provider stores immutable payload objects under a dedicated bucket/prefix. Local `/root/filebrowser.db.objects.db` maps filenames, directories, permissions, sizes and versions atomically to those objects. `/root/filebrowser.db.objects.db.tails` holds bounded multipart tails. `/root/filebrowser.db.uploads.db` holds acknowledged upload sessions, jobs and other app state. **The bucket alone is not a usable backup of the namespace.** Keep metadata, journal and tails consistent.

A single native server writes one namespace. Both a local database lock and a remote conditional-write lease enforce this. The provider must support Signature V4, HEAD/GET/ranges, PUT/DELETE, conditional If-Match and If-None-Match writes, and multipart create/upload/copy/status/complete/abort. The health probe checks these contracts. An incompatible conditional-write implementation is refused, not treated as a safe multi-writer store. Do not disable lease checks or run independent namespace databases on the same prefix.

Ranged reads stream from immutable blobs. Renames change local metadata without copying large payloads. Existing open readers retain immutable content; saves publish a new object and namespace version. The app's office locks, history, scanner, quota and recycle policies still apply. Durable multipart uploads keep full parts remotely plus a bounded local tail/previous checkpoint. Recovery rolls back bytes not acknowledged by the upload journal. Completing an upload and publishing it remain separate steps; scanning is streamed before publication.

Default part size 16 MiB, dynamic up to 512 MiB for very large files; provider/app upper upload bounds apply (up to 5 TiB, provider part rules permitting). Local cache default 4 GiB; concurrent transfers need capacity for retained previous/current tails. Requests default to 30-minute timeout. Raw provider capacity is unknown: the dashboard reports logical usage, retired blobs and local cache separately. Immutable retired payloads are removed after default 90 days (minimum 7), independently from app history retention. Keep provider lifecycle rules from deleting still-live payloads. A provider rule to abort **untracked incomplete multipart uploads after a suitably long recovery window** can clean up provider sessions whose creation response was lost; it must not expire active paused uploads sooner than your application session policy.

## Configure a test server

Use the administrator's **Workspace → Storage → Optional object storage** form for saved settings and capability probe. Credentials are read from environment variable names, never stored as secret values in the application database. Default names:

```text
FILEBROWSER_S3_ACCESS_KEY_ID
FILEBROWSER_S3_SECRET_ACCESS_KEY
FILEBROWSER_S3_SESSION_TOKEN    optional; configure its variable name
```

**Before upgrading a configured S3 installation**, check the variable names in the Storage panel. Version 4.0.3 accepts the defaults above and role-specific names with a profile, such as `FILEBROWSER_S3_BACKUP_ACCESS_KEY_ID`, `FILEBROWSER_S3_BACKUP_SECRET_ACCESS_KEY`, and `FILEBROWSER_S3_BACKUP_SESSION_TOKEN`. Profile segments use uppercase letters and digits separated by underscores. If you previously used other names, set the dedicated variables and update the names in the Storage panel before upgrading. An explicitly configured session token must be present. Leave the session-token field blank for permanent credentials.

Set `FILEBROWSER_S3_ENDPOINT=https://s3.example.com` in the service environment to pin the destination of signed requests and diagnostics. Replace the example with your exact service endpoint, including its port when applicable. Without this optional pin an application administrator can select the endpoint. Use a direct endpoint for the correct region because the client does not follow redirects. The default approved private CA path is `/etc/filebrowser-s3-ca.pem`. If you use another CA file, set `FILEBROWSER_S3_CA_FILE` to that exact path in the service environment before upgrading. The CA must be a regular file of at most 4 MiB. Include the same settings in the environment for offline commands.

Add secret assignments privately to `/etc/filebrowser.env` using `sudoedit`. Keep mode 600 and confirm that the service loads this file with `EnvironmentFile=`. Grant the service account the provider permissions listed above in its dedicated prefix. Do not paste credentials into diagnostics or shell commands. SDK logs and token lists do not expose them.

For a native offline setup after a successful backup:

```bash
sudo systemctl stop filebrowser
sudo install -d -m 0750 /mnt/filebrowser-objects
sudo /usr/local/bin/filebrowser -c /etc/filebrowser.json \
  --database /root/filebrowser.db object-storage configure \
  --enabled --endpoint https://s3.example.com --bucket filebrowser-test \
  --prefix independent-test-prefix --region us-east-1
```

Replace the example endpoint/bucket/prefix/region. Edit the **active** service JSON (`/etc/filebrowser-test.json` if you use the test override) so `root` is `/mnt/filebrowser-objects`, and update any `--root=/mnt/data` test override to `--root=/mnt/filebrowser-objects`. Do not move or remove `/mnt/data`. Existing users' relative scope folders will be initialized in the virtual namespace, but existing files remain on their original local disk. Restart and test with sample files only:

```bash
sudo systemctl daemon-reload
sudo systemctl start filebrowser
sudo systemctl status filebrowser --no-pager
sudo journalctl -u filebrowser -n 50 --no-pager
```

Saving settings requires a service restart to change the active backend. The UI shows configured/active differences. HTTPS verifies certificates. For a private CA, configure a readable CA file through the form. Plain HTTP requires explicit opt-in and is suitable only for a trusted test network. The automated tests use an isolated S3-compatible fixture. Verify capabilities with your own provider before accepting data.

## Backup and isolated restore

For the [native test layout](https://github.com/Kosztyk/filebrowser/blob/V4.0.3/NATIVE_INSTALL.md#test-host-helper-in-the-full-zip), use the migration helper in the full ZIP. Finish active transfers and quiesce other writers first. A full backup stops File Browser, opens/reconciles the namespace offline, seals acknowledged incomplete prefixes without publishing them, exports all referenced immutable payloads plus a checked namespace manifest, and includes the portable export with the main database, journal, namespace and tails. It restarts the source service when it was running. A resumed source can continue those sealed partial prefixes using server-side multipart copies.

```bash
# Run from the extracted full ZIP directory.
sudo python3 native-install/filebrowser_migrate.py backup \
  "$HOME/filebrowser-migration/backups"
```

If the service uses a separate test JSON, append `--extra /etc/filebrowser-test.json`. If you configured a private CA file, include it explicitly too, for example `--extra /etc/filebrowser-s3-ca.pem`. The helper reads the confirmed environment file without executing it. A full export can take a long time and consumes local temporary space roughly equal to the referenced remote payloads, plus the final backup archive. Put backups on a suitably sized volume outside the served root. Admission checks reject insufficient known free space; unexpected provider/network/disk failures leave the source restart path intact.

A state-only S3 clone is refused: sharing copied namespace identity with the source could damage isolation. For a fresh native **TEST restore**, transfer the completed backup and checksum, then specify a **new dedicated prefix**:

```bash
sudo bash install-native-test.sh restore /path/to/backup.tar.gz \
  --object-prefix independent-restored-test-prefix
```

The supplied prefix must differ from the original. Whole-export SHA-256 validation happens before provider access; a corrupt archive is rejected. The restored service remains stopped. The restored environment still contains original endpoint/bucket credential configuration; prepare separate test provider credentials/settings before using any different provider. The native helper's import uses the configured endpoint/bucket and new prefix. A destination prefix already leased by another namespace is refused. Never point a test clone at the production prefix. Native mounts/ACL/systemd and your real provider need machine-specific testing.

Offline expert commands also exist:

```bash
sudo /usr/local/bin/filebrowser -c /etc/filebrowser.json object-storage status
sudo /usr/local/bin/filebrowser -c /etc/filebrowser.json object-storage export --output /safe/path/objects.tar
sudo /usr/local/bin/filebrowser -c /etc/filebrowser.json object-storage import --archive /safe/path/objects.tar
```

The database and service root flags must match the installation; the service must be stopped. These commands do **not** load an EnvironmentFile automatically; export/import require the credential variables in their process environment. The native helper does that safely for `/etc/filebrowser.env`. Direct commands are for administrators who already provide a controlled environment. Manual import needs a configured isolated destination, a separate namespace database path and an empty root; do not use it to overwrite an active namespace. Export/import archives contain full file contents; protect them like the original backup.
