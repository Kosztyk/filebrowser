# File Browser 4.0.3 user guide

Open **Workspace** in the sidebar. It opens on **Transfers**. Select **Back to files** to return to the folder view.

Workspace brings the transfer, job and version tools from 3.3.1 into one place. New tools include a recycle bin, indexed search, storage accounting, upload-only links and scoped API tokens. The controls you see depend on your permissions.

## Finish an interrupted transfer

1. In **Workspace → Transfers**, enter an **Upload destination** such as `/incoming` and select **Choose files**.
2. Use **Pause active** to pause a batch. To continue after reopening the browser, choose **Reselect original file** for each interrupted transfer. File Browser checks the bytes already received before resuming. For files that were still waiting in the queue, use **Choose files** again.
3. Wait for **ready**. At 100% transferred, the server may still be scanning or saving the file. **Retry failed only** leaves successful transfers alone.

If a name already exists, compare the sizes and dates. **Compare text** supports UTF-8 files up to 256 KiB. Choose **Keep both with a new name**, **Skip this upload** or **Replace and save previous contents**. If someone changes the destination while you decide, compare it again before replacing it.

For a folder download, open **Prepared downloads** on the same tab. Enter one full path per line, such as `/photos/2025` and `/photos/2026`, name the ZIP and choose **Prepare download**. When the ZIP is ready, select **Download archive**. Prepare a new ZIP to include later edits. **Remove prepared archive** leaves the source files intact.

Use **Workspace → Activity & jobs** to filter work by operation or state. If an Erugo share or ConvertX conversion shows `needs_review`, check the external service before retrying. It may have accepted the request even if File Browser lost the response.

## Recover a file or free space

| What happened | Where to go | What to do |
| --- | --- | --- |
| You deleted a file or folder in File Browser | **Workspace → Recycle bin** | Choose **Restore…** and check the destination. Use **Keep both with a new name** if another file has taken its place. |
| You replaced a file | Select the file, then **Info → Version history & recovery** | Download a previous copy to check it. **Restore this version** also saves the current contents in history. |
| You reached your quota | **Workspace → Storage** | Check retained versions, recycled files, incomplete uploads and prepared archives. Remove unwanted archives first. **Delete permanently** in the recycle bin is irreversible. |

Moving files into the recycle bin still counts toward quota. If another application changed the files, choose **Reconcile usage** to refresh the totals. Changes made outside File Browser can bypass version history. Keep independent backups.

## Search across folders

Open **Workspace → Find files** and choose **Build index**. To find large invoices, set **Within folder** to `/accounts`, **Name contains** to `invoice`, **Type** to `pdf` and **Minimum bytes** to `1000000`. The index covers names and metadata. Text inside PDFs is outside the search.

Select **Favorite** beside a result to pin it under **Favorites & recents**. Use **Rebuild index** if files added outside File Browser have yet to appear.

## Collect files from someone else

Open **Workspace → File requests** with Share permission. If Erugo reverse sharing is enabled for your account, it is selected first. **Request files with Erugo** emails an invitation and the uploads go to Erugo.

To receive uploads directly in File Browser, you also need Create permission.

1. Choose **File Browser folder** if the provider selector appears. Enter a title and an existing destination such as `/incoming/invoices`.
2. Set an expiry, maximum file count, total bytes and per-file bytes. To accept only PDF and JPEG filenames, enter `.pdf, .jpg, .jpeg` under **Allowed extensions**.
3. Choose **Create upload-only link** and copy the link immediately. Anyone with the link can submit files without an account. The page cannot browse or download submissions.

Use **View submissions** to check progress. **Rotate link** issues a replacement and stops unfinished uploads on the old link. **Revoke** closes the request and stops unfinished submissions.

## Automate a transfer

In **Workspace → API tokens**, select an existing folder, set an expiry and grant only the operations the client needs. For a download from `/reports`, select that folder and only `read`. Copy the token when shown and save it in a private file with mode `600`.

Run the [transfer helper](https://github.com/Kosztyk/filebrowser/blob/V4.0.3/tools/filebrowser-transfer.py) from the repository root with Python 3.10 or later. Substitute your server URL, including its base path, and the full remote path within your account.

```bash
python3 tools/filebrowser-transfer.py --server https://files.example.com \
  --token-file "$HOME/.config/filebrowser/token" \
  download /reports/annual.pdf ./annual.pdf
```

Rerun the same command after an interruption. Keep the `.fb-part` file and the local state in `~/.local/state/filebrowser-transfer/state.json`. Preparing a folder ZIP requires both `read` and `jobs`. Uploading a replacement requires `upload` and `write`. Tokens remain subject to the owner's permissions.

## Administrator reference

The default history policy changes from five versions for seven days in 3.3.1 to ten versions for 30 days. Check the settings below for your server’s actual limits.

| Setting | Default | Where to change it under **Settings** |
| --- | --- | --- |
| Upload recovery | 72 hours | **Global Settings** |
| Prepared ZIP availability | 24 hours | **About / System** |
| Version history | 10 previous versions per file for up to 30 days, 100 GiB per scope | **About / System** |
| Recycle bin | 30 days, 100 GiB total | **About / System** |
| Quarantine | 30 days, 20 GiB total | **About / System** |
| Search index | 1,000,000 entries and 512 MiB of metadata per scope | **About / System** |
| User quota | `0` means unlimited | **User Management** |

### Scans and integrations

Configure a compatible HTTP scanner under **Settings → Global Settings → ClamAV scanning**. With automatic scanning enabled, files above 1,900,000,000 bytes are published with a skipped-scan warning by default. Change **Files above the scan limit** to **Send to scanner anyway** or **Keep unpublished until policy changes** if you require scanning of larger uploads.

In **Workspace → Security**, check the result for the current file version. A skipped, stale or unknown result gives no clean verdict. Use **Rescan** before releasing a quarantined item. Release requires a fresh clean result.

In **Workspace → Integrations**, run **Test saved connection & API** for each configured service after upgrading. The panel covers ConvertX, Erugo, ClamAV and Collabora/WOPI. For Collabora, configure an internal or external File Browser URL that the office server can reach.

### Storage and upgrades

Local storage remains the default. **Workspace → Storage → Optional object storage** requires a separate empty root, a private S3-compatible bucket with a dedicated prefix, conditional writes and multipart support. Save the settings and restart to switch backends. Existing files stay on the original filesystem.

Before upgrading, finish transfers and office saves, stop writes and back up the data, configuration, executable and database together. Include the adjacent `.uploads.db` journal and its `.artifacts` directory. For object storage, also preserve the provider payloads, `.objects.db` and its `.tails` directory. Use one File Browser instance per data tree. The server keeps upload state locally and ignores the legacy Redis cache URL. For rollback, restore the matching pre-upgrade state before starting the older executable.
