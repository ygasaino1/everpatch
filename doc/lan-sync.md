# LAN sync

PC1 (`serve`) is read-only toward the game. PC2 pulls.

## Protocol (TCP, default port 47800)

Every request carries the pairing code in `X-Everglow-Code`. Wrong codes are
delayed. Only paths listed in PC1's `hashes.json` are served.

| GET | Returns |
|---|---|
| `/v1/state` | `hashes.json` and `installed.json` |
| `/v1/file?path=` | the file; byte ranges supported |
| `/v1/chunks?path=` | chunk list, indexing on demand |
| `/v1/status` | `delta_min_mb`, indexing and fetch progress |
| `/v1/diff?path=&from=` | a publisher diff to the current file: hash, size, cached |
| `/v1/difffile?path=&from=` | the cached diff; byte ranges supported |
| `POST /v1/diff/fetch?path=&from=` | downloads the diff from the official server |

Discovery is a UDP broadcast on the same port. Traffic is **not encrypted**.

## Sync

- Sync mode trusts PC2's manifest and hashes only doubtful files; Repair hashes all.
- Files are processed one at a time: download, verify, rename, record.
- Delete only files listed in PC2's previous manifest and absent from PC1's.
  Compare paths case-insensitively.
- PC1's manifest must be unchanged between scan and finish.

## Publisher diffs

PC1 keeps the diffs of its online updates in `.everglow-sync/online/diffs/` and drops those that no longer lead to a current
file. PC2 prefers a cached diff. If PC1 only could fetch it, PC2 asks first and
defaults to chunks. Any failure falls back to chunks or a full copy. Diffs are
looked up in PC1's signed release list, and the rebuilt file is verified.

## Delta transfer

Files of `delta_min_mb` (default 64) or more are cut by a gear rolling hash:
about 256 KB, minimum 64 KB, maximum 1 MB. PC2 copies chunks it has and fetches
the rest; a mismatch falls back to a full download.

The gear table and chunk parameters define the cache and wire format. Change
them only together with the cache folder name and the `/v1/` path.
