// artifact-server is a read-only browser for a directory of generated artifacts:
// audio, video, images and whatever else a pipeline spits out.
//
// The point is to stop re-running expensive, non-deterministic generators just to
// look at (or listen to) their output again. One root directory, any tree under it,
// browsable and playable in a browser, surviving reboots as a systemd user unit.
//
//	artifact-server -root ~/artifacts -addr 0.0.0.0:8089
//
// Read-only by design for reads: nothing here can delete or overwrite an original unless
// the client explicitly asks for it. Writes exist only as (a) create-if-absent and
// (b) replace when the caller passes onconflict=overwrite. Anything else is a 409. The
// whole write surface is disabled by -read-only.
package main

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

//go:embed web
//go:embed docs.md
//go:embed view.html
var webFS embed.FS

// version is stamped at build time (-ldflags "-X main.version=…"), so a release binary reports
// the tag it came from rather than whatever was hardcoded here.
var version = "1.2.0-dev"

var (
	rootDir   string
	rootAbs   string
	addrFlag  string
	readOnly  bool
	maxUpload int64

	// docsTemplate is docs.md with {{PLACEHOLDER}} markers, filled in per request.
	docsTemplate string
	// viewTmpl is the standalone single-file page behind /view/<path>.
	viewTmpl *template.Template
)

var kindByExt = map[string]string{}

func init() {
	groups := map[string][]string{
		"image": {".jpg", ".jpeg", ".png", ".webp", ".gif", ".avif", ".bmp", ".tif", ".tiff", ".svg"},
		"audio": {".mp3", ".wav", ".m4a", ".aac", ".flac", ".ogg", ".opus", ".wma"},
		"video": {".mp4", ".webm", ".mkv", ".mov", ".m4v", ".avi", ".ogv"},
		"text":  {".txt", ".md", ".json", ".toml", ".yaml", ".yml", ".log", ".sh", ".py", ".go", ".html", ".css", ".js", ".csv", ".srt", ".vtt"},
		"doc":   {".pdf", ".epub"},
	}
	for kind, exts := range groups {
		for _, e := range exts {
			kindByExt[e] = kind
		}
	}
}

type Entry struct {
	Name  string `json:"name"`
	Path  string `json:"path"` // slash-separated, relative to root
	IsDir bool   `json:"is_dir"`
	Size  int64  `json:"size"`
	Mod   int64  `json:"mod"`  // unix seconds
	Kind  string `json:"kind"` // dir|image|audio|video|text|doc|other
	Ext   string `json:"ext"`
	Mime  string `json:"mime"`
}

type Listing struct {
	Path    string         `json:"path"`
	Parent  string         `json:"parent"`
	Root    string         `json:"root"`
	Entries []Entry        `json:"entries"`
	Counts  map[string]int `json:"counts"`
}

// cleanRel normalises a client-supplied path to a rooted, traversal-free relative
// path ("a/b/c"), or reports false if it escapes.
func cleanRel(p string) (string, bool) {
	p = strings.ReplaceAll(p, "\\", "/")
	p = path.Clean("/" + strings.TrimPrefix(p, "/"))[1:] // Clean("/x/../..") -> "/"
	if p == ".." || strings.HasPrefix(p, "../") {
		return "", false
	}
	return p, true
}

func absFor(rel string) (string, error) {
	abs := filepath.Join(rootAbs, filepath.FromSlash(rel))
	if abs != rootAbs && !strings.HasPrefix(abs, rootAbs+string(os.PathSeparator)) {
		return "", errors.New("path escapes root")
	}
	return abs, nil
}

func kindOf(name string, isDir bool) string {
	if isDir {
		return "dir"
	}
	if k, ok := kindByExt[strings.ToLower(filepath.Ext(name))]; ok {
		return k
	}
	return "other"
}

func listDir(rel string) (*Listing, error) {
	abs, err := absFor(rel)
	if err != nil {
		return nil, err
	}
	des, err := os.ReadDir(abs)
	if err != nil {
		return nil, err
	}
	out := &Listing{Path: rel, Root: filepath.Base(rootAbs), Counts: map[string]int{}}
	if rel != "" {
		out.Parent = path.Dir(rel)
		if out.Parent == "." {
			out.Parent = ""
		}
	}
	for _, de := range des {
		name := de.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		e := Entry{
			Name:  name,
			Path:  strings.TrimPrefix(rel+"/"+name, "/"),
			IsDir: de.IsDir(),
			Size:  info.Size(),
			Mod:   info.ModTime().Unix(),
		}
		e.Kind = kindOf(name, e.IsDir)
		e.Ext = strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")
		if !e.IsDir {
			e.Mime = mime.TypeByExtension(filepath.Ext(name))
		}
		out.Entries = append(out.Entries, e)
		out.Counts[e.Kind]++
	}
	sort.SliceStable(out.Entries, func(i, j int) bool {
		a, b := out.Entries[i], out.Entries[j]
		if a.IsDir != b.IsDir {
			return a.IsDir
		}
		return strings.ToLower(a.Name) < strings.ToLower(b.Name)
	})
	return out, nil
}

