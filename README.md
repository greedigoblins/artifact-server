# artifact-server

A browser **and** upload target for a directory of generated files — audio, video, images,
text — served over HTTP with `Range` support so media seeks properly.

Generators are expensive and non-deterministic. Re-running one just to *look* at what it
produced is a waste, and a re-run is not the artifact you approved. So the originals live in
one directory and this puts a browser on them: one static Go binary, no dependencies, no build
step for the UI (it is embedded in the binary).

```
artifact-server -root ~/artifacts -addr 0.0.0.0:8089
```

## What you get

- A folder tree under the root, browsable with breadcrumbs, filter and sort (name / newest /
  largest / kind), as a grid or a list.
- Click an image → full-size viewer with ← / → through the folder. Click audio or video →
  an HTML5 player with a playlist position (`3 / 12`) and keyboard prev/next. Playback never
  starts on its own: opening a file loads it paused (metadata only) and only pressing play
  begins it. A track *you* played to its end continues into the next one in the folder.
- Text, JSON, logs and scripts open in a `<pre>` block instead of downloading.
- **Play straight from the grid.** Every audio and video card has a play button that swaps the
  thumbnail for a real player and starts on your tap, with no viewer round-trip. Only one
  player runs at a time, and it survives filter/sort changes (the same element is reattached,
  not restarted) — so a folder of 23 clips is 23 taps, not 23 page opens.
- **Share or download any file.** Each card carries `⤢`, a standalone page (`/view/<path>`)
  with one player, a download button and a link back to its folder — that URL is the thing to
  send someone. And `⤓` downloads the file (`/raw/<path>?download=1`).
- The URL of the current folder and open file is in the address bar
  (`#/project/thing/v1?open=narration.mp3`), so a link can be pasted into a note and come back
  to the exact frame.
- The back button — or a phone's back gesture — goes **up one folder** instead of leaving the
  page: one press closes an open player, the next goes up a level, and only at the top does the
  browser actually leave. It follows the folder you are in, so it does not matter whether you
  arrived by click, by breadcrumb or by pasting a deep link.
- Upload from the browser: drag files anywhere on the page (or press `u`) and they land in the
  folder you are looking at, with a progress bar. Conflicts get a `-1` suffix instead of
  overwriting anything.
- Upload from a script: `PUT /api/upload/<dir>/<name>` streams a bare body straight to disk;
  `POST /api/upload?path=<dir>` takes multipart. Every response carries the stored `path`,
  `size` and `sha256`, so a transfer can be verified instead of assumed.
- Delete from the browser: the trash button on any card asks first and names the exact path —
  for a folder it warns that everything inside goes too. Scripts use
  `DELETE /api/delete?path=<rel>&confirm=1` (folders add `recursive=1`). Permanent: no trash,
  no undo.
- Each card's `⋯` menu: **copy path** (the exact relative path this server knows the item by,
  ready to paste into `curl` or another agent), plus rename, move and copy. It is a popover
  anchored to the button, so it works the same in grid and list view. Rename opens a prompt
  with the current name and the stem preselected, so the extension is not lost by accident;
  move and copy open a folder picker you click through, starting where the item lives, with the
  button dead when the choice is impossible (a folder into itself, or into the folder it is
  already in). Nothing is ever overwritten — a clash lands as `name-1.ext` and the toast says
  where it went.
- The open file in the viewer has a **copy path** button next to `open page` and `download`.
  Copying has to work over plain HTTP, where `navigator.clipboard` is unavailable, so it falls
  back to a hidden textarea and `execCommand("copy")`; if the browser refuses, the toast shows
  the path so it can still be selected by hand.
- The same operations from a script: `POST /api/rename`, `/api/move`, `/api/copy`, all taking
  `path` and `to` (`to` may be a bare name or a path), all answering `{from, to, type, size}`.
  Copy is byte-for-byte and capped by the upload limit; a failed copy leaves nothing behind.
- `onconflict=fail` is the default for uploads: an existing artifact is never replaced unless
  the caller explicitly asks for `onconflict=overwrite`.

## Layout it expects

```
artifacts/
└── <project>/
    └── <thing>/
        ├── audio…  video…  images…  text…
        └── <subfolders are browsed the same way>
```

Nothing is special-cased: any tree works, which is what makes it usable across projects rather
than tied to one pipeline.

## Install (per user, no root)

### From a release package (no Go toolchain needed)

Replace `<version>` and `<arch>` (`amd64`, `arm64`, `armv7`) with what you want:

```bash
base=https://github.com/greedigoblins/artifact-server/releases/latest/download
pkg=artifact-server_<version>_linux_<arch>.tar.gz
curl -LO "$base/$pkg" && curl -LO "$base/$pkg.sha256"
sha256sum -c "$pkg.sha256"
tar -xzf "$pkg" && cd "${pkg%.tar.gz}"
./install.sh                 # installs the prebuilt binary + unit, enables and starts it
```

`install.sh` picks up the binary sitting next to it, so a tarball needs no Go. The defaults are
overridden with environment variables:

```bash
ARTIFACT_ROOT=~/artifacts ARTIFACT_ADDR=0.0.0.0:8089 ./install.sh
ARTIFACT_READ_ONLY=1 ./install.sh          # browse-only: every write returns 403
```

