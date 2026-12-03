# artifact-server

A browser *and* upload target for a directory of generated artifacts — audio, video, images,
text — served over HTTP with Range support so media seeks properly.

The problem it solves: generators are expensive and non-deterministic. Re-running one to
*look* at what it produced is a waste, and a re-run is not the artifact you approved. So the
originals live in one directory, and this puts a browser on them. One static Go binary, no
dependencies, no build step for the UI (it is embedded).

```
artifact-server -root ~/artifacts -addr 0.0.0.0:8089
```

## What you get

- Folder tree under the root, browsable with breadcrumbs, filter and sort (name / newest /
  largest / kind), grid or list.
- Click an image → full-size viewer with ← / → through the folder. Click audio or video →
  HTML5 player with a playlist position (`3 / 12`) and keyboard seek-prev/next between
  files. Playback never starts on its own: opening a file loads it paused (metadata only),
  and only pressing play begins it. A track that *you* played through to its end continues
  to the next one in the folder.
- Text, JSON, logs and scripts open in a pre block instead of downloading.
- **Play straight from the grid.** Every audio and video card has a play button: it swaps the
  thumbnail for a real player and starts on your tap, with no viewer round-trip. Only one
  player runs at a time, and it survives filter/sort changes (the same element is reattached,
  not restarted). A folder of 23 clips is 23 taps, not 23 page opens.
- **Share or download any file.** Each card carries `⤢` — a standalone page (`/view/<path>`)
  with one player, a download button and a link back to its folder; that URL is the thing to
  send someone. And `⤓` downloads the file (`/raw/<path>?download=1`).
- Everything else is `download`-able too; the URL of the current folder and open file is in
  the address bar (`#/project/thing?open=narration.mp3`), so you can paste a link
  into a note and come back to the exact frame.
- The back button — or the phone's back gesture — goes **up one folder** instead of leaving
  the page: one press closes an open player, the next goes up a level, and only at the top
  does the browser actually leave. It follows the folder you are in, so it does not matter
  whether you got there by clicking, by breadcrumb or by pasting a deep link.
- Upload from the browser: drag files anywhere on the page (or press `u`) and they land in
  the folder you are looking at, with a progress bar. Conflicts get a `-1` suffix instead of
  overwriting anything.
- Upload from a script or an agent: `PUT /api/upload/<dir>/<name>` streams a bare body
  straight to disk; `POST /api/upload?path=<dir>` takes multipart. Every response carries the
  stored `path`, `size` and `sha256`, so a transfer can be verified instead of assumed.
- Delete from the browser: the trash button on any card asks first, naming the exact path —
  for a folder it warns that everything inside goes too. Scripts use
  `DELETE /api/delete?path=<rel>&confirm=1` (folders add `recursive=1`). Permanent, no trash,
  no undo.
- Rename, move and copy from the browser: each card's `⋯` menu offers all three. Rename opens a
  prompt with the current name and the stem preselected, so the extension is not lost by
  accident; move and copy open a folder picker you can click through, starting where the item
  lives, with the button dead when the choice is impossible (moving a folder into itself, or
  into the folder it is already in). Nothing is ever overwritten — a clash lands as `name-1.ext`
  and the toast says where it went.
- The same operations from a script: `POST /api/rename`, `/api/move`, `/api/copy`, all taking
  `path` and `to` (`to` may be a bare name or a path), all answering
  `{from, to, type, size}`. Copy is byte-for-byte and capped by the upload limit; a failed copy
  leaves nothing behind.
- `onconflict=fail` is the default for uploads: an existing artifact is never replaced unless
  the caller explicitly asks for `onconflict=overwrite`.

## Layout it expects

```
artifacts/
└── <project>/
    └── <thing>/
        ├── audio…  video…  images…
        └── <subfolders are browsed the same way>
```

Nothing is special-cased: any tree works, which is what makes it usable across projects
rather than being tied to one pipeline.

## Install (per user, no root)

```bash
./install.sh                 # builds with /usr/local/go, installs to ~/.local/bin, enables the unit
ARTIFACT_ROOT=~/artifacts ./install.sh
```

Or by hand:

```bash
go build -trimpath -ldflags "-s -w" -o ~/.local/bin/artifact-server .
mkdir -p ~/.config/systemd/user
cp packaging/artifact-server.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now artifact-server
```

`loginctl show-user "$USER" -p Linger` must say `Linger=yes` for the service to start at
boot without a logged-in session. Enable it if your account does not have it yet.

## HTTP API

| route | meaning |
|---|---|
| `GET /` `/:dir` | the UI (embedded) |
| `GET /api/list?path=<rel>` | JSON: `{path, parent, root, entries[], counts{}}` |
| `GET /api/health` | `{ok, root, time, version, writable, max_upload}` |
| `PUT /api/upload/<rel>` | store a raw request body at that path → `{path, size, sha256, replaced}` |
| `POST /api/upload?path=<dir>` | multipart upload, one file per part → `{path, uploaded[], errors[]}` |
| `POST /api/mkdir?path=<dir>` | create a folder (and parents); idempotent |
| `POST /api/rename?path=<rel>&to=<rel>` | rename in place → `{from, to, type, size}`; never overwrites |
| `POST /api/move?path=<rel>&to=<rel>` | move a file/folder; same `to` rules as rename |
| `POST /api/copy?path=<rel>&to=<rel>` | copy a file or a whole folder tree |
| `DELETE /api/delete?path=<rel>&confirm=1` | delete a file permanently; folders need `recursive=1` |
| `GET /docs` | the full contract as markdown — hand this URL to another agent |
| `GET /api/docs` | the same contract as JSON (endpoints, status codes, path rules, examples) |
| `GET /raw/<rel>` | the file, `Accept-Ranges`, `inline`, correct `Content-Type`; `?download=1` forces a download |
| `GET /view/<rel>` | standalone HTML page for one file: player, download, link back to its folder |

Paths are normalised and confined to the root; `..` and absolute paths are rejected before
touching the filesystem. Uploads take `onconflict=fail|overwrite|rename` (default `fail`),
are written to a hidden temp file and renamed into place, so a reader never sees a partial
file. Dot-segments are refused because the listing hides them.

## Uploads

```bash
# one file, streamed
curl -T ./narration.mp3 http://host:8089/api/upload/proj/thing/v1/narration.mp3

# several files, multipart
curl -F file=@a.png -F file=@b.png 'http://host:8089/api/upload?path=proj/thing/v1'

# what happened
curl -s 'http://host:8089/api/list?path=proj/thing/v1'
curl -sI 'http://host:8089/raw/proj/thing/v1/narration.mp3'
```

Writes can be turned off entirely with `-read-only` (or `ARTIFACT_READ_ONLY=1 ./install.sh`),
and are capped at `-max-upload` bytes per request (default 8 GiB, `0` = unlimited). The unit
uses `ProtectSystem=strict` + `ReadWritePaths` on the root, so even a bug in the upload path
cannot write outside the store.

## Notes

- Bound to `0.0.0.0:8089` by default; open the port in your firewall if it blocks it.
- Writes mean the store can be filled up. It is not deduplicated and not backed up; watch
  free space and back up anything that cannot be regenerated.
- There is **no authentication**. It is a LAN/tailnet tool that serves your own media; put
  it behind a reverse proxy that terminates auth before exposing it anywhere else.
- Headless Chrome cannot decode `<audio>`/`<video>` (no media pipeline), so an automated
  browser check will show `readyState 0` even when the server is correct. Verify streaming
  with `ffprobe http://host:8089/raw/<path>` instead.
