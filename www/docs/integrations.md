# Connect external services

File Browser works without these services. Configure a service in **Settings → Global Settings** and use **Workspace → Integrations → Test saved connection & API** to check the saved configuration. Test from the server network and then verify the complete action with disposable files.

| Service | How to check it | Important behavior |
| --- | --- | --- |
| Erugo | Send a small share, then create a reverse-share invitation for a test recipient. | Invited users upload to Erugo. To collect files on this server, select **File Browser folder** in [File requests](workspace.md#collect-files-from-someone-else). |
| ConvertX | Open the file action menu and convert a small supported document. Verify the output next to the original. | A web login page alone does not confirm API compatibility. The service needs the File Browser integration endpoints. |
| ClamAV | Scan a small harmless file and check **Workspace → Security**. | Configure an HTTP scanning bridge in front of the daemon. Review skipped scans and the [oversize policy](workspace.md#scans-and-integrations). |
| Collabora Online | Open a disposable office document, save a change and reopen it. | The browser needs the public office URL. The office server needs an allowed WOPI callback URL that can reach File Browser. |

If a conversion or share shows `needs_review` in **Activity & jobs**, check the remote service before retrying. It may have accepted the operation even if the response was lost. An interrupted outbound Erugo upload must restart from the beginning.

## Example stack

The [optional Compose example](https://github.com/Kosztyk/filebrowser/blob/V4.0.2/deploy/examples/compose.integrations.yaml) uses its own project, ports, service names and volumes. Review [the example variables](https://github.com/Kosztyk/filebrowser/blob/V4.0.2/deploy/examples/.env.example) and create private configuration files before use. The example uses third-party images with version-specific APIs. Verify their availability, pin trusted versions and keep their internal endpoints off the public network.

Run Compose from the example directory so relative paths resolve correctly. The build context points to the repository root.

```bash
cd deploy/examples
# Prepare .env and erugo.env privately first.
docker compose -f compose.integrations.yaml config --quiet
```

| Service | Example address from File Browser | Configuration notes |
| --- | --- | --- |
| Erugo | `http://erugo:80` | `FB_ERUGO_URL`, `FB_ERUGO_API_KEY` and the reverse-share endpoint |
| ConvertX | `http://convertx:3000` | `FB_CONVERTX_URL` and `FB_CONVERTX_API_KEY` |
| ClamAV HTTP bridge | `http://clamav-rest-api:3000/api/v1/scan` | `CLAMAV_URL`. Port 3310 on the daemon speaks a different protocol. |
| Collabora | `https://office.example.com` | `FB_COLLABORA_URL`, `FB_COLLABORA_PUBLIC_URL`, optional `FB_COLLABORA_INTERNAL_URL` and a private `FB_COLLABORA_WOPI_SECRET` |

Saved settings can override environment defaults. Check the effective configuration after moving a server. Reverse proxies must support WebSocket upgrades for the office editor. Verify that only intended WOPI hosts are allowed.