func apiList(w http.ResponseWriter, r *http.Request) {
	rel, ok := cleanRel(r.URL.Query().Get("path"))
	if !ok {
		http.Error(w, "bad path", http.StatusBadRequest)
		return
	}
	l, err := listDir(rel)
	if err != nil {
		if os.IsNotExist(err) {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if os.IsPermission(err) {
			http.Error(w, "permission denied", http.StatusForbidden)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(l)
}

// serveRaw streams a file with Range support so video and audio can be seeked.
func serveRaw(w http.ResponseWriter, r *http.Request) {
	rel, ok := cleanRel(strings.TrimPrefix(r.URL.Path, "/raw/"))
	if !ok || rel == "" {
		http.NotFound(w, r)
		return
	}
	abs, err := absFor(rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(abs)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		http.NotFound(w, r)
		return
	}
	if ct := mime.TypeByExtension(filepath.Ext(abs)); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if kindOf(abs, false) == "text" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	// ?download=1 is what the UI's download button points at: the same bytes, but the browser
	// saves them instead of trying to render them.
	if r.URL.Query().Has("download") {
		w.Header().Set("Content-Disposition", downloadDisposition(st.Name()))
	} else {
		w.Header().Set("Content-Disposition", "inline")
	}
	w.Header().Set("Cache-Control", "private, max-age=3600")
	http.ServeContent(w, r, st.Name(), st.ModTime(), f)
}

// escapePath escapes a slash-separated relative path segment by segment, so the slashes
// survive as path separators.
func escapePath(rel string) string {
	parts := strings.Split(rel, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// downloadDisposition builds a Content-Disposition that survives non-ASCII filenames.
func downloadDisposition(name string) string {
	if ascii := func(s string) bool {
		for _, r := range s {
			if r < 0x20 || r > 0x7e {
				return false
			}
		}
		return true
	}(name); ascii {
		return fmt.Sprintf("attachment; filename=%q", name)
	}
	return fmt.Sprintf("attachment; filename=%q; filename*=UTF-8''%s", "download"+filepath.Ext(name), url.PathEscape(name))
}

// serveView is the standalone page a file can be shared as: one player, a download button and
// a way back into the browser. It is plain HTML, so the link works for anyone given the URL.
func serveView(w http.ResponseWriter, r *http.Request) {
	rel, ok := cleanRel(strings.TrimPrefix(r.URL.Path, "/view/"))
	if !ok || rel == "" {
		http.NotFound(w, r)
		return
	}
	abs, err := absFor(rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	st, err := os.Stat(abs)
	if err != nil || st.IsDir() {
		http.NotFound(w, r)
		return
	}
	dir := path.Dir(rel)
	if dir == "." {
		dir = ""
	}
	src := "/raw/" + escapePath(rel)
	data := struct {
		Name, Path, Kind, Size, Mod, Mime string
		Src, Download, AppURL, Base, Root string
	}{
		Name:     path.Base(rel),
		Path:     rel,
		Kind:     kindOf(rel, false),
		Size:     humanBytes(st.Size()),
		Mod:      st.ModTime().Format("2 Jan 2006 15:04"),
		Mime:     mime.TypeByExtension(filepath.Ext(rel)),
		Src:      src,
		Download: src + "?download=1",
		AppURL:   baseURL(r) + "/#/" + escapePath(dir),
		Base:     baseURL(r),
		Root:     filepath.Base(rootAbs),
	}
	// Render into a buffer first: a template error must not ship half a page.
	var buf bytes.Buffer
	if err := viewTmpl.Execute(&buf, data); err != nil {
		log.Printf("view %s: %v", rel, err)
		http.Error(w, "cannot render this file", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(buf.Bytes())
}

// apiHealth is what the UI polls to show a liveness dot.
func apiHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"ok":         true,
		"root":       rootAbs,
		"time":       time.Now().Format(time.RFC3339),
		"version":    version,
		"writable":   !readOnly,
		"max_upload": maxUpload,
	})
}

// ---------- writes ----------
//
// Two shapes, one destination model:
//
//	PUT /api/upload/<dir>/<name>      raw request body, streamed straight to disk
//	POST /api/upload?path=<dir>       multipart/form-data, every file part is stored
//
// Both take onconflict=fail|overwrite|rename (default fail).

type conflictMode string

const (
	conflictFail      conflictMode = "fail"
	conflictOverwrite conflictMode = "overwrite"
	conflictRename    conflictMode = "rename"
)

var errExists = errors.New("destination exists")

type UploadResult struct {
	Path      string `json:"path"`
	Size      int64  `json:"size"`
	SHA256    string `json:"sha256"`
	Replaced  bool   `json:"replaced"`
	RenamedTo string `json:"renamed_to,omitempty"`
}

type partError struct {
	Name  string `json:"name"`
	Error string `json:"error"`
}

func modeFrom(r *http.Request) (conflictMode, error) {
	switch v := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("onconflict"))); v {
	case "", "fail", "error":
		return conflictFail, nil
	case "overwrite", "replace":
		return conflictOverwrite, nil
	case "rename", "keep-both":
		return conflictRename, nil
	default:
		return "", fmt.Errorf("unknown onconflict=%q (use fail, overwrite or rename)", v)
	}
}

// validateRel rejects anything the browser cannot show or that would escape the root.
// Hidden segments are refused because the listing skips them, so an agent that uploaded
// one would never see it again.
func validateRel(rel string) error {
	if rel == "" {
		return errors.New("empty path")
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("bad path segment in %q", rel)
		}
		if strings.HasPrefix(seg, ".") {
			return fmt.Errorf("segment %q starts with a dot; hidden files are not served", seg)
		}
		if len(seg) > 255 {
			return fmt.Errorf("segment %q is too long", seg)
		}
		for _, c := range seg {
			if c < 0x20 || c == 0x7f {
				return errors.New("control characters in path")
			}
		}
	}
	return nil
}

// safeName reduces a client-supplied filename to one path segment.
func safeName(name string) (string, error) {
	name = path.Base(strings.ReplaceAll(name, "\\", "/"))
	if err := validateRel(name); err != nil {
		return "", err
	}
	return name, nil
}

// uniqueRel suffixes -1, -2 … before the extension until nothing is in the way.
func uniqueRel(rel string) (string, error) {
	ext := path.Ext(rel)
	stem := strings.TrimSuffix(rel, ext)
	for i := 1; i < 10000; i++ {
		cand := fmt.Sprintf("%s-%d%s", stem, i, ext)
		abs, err := absFor(cand)
		if err != nil {
			return "", err
		}
		if _, err := os.Stat(abs); os.IsNotExist(err) {
			return cand, nil
		}
	}
	return "", errors.New("cannot find a free name")
}

// store streams body to rel atomically: a hidden temp file in the destination directory,
// fsync, rename. A half-finished upload never appears in a listing, and a crash leaves at
// most one hidden .upload-* file behind.
func store(rel string, body io.Reader, mode conflictMode) (UploadResult, error) {
	res := UploadResult{Path: rel}
	abs, err := absFor(rel)
	if err != nil {
		return res, err
	}
	if st, err := os.Stat(abs); err == nil {
		if st.IsDir() {
			return res, fmt.Errorf("%s is a folder, not a file", rel)
		}
		switch mode {
		case conflictOverwrite:
			res.Replaced = true
		case conflictRename:
			newRel, err := uniqueRel(rel)
			if err != nil {
				return res, err
			}
			res.RenamedTo, rel, res.Path = newRel, newRel, newRel
			if abs, err = absFor(rel); err != nil {
				return res, err
			}
		default:
			return res, errExists
		}
	}
	dir := filepath.Dir(abs)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return res, err
	}
	tmp, err := os.CreateTemp(dir, ".upload-*")
	if err != nil {
		return res, err
	}
	tmpName := tmp.Name()
	fail := func(err error) (UploadResult, error) {
		tmp.Close()
		os.Remove(tmpName)
		return res, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), body)
	if err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return res, err
	}
	if err := os.Chmod(tmpName, 0o644); err != nil {
		os.Remove(tmpName)
		return res, err
	}
	if err := os.Rename(tmpName, abs); err != nil {
		os.Remove(tmpName)
		return res, err
	}
	res.Size = n
	res.SHA256 = fmt.Sprintf("%x", h.Sum(nil))
	return res, nil
}

