# artifact-server

A browsable store of files (images, audio, video, text, docs) behind plain HTTP.
Base URL: `{{BASE}}`
Serving root: `{{ROOT}}` · version {{VERSION}} · {{WRITE_STATE}} · upload limit: {{LIMIT}}

No authentication: the port is reachable on the LAN and the tailnet only. Do not publish it.

## Do this first

```bash
curl -s {{BASE}}/api/health          # {"ok":true,"writable":true,...}
curl -s {{BASE}}/api/docs            # machine-readable contract instead of this prose
```

Read `writable` from `/api/health`. If it is false, stop — every write returns 403.

## Reading

| request | result |
|---|---|
| `GET /api/health` | liveness: `ok`, `root`, `version`, `writable`, `max_upload` |
| `GET /api/docs` | this contract as JSON, if you would rather parse than read |
| `GET /api/list?path=<dir>` | JSON `{path, parent, root, entries[], counts{}}`. Each entry: `name, path, is_dir, size, mod, kind, mime` |
| `GET /raw/<path>` | the file, `inline`, correct `Content-Type`, supports `Range` so audio/video seek properly. Add `?download=1` to force a download instead of inline display |
| `GET /view/<path>` | standalone HTML page for one file — player, download, link back to its folder. The link to hand to a person |
| `PUT /api/upload/<dir>/<name>` | store a raw request body at that path — see Writing |
| `POST /api/upload?path=<dir>` | multipart upload, one file per part |
| `POST /api/mkdir?path=<dir>` | create a folder (and parents); idempotent |
| `POST /api/rename?path=<rel>&to=<rel>` | rename in place — `to` may be a bare name or a path; never overwrites |
| `POST /api/move?path=<rel>&to=<rel>` | move a file or folder; same `to` rules as rename |
| `POST /api/copy?path=<rel>&to=<rel>` | copy a file, or a whole folder tree; same `to` rules |
| `DELETE /api/delete?path=<rel>&confirm=1` | delete a file (folders need `recursive=1`). Permanent |
| `GET /` | the HTML browser: cards play audio/video inline, and each file offers share (`/view/…`) and download |

`path` is slash-separated and relative to the root; empty string (or `/`) is the top.
`kind` is one of `dir image audio video text doc other`. `mod` is unix seconds.

## Writing

Two shapes. Both take `onconflict`:

- `fail` (default) — 409 when the destination exists. Nothing is clobbered by accident.
- `overwrite` — replace the existing file. The response has `replaced: true`.
- `rename` — keep both: store as `name-1.ext`; the response's `path` and `renamed_to` say where it went.

### One file, raw body (preferred — no wrapping, no buffering)

```bash
curl -T ./bin-night.mp3 '{{BASE}}/api/upload/project/thing/v3/bin-night.mp3'

# same thing, for clients that dislike slashes in the path:
curl -T ./bin-night.mp3 '{{BASE}}/api/upload?path=project/thing/v3&name=bin-night.mp3'
```

Answer (201):

```json
{"path":"project/thing/v3/bin-night.mp3","size":7340032,
 "sha256":"9f2c…","replaced":false}
```

`sha256` is of the bytes actually written — compare it with your local hash and you have
verified the transfer, not just the HTTP status. Parent folders are created automatically.

### Several files, multipart

```bash
curl -F file=@01.png -F file=@02.png -F file=@notes.txt \
     '{{BASE}}/api/upload?path=stills/v1'
```

Each file part is stored under its own basename inside `path`; non-file form fields are
ignored. Answer (201): `{"path":"stills/v1","uploaded":[…],"errors":[…]}` — check `errors`
even on 201, it lists only the parts that failed. Stored names can differ from what you sent
(see `onconflict=rename`), so use `uploaded[].path`, never what you sent.

### Folders

```bash
curl -X POST '{{BASE}}/api/mkdir?path=new-project/thing'
```

Uploads create parents anyway; `mkdir` exists to stage an empty folder first. Idempotent.

## Renaming, moving and copying

```bash
curl -X POST '{{BASE}}/api/rename?path=stills/v1/old.png&to=final.png'          # rename in place
curl -X POST '{{BASE}}/api/move?path=stills/v1/final.png&to=archive/final.png'
curl -X POST '{{BASE}}/api/copy?path=stills/v1/final.png&to=stills/v2/final.png'
curl -X POST '{{BASE}}/api/copy?path=stills/v1&to=stills/v1-backup'             # whole tree
curl -X POST '{{BASE}}/api/move?path=stills/v1&to=stills/v2&onconflict=rename'
```

All three take the same `to`: a bare name means "in the folder it is already in", anything with
a slash is a path, so the destination folder decides where it lands. Answer:
`{"from":"…","to":"…","type":"file|folder","size":123}` — use the returned `to`, which differs
from what you sent when `onconflict=rename` had to dodge a name clash.

Rename and move are `os.Rename`: atomic, same filesystem, and there is no separate move
endpoint to learn — `/api/move` just says so out loud. Copy is byte-for-byte: it writes through
a hidden temp file and renames into place, keeps permission bits, and a failure removes what it
made rather than leaving a half-tree in the listing. A folder copy is capped by the upload
limit, so copying something huge fails with 413 instead of filling the disk — copy it in pieces.

Nothing is ever overwritten: an existing destination is 409 unless you pass
`onconflict=rename`, in which case the incoming item lands as `name-1.ext`. A folder cannot be
moved or copied inside itself (400), and the destination folder must already exist (409) —
which is the one place this differs from upload.

## Deleting

```bash
curl -X DELETE '{{BASE}}/api/delete?path=stills/v1/old.png&confirm=1'
curl -X DELETE '{{BASE}}/api/delete?path=stills/v1&confirm=1&recursive=1'
```

Permanent, no trash, no undo. Three gates so a stray request cannot do it: the method must be
`DELETE`, `confirm` must be present, and a folder additionally needs `recursive=1` (without it
you get 409). Answer: `{"deleted":"<path>","type":"file|folder","size":123}`.

## Rules that will bite you

- Send the file itself with `PUT`. `POST /api/upload` expects `multipart/form-data` and
  answers 400 for a bare body.
- Names and path segments starting with `.` are rejected (400): the listing hides hidden
  files, so an uploaded dotfile would be invisible.
- `..`, absolute paths and control characters are rejected before anything touches the disk.
- Writes are atomic (hidden temp file + rename): a reader never sees a half-written file and
  an interrupted upload leaves nothing visible behind.
- New folders are `0755`, files are `0644`.
- One request is capped by the upload limit above; send large sets as several requests.
- Wrong method → 405. Bad path → 400. Existing destination with `fail` → 409. Too big → 413.
- A delete without `confirm` → 400, a folder without `recursive` → 409. There is no undo.
- A rename/move/copy onto something that exists → 409 (or `onconflict=rename` to keep both);
  into a folder that does not exist → 409.
- Moving a folder into itself or below itself → 400. Copying a tree past the size limit → 413.

## Verify what you stored

```bash
curl -s '{{BASE}}/api/list?path=project/thing/v3' \
  | jq '.entries[] | select(.name=="bin-night.mp3")'
curl -sI '{{BASE}}/raw/project/thing/v3/bin-night.mp3'   # 200 + Content-Length
```

A 201 from the upload plus a listing entry with the same `size` is the honest check.