### From a checkout

```bash
./install.sh                 # builds with $GO or `go` from PATH, installs to ~/.local/bin
```

### Or by hand

```bash
go build -trimpath -ldflags "-s -w" -o ~/.local/bin/artifact-server .
mkdir -p ~/.config/systemd/user
sed -e "s|@ROOT@|$HOME/artifacts|g" -e "s|@ADDR@|0.0.0.0:8089|g" \
    -e "s|@BIN@|$HOME/.local/bin/artifact-server|g" -e "s|@FLAGS@||g" \
    packaging/artifact-server.service > ~/.config/systemd/user/artifact-server.service
systemctl --user daemon-reload
systemctl --user enable --now artifact-server
```

`packaging/artifact-server.service` is the unit, with four placeholders: `@ROOT@`, `@ADDR@`,
`@BIN@` and `@FLAGS@` (`-read-only`, or empty). It runs as a **systemd user unit**, so nothing
needs root: `install.sh` installs to `~/.local/bin` and enables the service in your own session.
`Linger=yes` is what makes it start at boot without a login:

```bash
loginctl show-user "$USER" -p Linger        # Linger=yes
loginctl enable-linger "$USER"              # if it says no
```

The unit sandboxes the process: `ProtectSystem=strict` makes the whole filesystem read-only and
`ReadWritePaths=@ROOT@` re-opens exactly the store, so a bug in the upload path cannot write
anywhere else. `NoNewPrivileges` and `PrivateTmp` are on as well.

```bash
systemctl --user status artifact-server
journalctl --user -u artifact-server -n 50 --no-pager
systemctl --user restart artifact-server
```

## Releases and packages

`.github/workflows/release.yml` builds Linux-only packages and attaches them to a GitHub
release. Push a tag:

```bash
git tag v1.2.0 && git push origin v1.2.0
```

For each of `amd64`, `arm64` and `armv7` it builds a static binary (`CGO_ENABLED=0`,
`-trimpath -ldflags "-s -w -X main.version=<tag>"`), compresses it with **UPX** (`upx --best`,
~9.4 MB → ~3.3 MB, about 35 % of the original), smoke-tests the packed binary (health, version
string, upload, read-back), and ships:

```
artifact-server_<version>_linux_<arch>.tar.gz
artifact-server_<version>_linux_<arch>.tar.gz.sha256
SHA256SUMS
```

Each tarball holds `artifact-server`, `artifact-server.service`, `install.sh`, `README.md` and
`docs.md` — enough to install on a machine with no Go toolchain.

Running the workflow by hand (**Actions → release → Run workflow**) produces the same packages
as build artifacts without cutting a release, and takes an optional version input.

Two things to know about UPX: a packed binary is still a normal static ELF and runs unchanged
(the workflow's smoke test exists to prove it), but `upx -d` is needed before `gdb`/`strace`
behave, and some antivirus heuristics dislike packed executables. If reproducible debugging
matters more than download size, delete the `Compress with UPX` step.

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
| `GET /raw/<rel>` | the file, `Accept-Ranges`, `inline`, correct `Content-Type`; `?download=1` forces a download |
| `GET /view/<rel>` | standalone HTML page for one file: player, download, link back to its folder |
| `GET /docs` | the full contract as markdown — hand this URL to another agent |
| `GET /api/docs` | the same contract as JSON (endpoints, status codes, path rules, examples) |

Paths are normalised and confined to the root; `..` and absolute paths are rejected before
touching the filesystem. Uploads take `onconflict=fail|overwrite|rename` (default `fail`), and
are written to a hidden temp file and renamed into place, so a reader never sees a partial
file. Dot-segments are refused because the listing hides them.

```bash
# one file, streamed
curl -T ./narration.mp3 http://host:8089/api/upload/project/thing/v1/narration.mp3

# several files, multipart
curl -F file=@a.png -F file=@b.png 'http://host:8089/api/upload?path=project/thing/v1'

# what happened
curl -s 'http://host:8089/api/list?path=project/thing/v1'
curl -sI 'http://host:8089/raw/project/thing/v1/narration.mp3'
```

Writes can be turned off entirely with `-read-only` (or `ARTIFACT_READ_ONLY=1 ./install.sh`) and
are capped at `-max-upload` bytes per request (default 8 GiB, `0` = unlimited). The unit uses
`ProtectSystem=strict` + `ReadWritePaths` on the root, so even a bug in the upload path cannot
write outside the store.

## Operational notes

- Listens on `0.0.0.0:8089` by default. Put it on a trusted network (LAN, VPN, tailnet) or
  behind a reverse proxy; open the port in your firewall if your distribution blocks it.
- **There is no authentication.** Anyone who can reach the port can read, upload, move and
  delete. Treat it as a personal-network tool, not a public one.
- Writes mean the store can be filled up. It is not deduplicated and not backed up: watch free
  space, and keep copies of anything that cannot be regenerated.
- A headless browser cannot decode `<audio>`/`<video>` (no media pipeline), so an automated
  check shows `readyState 0` even when the server is fine. Verify streaming with
  `ffprobe http://host:8089/raw/<path>` instead.