func statusFor(err error) int {
	var mbe *http.MaxBytesError
	switch {
	case errors.Is(err, errExists):
		return http.StatusConflict
	case errors.Is(err, os.ErrPermission):
		return http.StatusForbidden
	case errors.As(err, &mbe):
		return http.StatusRequestEntityTooLarge
	}
	return http.StatusBadRequest
}

func writeErr(w http.ResponseWriter, err error, code int) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

// capBody enforces -max-upload, failing fast when the length is already known.
func capBody(w http.ResponseWriter, r *http.Request) error {
	if maxUpload <= 0 {
		return nil
	}
	if r.ContentLength > maxUpload {
		return fmt.Errorf("body is %d bytes, limit is %d", r.ContentLength, maxUpload)
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxUpload)
	return nil
}

// apiUpload serves both upload shapes.
func apiUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		writeErr(w, errors.New("use PUT /api/upload/<dir>/<name> with a raw body, or POST /api/upload?path=<dir> with multipart/form-data"), http.StatusMethodNotAllowed)
		return
	}
	if readOnly {
		writeErr(w, errors.New("uploads are disabled: server is running with -read-only"), http.StatusForbidden)
		return
	}
	mode, err := modeFrom(r)
	if err != nil {
		writeErr(w, err, http.StatusBadRequest)
		return
	}
	if err := capBody(w, r); err != nil {
		writeErr(w, err, http.StatusRequestEntityTooLarge)
		return
	}
	if r.Method == http.MethodPut {
		uploadRaw(w, r, mode)
		return
	}
	uploadMultipart(w, r, mode)
}

