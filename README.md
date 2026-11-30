# Disk Treemap

Disk Treemap is a lightweight, self-hosted disk usage explorer for a single directory tree. It gives you a browser-based treemap, folder inspector, and quick filters so you can find large folders and files without digging through a file manager by hand.

Scans run only when you ask for them. The UI stays constrained to one configured root path, which makes it practical for servers, NAS mounts, game servers, media libraries, and other large storage directories.

![Disk Treemap overview](docs/images/explorer-overview.png)

## Quickstart

### Docker Compose (recommended)

Prerequisites:

- Docker Engine or Docker Desktop
- A folder you want to inspect

1. Open `docker-compose.yaml`.
2. Replace `/host/path/to/analyze` with the folder you want to scan.
3. Start the app:

```bash
docker compose up -d --build
```

4. Open [http://localhost:8080](http://localhost:8080)
5. Click `Run Scan`
6. Click treemap tiles or inspector rows to drill into large folders

Example volume mapping:

- Linux or macOS: `- /srv/storage:/scanroot:ro`
- Windows: `- C:\Data:/scanroot:ro`

The included compose file already persists scan data in a Docker volume named `treemap-data`.

### `docker run`

If you prefer a one-off container:

```bash
docker build -t disk-treemap:latest .

docker run --rm \
  --user 0:0 \
  -p 8080:8080 \
  -e ANALYZE_ROOT=/scanroot \
  -e DATA_DIR=/data \
  -v /host/path/to/analyze:/scanroot:ro \
  -v treemap-data:/data \
  disk-treemap:latest
```

Then open [http://localhost:8080](http://localhost:8080).

## Development checks

Use the Go version declared in `go.mod` and Node.js 22 or newer. On PowerShell, run the complete local feedback loop with:

```powershell
./scripts/check.ps1
```

The script checks Go formatting, runs the Go test suite with all `go vet` analyzers, and checks frontend syntax and behavior. It keeps Go caches and telemetry state in ignored workspace directories so the same command also works in restricted development environments.

## What It Does

- Runs on-demand scans instead of continuous background indexing
- Shows the current folder as an interactive treemap
- Lets you drill down with clicks, breadcrumbs, and an inspector panel
- Filters the current view by name, type, minimum size, and sort order
- Keeps browsing limited to one configured root path
- Persists scan data across restarts when `DATA_DIR` is backed by a volume
- Retains recent snapshots and compares added, removed, and changed paths
- Searches recursively, summarizes file extensions, and exports CSV or JSON
- Pages through large folders and filters by extension and modification date
- Reports unreadable paths and exclusions, and supports cancelling a running scan
- Shows allocated file storage on Linux, with hardlinks counted once per scan

## First Use

1. Start the container and open the web UI.
2. Click `Run Scan`.
3. Wait for the scan status to change to `Ready`.
4. Click large rectangles to focus items.
5. Open folders from the treemap or the inspector list.
6. Use search or minimum size filters to remove noise.

Notes:

- Only one scan runs at a time.
- Large directory trees may take a while on the first pass.
- The current view shows the direct contents of the selected folder.
- The `In view` metric appears only when filters or result limits hide part of the total size.

## Reading the Interface

- `Root`: The fixed top-level directory exposed by the app
- `Current view`: The folder you are currently exploring
- `Folder size`: The full size of the current folder
- `Items`: The number of direct child items currently represented
- `Last scan`: When the most recent completed scan finished
- `Treemap`: Visual size comparison of the current folder contents
- `Inspector`: The currently selected item plus the folder's direct children

## Typical Use Cases

- Find what is filling a game server save directory
- Inspect media libraries, downloads folders, or backup volumes
- Check which subfolders inside an application data directory are growing
- Explore large mounted folders on a server without installing a full desktop tool

## Recommended Deployment Notes

- Mount the scan root read-only whenever possible
- Use a persistent volume for `DATA_DIR` so scans survive container restarts
- On first start with the former path-based node schema, Scan Runs backed by that legacy schema are removed automatically; existing compact Scan Snapshots remain
- Keep the app behind a reverse proxy or private network if others can reach it
- The container runs as `root` by default so it can read more files; use that deliberately

## Configuration

### Common Settings

| Variable | Required | Default | Purpose |
| --- | --- | --- | --- |
| `ANALYZE_ROOT` | Yes | none | Absolute path that the UI is allowed to scan and browse |
| `LISTEN_ADDR` | No | `:8080` | HTTP listen address inside the container |
| `DATA_DIR` | No | `/data` | Directory where scan data is stored |
| `SCAN_PROFILE` | No | `balanced` | Scan control profile: `balanced`, `throughput`, `low-impact`, or `fixed` |
| `SCAN_TIMEOUT` | No | `0` | Maximum scan duration in seconds; `0` disables the timeout |
| `MAX_CHILDREN_PER_QUERY` | No | `500` | Maximum number of direct child items returned for a folder view |
| `SNAPSHOT_RETENTION` | No | `10` | Number of completed snapshots to retain; minimum `1` |
| `SCAN_EXCLUDE` | No | `[]` | JSON array of relative glob patterns, e.g. `["cache","downloads/*.tmp"]` |
| `AUTH_USERNAME` | No | none | Optional HTTP Basic authentication username; requires `AUTH_PASSWORD` |
| `AUTH_PASSWORD` | No | none | Optional HTTP Basic authentication password; requires `AUTH_USERNAME` |

### Snapshot analysis and scan coverage

Select a retained snapshot to browse its contents. Compare it with another snapshot to see added, removed, and modified paths, ordered by absolute size change. Directory changes include descendant sizes, so summing all comparison rows would double count changes. Comparisons use sizes, types, and modification times, not content hashes.

Use the analysis controls to search the entire root, summarize extensions within the current subtree, or export matching entries. Folder exports include direct children; recursive exports include descendants. Date filters use modification time, not last access time. CSV exports neutralize spreadsheet formula prefixes in paths.

Scan coverage lists unreadable paths and configured exclusions. An incomplete folder's size is only the readable portion. Excluded entries remain marked in the folder listing with zero included bytes; their contents are not traversed. Patterns without `/` match basenames at any depth; patterns with `/` match root-relative paths. Use `/` on every platform. `*`, `?`, and character classes are supported, but `**`, absolute paths, and `..` are rejected. Changed patterns apply to the next scan and are recorded with that snapshot.

Allocated storage is available on Linux and measures file data blocks, excluding directory overhead. Sparse files can occupy less storage than their logical size. Hardlinks are counted once per scan and attributed to the first encountered link, so attribution between folders can vary with scan order. This does not measure exclusive reclaimable space for compressed, deduplicated, or reflinked files. Unsupported platforms and older snapshots show allocated storage as unavailable, never as an estimated value.

Cancelling a scan discards its partial snapshot and preserves completed snapshots. Once final publication begins, cancellation is no longer accepted. Retention removes the oldest completed snapshots beyond `SNAPSHOT_RETENTION`; the latest Scan Run is retained even if it failed or was cancelled.

### Optional access protection

Set both authentication variables to protect the UI and all API routes, including health checks. Browsers show their native login prompt. Keep credentials outside version control and use HTTPS at your reverse proxy when connecting over an untrusted network. Without these variables, the app remains accessible without authentication. This is a single-account access gate, not a role or user-management system.

<details>
<summary>Scan profiles and advanced tuning</summary>

| Variable | Default | Purpose |
| --- | --- | --- |
| `SCAN_PROGRESS_INTERVAL_MS` | `200` | How often progress updates are emitted while a scan runs |

The profiles set filesystem concurrency and SQLite write-batch limits as one coherent policy:

- `balanced`: adaptive control for stable throughput on typical hosts
- `throughput`: higher limits for fast storage
- `low-impact`: lower limits for shared or resource-constrained hosts
- `fixed`: stable, non-adaptive concurrency and batch size

The former `SCAN_AUTOTUNE`, `SCAN_MIN_CONCURRENCY`, `SCAN_MAX_CONCURRENCY`, `SCAN_WRITE_BATCH_SIZE`, `SCAN_MIN_WRITE_BATCH_SIZE`, and `SCAN_MAX_WRITE_BATCH_SIZE` variables are no longer accepted. Replace them with `SCAN_PROFILE`.

</details>

## Troubleshooting

### The container does not start

- Make sure `ANALYZE_ROOT` points to an absolute path inside the container, such as `/scanroot`
- Make sure the host folder in your bind mount actually exists

### The UI opens, but folders are missing or empty

- The container may not have permission to read those folders
- On Docker Desktop, make sure the host drive or folder is shared with Docker
- Read-only mounts are fine, but the mounted folder still needs to be listable

### A scan takes too long

- Large trees can take time with a filesystem walk
- For trees with many small files and fast storage, use `SCAN_PROFILE=throughput`
- If you need stable non-adaptive behavior, use `SCAN_PROFILE=fixed`
- On shared or resource-constrained hosts, use `SCAN_PROFILE=low-impact`
- Narrow the root path if you only care about one subtree
- Set `SCAN_TIMEOUT` if you want long scans to stop automatically

### Port `8080` is already in use

Change the published port in `docker-compose.yaml`, for example:

```yaml
ports:
  - "8081:8080"
```

Then open [http://localhost:8081](http://localhost:8081).

## Limitations

- Scanning uses a regular filesystem walk; there is no NTFS MFT-style acceleration
- Symlinks are not followed
- The UI focuses on one configured root path at a time
- Built-in authentication is optional and uses one shared account

<details>
<summary>API endpoints</summary>

These are mainly useful for automation or custom integrations.

- `GET /api/v1/health`
- `GET /api/v1/config`
- `POST /api/v1/scans`
- `GET /api/v1/scans` (retained completed snapshots)
- `POST /api/v1/scans/{scan_id}/cancel`
- `GET /api/v1/scans/{scan_id}/diagnostics`
- `GET /api/v1/scans/{scan_id}/diff?base=<older-scan-id>&path=<absolute-path>&limit=<n>&offset=<n>`
- `GET /api/v1/scans/{scan_id}/extensions?path=<absolute-path>`
- `GET /api/v1/scans/{scan_id}/export?path=<absolute-path>&format=<csv|json>&scope=<folder|recursive>`
- `GET /api/v1/scans/{scan_id}`
- `GET /api/v1/scans/{scan_id}/explore?path=<absolute-path>&limit=<n>&q=<substring>&type=<file|dir>&min_size=<bytes>&sort=<size_desc|size_asc|name_asc|name_desc>`
- `GET /api/v1/scans/{scan_id}/children?path=<absolute-path>&limit=<n>&q=<substring>&type=<file|dir>&min_size=<bytes>&sort=<size_desc|size_asc|name_asc|name_desc>`
- `GET /api/v1/scans/{scan_id}/largest?path=<absolute-path>&limit=<n>&q=<substring>&type=<file|dir>&min_size=<bytes>&sort=<size_desc|size_asc|name_asc|name_desc>`

</details>

Folder queries also accept `offset`, `extension` (for example `.pdf`), and `modified_before` (Unix seconds). The same filters apply to recursive search, extension summaries, and exports. Diff queries compare all changes under the requested path.
