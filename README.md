# artifact-server

A read-only browser for a directory of generated artifacts — audio, video, images, text —
served over HTTP with Range support so media seeks properly.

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
  HTML5 player with a playlist position (`3 / 12`), keyboard seek-prev/next between files,
  and auto-advance when an audio track ends.
- Text, JSON, logs and scripts open in a pre block instead of downloading.
- Everything is `download`-able; the URL of the current folder and open file is in the
  address bar (`#/project/thing?open=narration.mp3`), so you can paste a link into
  a note and come back to the exact frame.
- Read-only. There is no upload, rename or delete endpoint, and the unit runs with
  `ProtectSystem=strict` + `ReadOnlyPaths` on the root.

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
| `GET /api/health` | `{ok, root, time, version}` |
| `GET /raw/<rel>` | the file, `Accept-Ranges`, `inline`, correct `Content-Type` |

Paths are normalised and confined to the root; `..` and absolute paths are rejected before
touching the filesystem.

## Notes

- Bound to `0.0.0.0:8089` by default; open the port in your firewall if it blocks it.
- There is **no authentication**. It is a LAN/tailnet tool that serves your own media; put
  it behind a reverse proxy that terminates auth before exposing it anywhere else.
- Headless Chrome cannot decode `<audio>`/`<video>` (no media pipeline), so an automated
  browser check will show `readyState 0` even when the server is correct. Verify streaming
  with `ffprobe http://host:8089/raw/<path>` instead.