// uploadRaw stores the request body at one exact path.
func uploadRaw(w http.ResponseWriter, r *http.Request, mode conflictMode) {
	q := r.URL.Query()
	var rel string
	rest := strings.TrimPrefix(r.URL.Path, "/api/upload")
	if strings.Trim(rest, "/") != "" {
		clean, ok := cleanRel(strings.TrimPrefix(rest, "/"))
		if !ok {
			writeErr(w, errors.New("path escapes the root"), http.StatusBadRequest)
			return
		}
		rel = clean
	} else {
		dir, ok := cleanRel(q.Get("path"))
		name, nerr := safeName(q.Get("name"))
		if !ok || nerr != nil || q.Get("path") == "" && q.Get("name") == "" {
			writeErr(w, errors.New("path required: PUT /api/upload/<dir>/<name>, or ?path=<dir>&name=<file>"), http.StatusBadRequest)
			return
		}
		rel = path.Join(dir, name)
	}
	if err := validateRel(rel); err != nil {
		writeErr(w, err, http.StatusBadRequest)
		return
	}
	res, err := store(rel, r.Body, mode)
	if err != nil {
		code := statusFor(err)
		msg := err.Error()
		if errors.Is(err, errExists) {
			msg = fmt.Sprintf("%s already exists; pass onconflict=overwrite or onconflict=rename", rel)
		}
		writeErr(w, errors.New(msg), code)
		return
	}
	log.Printf("upload %s %d bytes %s", res.Path, res.Size, res.SHA256)
	writeJSON(w, http.StatusCreated, res)
}

// uploadMultipart stores every file part under ?path=<dir>, keeping the client's names.
func uploadMultipart(w http.ResponseWriter, r *http.Request, mode conflictMode) {
	if r.Method != http.MethodPost {
		writeErr(w, errors.New("raw uploads use PUT; multipart uploads use POST"), http.StatusMethodNotAllowed)
		return
	}
	dir, ok := cleanRel(r.URL.Query().Get("path"))
	if !ok {
		writeErr(w, errors.New("path escapes the root"), http.StatusBadRequest)
		return
	}
	if dir != "" {
		if err := validateRel(dir); err != nil {
			writeErr(w, err, http.StatusBadRequest)
			return
		}
	}
	mr, err := r.MultipartReader()
	if err != nil {
		writeErr(w, errors.New("expected multipart/form-data; give a bare body to PUT /api/upload/<path> instead"), http.StatusBadRequest)
		return
	}
	out := struct {
		Path     string         `json:"path"`
		Uploaded []UploadResult `json:"uploaded"`
		Errors   []partError    `json:"errors"`
	}{Path: dir, Uploaded: []UploadResult{}, Errors: []partError{}}
	var firstErr error
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			break
		}
		name := part.FileName()
		if name == "" { // ordinary form field, nothing to store
			part.Close()
			continue
		}
		clean, nerr := safeName(name)
		if nerr != nil {
			out.Errors = append(out.Errors, partError{name, nerr.Error()})
			part.Close()
			continue
		}
		rel := path.Join(dir, clean)
		if verr := validateRel(rel); verr != nil {
			out.Errors = append(out.Errors, partError{name, verr.Error()})
			part.Close()
			continue
		}
		res, serr := store(rel, part, mode)
		part.Close()
		if serr != nil {
			if firstErr == nil {
				firstErr = serr
			}
			out.Errors = append(out.Errors, partError{name, serr.Error()})
			continue
		}
		log.Printf("upload %s %d bytes %s", res.Path, res.Size, res.SHA256)
		out.Uploaded = append(out.Uploaded, res)
	}
	switch {
	case len(out.Uploaded) > 0:
		writeJSON(w, http.StatusCreated, out)
	case firstErr != nil:
		writeErr(w, fmt.Errorf("%v (%d others failed)", firstErr, len(out.Errors)), statusFor(firstErr))
	case len(out.Errors) > 0:
		writeJSON(w, http.StatusBadRequest, out)
	default:
		writeErr(w, errors.New("multipart body contained no file parts"), http.StatusBadRequest)
	}
}

// apiMkdir creates (or confirms) a folder so an agent can stage into it.
func apiMkdir(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErr(w, errors.New("use POST"), http.StatusMethodNotAllowed)
		return
	}
	if readOnly {
		writeErr(w, errors.New("writes are disabled: server is running with -read-only"), http.StatusForbidden)
		return
	}
	rel, ok := cleanRel(r.URL.Query().Get("path"))
	if !ok {
		writeErr(w, errors.New("path escapes the root"), http.StatusBadRequest)
		return
	}
	if err := validateRel(rel); err != nil {
		writeErr(w, err, http.StatusBadRequest)
		return
	}
	abs, err := absFor(rel)
	if err != nil {
		writeErr(w, err, http.StatusBadRequest)
		return
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		writeErr(w, err, statusFor(err))
		return
	}
	log.Printf("mkdir %s", rel)
	writeJSON(w, http.StatusCreated, map[string]string{"created": rel})
}

// apiDelete removes a file, or a folder with recursive=1. Two locks, because there is no auth
// and no undo: the method must be DELETE (not a link a browser can follow) and confirm must be
// present (not something a stray script sends by accident).
func apiDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeErr(w, errors.New("use DELETE"), http.StatusMethodNotAllowed)
		return
	}
	if readOnly {
		writeErr(w, errors.New("deletes are disabled: server is running with -read-only"), http.StatusForbidden)
		return
	}
	q := r.URL.Query()
	if !q.Has("confirm") {
		writeErr(w, errors.New("confirmation required: repeat the request with confirm=1"), http.StatusBadRequest)
		return
	}
	rel, ok := cleanRel(q.Get("path"))
	if !ok || rel == "" {
		writeErr(w, errors.New("path required: DELETE /api/delete?path=<rel>&confirm=1"), http.StatusBadRequest)
		return
	}
	if err := validateRel(rel); err != nil {
		writeErr(w, err, http.StatusBadRequest)
		return
	}
	abs, err := absFor(rel)
	if err != nil {
		writeErr(w, err, http.StatusBadRequest)
		return
	}
	st, err := os.Lstat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			writeErr(w, fmt.Errorf("%s does not exist", rel), http.StatusNotFound)
			return
		}
		writeErr(w, err, statusFor(err))
		return
	}
	kind := "file"
	if st.IsDir() {
		kind = "folder"
		if !q.Has("recursive") {
			writeErr(w, fmt.Errorf("%s is a folder; repeat with recursive=1 to remove it and everything inside", rel), http.StatusConflict)
			return
		}
		if err := os.RemoveAll(abs); err != nil {
			writeErr(w, err, statusFor(err))
			return
		}
	} else if err := os.Remove(abs); err != nil {
		writeErr(w, err, statusFor(err))
		return
	}
	log.Printf("delete %s (%s, %d bytes)", rel, kind, st.Size())
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted": rel,
		"type":    kind,
		"size":    st.Size(),
	})
}

// transfer is a validated source -> destination pair: rename, move and copy differ only in the
// call that finally consumes it.
type transfer struct {
	From, To       string
	FromAbs, ToAbs string
	Info           fs.FileInfo
}

// prepareTransfer validates both sides and the destination's parent, so the three callers
// cannot disagree about what a given failure means.
func prepareTransfer(fromRel, toRel string, mode conflictMode) (*transfer, int, error) {
	if fromRel == "" || toRel == "" {
		return nil, http.StatusBadRequest, errors.New("path and to are required")
	}
	if fromRel == toRel {
		return nil, http.StatusBadRequest, errors.New("source and destination are the same path")
	}
	if err := validateRel(fromRel); err != nil {
		return nil, http.StatusBadRequest, err
	}
	if err := validateRel(toRel); err != nil {
		return nil, http.StatusBadRequest, err
	}
	fromAbs, err := absFor(fromRel)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	toAbs, err := absFor(toRel)
	if err != nil {
		return nil, http.StatusBadRequest, err
	}
	st, err := os.Lstat(fromAbs)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, http.StatusNotFound, fmt.Errorf("%s does not exist", fromRel)
		}
		return nil, statusFor(err), err
	}
	if _, err := os.Lstat(toAbs); err == nil {
		if mode != conflictRename {
			return nil, http.StatusConflict, fmt.Errorf("%s already exists; pass onconflict=rename to keep both, or pick another name", toRel)
		}
		if toRel, err = uniqueRel(toRel); err != nil {
			return nil, http.StatusConflict, err
		}
		if toAbs, err = absFor(toRel); err != nil {
			return nil, http.StatusBadRequest, err
		}
	}
	if st.IsDir() && strings.HasPrefix(toAbs, fromAbs+string(os.PathSeparator)) {
		return nil, http.StatusBadRequest, errors.New("cannot move a folder inside itself")
	}
	if dst, err := os.Stat(filepath.Dir(toAbs)); err != nil || !dst.IsDir() {
		return nil, http.StatusConflict, fmt.Errorf("destination folder %s does not exist", path.Dir(toRel))
	}
	return &transfer{From: fromRel, To: toRel, FromAbs: fromAbs, ToAbs: toAbs, Info: st}, 0, nil
}

// coerceToPath fills in a bare name so `to=narration.mp3` means "in the same folder".
func coerceToPath(fromRel, toRel string) string {
	if toRel != "" && !strings.Contains(toRel, "/") {
		if dir := path.Dir(fromRel); dir != "." {
			return dir + "/" + toRel
		}
	}
	return toRel
}

// transferEndpoint is rename/move/copy: same validation, same response, one different call.
func transferEndpoint(w http.ResponseWriter, r *http.Request, verb string, apply func(*transfer) error) {
	if r.Method != http.MethodPost {
		writeErr(w, errors.New("use POST"), http.StatusMethodNotAllowed)
		return
	}
	if readOnly {
		writeErr(w, fmt.Errorf("%ss are disabled: server is running with -read-only", verb), http.StatusForbidden)
		return
	}
	mode, err := modeFrom(r)
	if err != nil {
		writeErr(w, err, http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	from, okFrom := cleanRel(q.Get("path"))
	to, okTo := cleanRel(coerceToPath(from, q.Get("to")))
	if !okFrom || !okTo {
		writeErr(w, errors.New("path and to are required: POST /api/"+verb+"?path=<rel>&to=<rel>"), http.StatusBadRequest)
		return
	}
	t, code, err := prepareTransfer(from, to, mode)
	if err != nil {
		writeErr(w, err, code)
		return
	}
	if err := apply(t); err != nil {
		writeErr(w, err, statusFor(err))
		return
	}
	kind := "file"
	if t.Info.IsDir() {
		kind = "folder"
	}
	log.Printf("%s %s -> %s", verb, t.From, t.To)
	writeJSON(w, http.StatusOK, map[string]any{
		"from": t.From,
		"to":   t.To,
		"type": kind,
		"size": t.Info.Size(),
	})
}

func apiRename(w http.ResponseWriter, r *http.Request) {
	transferEndpoint(w, r, "rename", func(t *transfer) error { return os.Rename(t.FromAbs, t.ToAbs) })
}

// apiMove is rename across folders: the same os.Rename, made explicit so a caller does not have
// to know that rename takes a path.
func apiMove(w http.ResponseWriter, r *http.Request) {
	transferEndpoint(w, r, "move", func(t *transfer) error { return os.Rename(t.FromAbs, t.ToAbs) })
}

func apiCopy(w http.ResponseWriter, r *http.Request) {
	transferEndpoint(w, r, "copy", func(t *transfer) error {
		_, err := copyTree(t.FromAbs, t.ToAbs, t.Info)
		return err
	})
}

// copyTree copies a file, or a whole folder. A half-finished copy is removed rather than left
// in the listing, and the total is held to -max-upload so a folder copy cannot quietly fill the
// disk.
func copyTree(src, dst string, st fs.FileInfo) (int64, error) {
	if !st.IsDir() {
		return copyFile(src, dst, st)
	}
	var total int64
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if maxUpload > 0 && total+info.Size() > maxUpload {
			return fmt.Errorf("copy is larger than the %s limit; copy the folder in pieces", humanBytes(maxUpload))
		}
		n, err := copyFile(p, target, info)
		total += n
		return err
	})
	if err != nil {
		os.RemoveAll(dst) // nothing half-written may survive a failure
		return 0, err
	}
	return total, nil
}

// copyFile writes through a hidden temp file and renames it into place, keeping the source's
// permission bits so a copy of an executable stays executable.
func copyFile(src, dst string, st fs.FileInfo) (int64, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".copy-*")
	if err != nil {
		return 0, err
	}
	tmpName := tmp.Name()
	drop := func(err error) (int64, error) {
		tmp.Close()
		os.Remove(tmpName)
		return 0, err
	}
	n, err := io.Copy(tmp, in)
	if err != nil {
		return drop(err)
	}
	if err := tmp.Sync(); err != nil {
		return drop(err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return 0, err
	}
	perm := st.Mode().Perm()
	if perm == 0 {
		perm = 0o644
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		os.Remove(tmpName)
		return 0, err
	}
	if err := os.Rename(tmpName, dst); err != nil {
		os.Remove(tmpName)
		return 0, err
	}
	return n, nil
}

// ---------- docs ----------

func baseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// apiDocs is the machine-readable contract: hand an agent this URL and it needs nothing else.
func apiDocs(w http.ResponseWriter, r *http.Request) {
	base := baseURL(r)
	writable := "enabled"
	if readOnly {
		writable = "disabled (-read-only)"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"service":          "artifact-server",
		"version":          version,
		"base_url":         base,
		"root":             rootAbs,
		"writes":           writable,
		"max_upload_bytes": maxUpload,
		"human_docs":       base + "/docs",
		"path_rules": []string{
			"paths are slash-separated and relative to the root; a leading slash is ignored",
			"'..' and absolute paths are rejected before the filesystem is touched",
			"segments starting with '.' are rejected (hidden files are not listed or served)",
			"parent folders are created automatically on upload",
			"response paths are the canonical path to store: use the returned path, not what you sent",
		},
		"endpoints": []map[string]any{
			{"method": "GET", "path": "/api/health", "description": "liveness, root, version, writable, max_upload"},
			{"method": "GET", "path": "/api/list?path=<dir>", "description": "JSON listing: {path,parent,root,entries[],counts{}}; entry has name,path,is_dir,size,mod,kind,mime"},
			{"method": "GET", "path": "/raw/<path>", "description": "the file itself, inline, Range-capable (seekable), correct Content-Type", "query": map[string]string{"download": "add ?download=1 to force Content-Disposition: attachment"}},
			{"method": "GET", "path": "/view/<path>", "description": "standalone HTML page for one file: player, download button, link back to its folder. This is the shareable link"},
			{"method": "PUT", "path": "/api/upload/<dir>/<name>", "description": "upload one file: the whole request body is the file, streamed to disk", "query": map[string]string{"onconflict": "fail (default) | overwrite | rename"}},
			{"method": "PUT", "path": "/api/upload?path=<dir>&name=<file>", "description": "same, for clients that cannot put slashes in the URL"},
			{"method": "POST", "path": "/api/upload?path=<dir>", "description": "multipart/form-data upload; every file part is stored under its own filename", "query": map[string]string{"onconflict": "fail (default) | overwrite | rename"}},
			{"method": "POST", "path": "/api/mkdir?path=<dir>", "description": "create a folder (and parents); idempotent"},
			{"method": "POST", "path": "/api/rename?path=<rel>&to=<rel>", "description": "rename in place; `to` may be a bare name or a path. Refuses to overwrite (409) unless onconflict=rename; the destination folder must exist", "query": map[string]string{"onconflict": "fail (default) | rename"}},
			{"method": "POST", "path": "/api/move?path=<rel>&to=<rel>", "description": "move a file or folder (atomic rename). Same rules and answer as /api/rename", "query": map[string]string{"onconflict": "fail (default) | rename"}},
			{"method": "POST", "path": "/api/copy?path=<rel>&to=<rel>", "description": "copy a file, or a whole folder tree. Byte-for-byte, keeps permission bits, removes a partial copy on failure, capped by max_upload_bytes (413)", "query": map[string]string{"onconflict": "fail (default) | rename"}},
			{"method": "DELETE", "path": "/api/delete?path=<rel>&confirm=1", "description": "delete a file permanently. Folders need recursive=1. The confirm parameter is mandatory so a stray request cannot delete anything", "query": map[string]string{"confirm": "required, any value", "recursive": "required when path is a folder"}},
			{"method": "GET", "path": "/api/docs", "description": "this JSON"},
			{"method": "GET", "path": "/docs", "description": "the same contract as markdown for humans and LLM prompt context"},
		},
		"success_shape": map[string]any{
			"single":    map[string]any{"path": "<stored path>", "size": 123, "sha256": "<hex>", "replaced": false, "renamed_to": "<set only when onconflict=rename>"},
			"multipart": map[string]any{"path": "<dir>", "uploaded": []any{"<UploadResult>"}, "errors": []any{"{name,error}"}},
		},
		"error_shape": map[string]string{"error": "<message>"},
		"status_codes": map[string]string{
			"200": "deleted, or renamed",
			"201": "stored (or folder created)",
			"400": "bad path, bad onconflict, missing confirm, moving a folder inside itself, or a body that is not multipart",
			"403": "writes disabled (-read-only)",
			"404": "delete: nothing at that path",
			"405": "wrong method for the endpoint",
			"409": "destination exists (onconflict=fail, or a rename target), a folder deleted without recursive=1, or a rename into a missing folder",
			"413": "body larger than max_upload_bytes",
			"500": "disk error (permissions, full, io)",
		},
		"examples": []string{
			`curl -T ./narration.mp3 ` + base + `/api/upload/project/thing/v3/narration.mp3`,
			`curl -T ./stills.zip ` + base + `/api/upload/stills.zip?onconflict=rename`,
			`curl -F file=@a.png -F file=@b.png ` + base + `/api/upload?path=stills/v1&onconflict=overwrite`,
			`curl -X POST ` + base + `/api/mkdir?path=new-project/thing`,
			`curl -s ` + base + `/api/list?path=project/thing`,
			`curl -sI ` + base + `/raw/project/thing/v3/narration.mp3`,
		},
	})
}

// docsMarkdown serves docs.md with the runtime facts substituted, so the same prose can be
// handed to a human or pasted into another agent's context.
func docsMarkdown(w http.ResponseWriter, r *http.Request) {
	limit := "unlimited"
	if maxUpload > 0 {
		limit = fmt.Sprintf("%s (%d bytes) per request", humanBytes(maxUpload), maxUpload)
	}
	state := "uploads, mkdir, rename, move, copy and delete are enabled"
	if readOnly {
		state = "the server runs with -read-only: every write returns 403"
	}
	body := strings.NewReplacer(
		"{{BASE}}", baseURL(r),
		"{{ROOT}}", rootAbs,
		"{{VERSION}}", version,
		"{{WRITE_STATE}}", state,
		"{{LIMIT}}", limit,
	).Replace(docsTemplate)
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	io.WriteString(w, body)
}

func main() {
	root := flag.String("root", envOr("ARTIFACT_ROOT", filepath.Join(homeDir(), "artifacts")), "directory to serve")
	addr := flag.String("addr", envOr("ARTIFACT_ADDR", "0.0.0.0:8089"), "listen address")
	flag.BoolVar(&readOnly, "read-only", envBool("ARTIFACT_READ_ONLY"), "disable the upload and mkdir endpoints")
	flag.Int64Var(&maxUpload, "max-upload", envInt64("ARTIFACT_MAX_UPLOAD", 8<<30), "max bytes accepted by one write request (0 = no limit)")
	flag.Parse()

	var err error
	rootAbs, err = filepath.Abs(*root)
	if err != nil {
		log.Fatalf("root: %v", err)
	}
	if err := os.MkdirAll(rootAbs, 0o755); err != nil {
		log.Fatalf("root: %v", err)
	}
	rootDir, addrFlag = rootAbs, *addr

	sub, err := fs.Sub(webFS, "web")
	if err != nil {
		log.Fatalf("embed: %v", err)
	}
	docsRaw, err := fs.ReadFile(webFS, "docs.md")
	if err != nil {
		log.Fatalf("embed docs: %v", err)
	}
	docsTemplate = string(docsRaw)
	viewTmpl = template.Must(template.ParseFS(webFS, "view.html"))

	mux := http.NewServeMux()
	mux.HandleFunc("/api/list", apiList)
	mux.HandleFunc("/api/health", apiHealth)
	mux.HandleFunc("/api/upload", apiUpload)
	mux.HandleFunc("/api/upload/", apiUpload)
	mux.HandleFunc("/api/mkdir", apiMkdir)
	mux.HandleFunc("/api/rename", apiRename)
	mux.HandleFunc("/api/move", apiMove)
	mux.HandleFunc("/api/copy", apiCopy)
	mux.HandleFunc("/api/delete", apiDelete)
	mux.HandleFunc("/api/docs", apiDocs)
	mux.HandleFunc("/docs", docsMarkdown)
	mux.HandleFunc("/raw/", serveRaw)
	mux.HandleFunc("/view/", serveView)
	mux.Handle("/", noCache(http.FileServerFS(sub)))

	srv := &http.Server{
		Addr:              addrFlag,
		Handler:           logging(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		mode := "read-write"
		if readOnly {
			mode = "read-only"
		}
		log.Printf("artifact-server %s serving %s at http://%s (%s)", version, rootDir, addrFlag, mode)
		for _, u := range urls(addrFlag) {
			log.Printf("  %s", u)
		}
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("listen: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop
	log.Print("shutting down")
}

func urls(addr string) []string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil
	}
	var out []string
	add := func(ip string) {
		h := ip
		if strings.Contains(ip, ":") {
			h = "[" + ip + "]"
		}
		out = append(out, "http://"+h+":"+port)
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		out = append(out, "http://localhost:"+port)
		if ips, err := net.InterfaceAddrs(); err == nil {
			for _, a := range ips {
				if ipn, ok := a.(*net.IPNet); ok && ipn.IP.To4() != nil && !ipn.IP.IsLoopback() {
					add(ipn.IP.String())
				}
			}
		}
		return out
	}
	add(host)
	return out
}

func logging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Range requests are not worth a line each; only log page-level traffic.
		if r.Header.Get("Range") == "" && !strings.HasPrefix(r.URL.Path, "/raw/") {
			log.Printf("%s %s", r.Method, r.URL.RequestURI())
		}
		next.ServeHTTP(w, r)
	})
}

func noCache(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-cache")
		next.ServeHTTP(w, r)
	})
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func humanBytes(n int64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB"}
	v, i := float64(n), 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}

func envBool(k string) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(k))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func envInt64(k string, def int64) int64 {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return def
}

func homeDir() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return h
}

var _ = strconv.Itoa
