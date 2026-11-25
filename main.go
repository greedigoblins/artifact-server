// artifact-server is a read-only browser for a directory of generated artifacts:
// audio, video, images and whatever else a pipeline spits out.
//
// The point is to stop re-running expensive, non-deterministic generators just to
// look at (or listen to) their output again. One root directory, any tree under it,
// browsable and playable in a browser, surviving reboots as a systemd user unit.
//
//	artifact-server -root ~/artifacts -addr 0.0.0.0:8089
//
// Read-only by design: nothing here can delete or overwrite an original. Uploads, if
// they ever come, belong behind an explicit flag.
package main

import (
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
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
var webFS embed.FS

var (
	rootDir  string
	rootAbs  string
	addrFlag string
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
	Path  string `json:"path"`   // slash-separated, relative to root
	IsDir bool   `json:"is_dir"`
	Size  int64  `json:"size"`
	Mod   int64  `json:"mod"`    // unix seconds
	Kind  string `json:"kind"`   // dir|image|audio|video|text|doc|other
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
	w.Header().Set("Content-Disposition", "inline")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	http.ServeContent(w, r, st.Name(), st.ModTime(), f)
}

// apiHealth is what the UI polls to show a liveness dot.
func apiHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"ok":      true,
		"root":    rootAbs,
		"time":    time.Now().Format(time.RFC3339),
		"version": "1.0.0",
	})
}

func main() {
	root := flag.String("root", envOr("ARTIFACT_ROOT", filepath.Join(homeDir(), "artifacts")), "directory to serve")
	addr := flag.String("addr", envOr("ARTIFACT_ADDR", "0.0.0.0:8089"), "listen address")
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

	mux := http.NewServeMux()
	mux.HandleFunc("/api/list", apiList)
	mux.HandleFunc("/api/health", apiHealth)
	mux.HandleFunc("/raw/", serveRaw)
	mux.Handle("/", noCache(http.FileServerFS(sub)))

	srv := &http.Server{
		Addr:              addrFlag,
		Handler:           logging(mux),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("artifact-server serving %s at http://%s", rootDir, addrFlag)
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

func homeDir() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return h
}

var _ = strconv.Itoa
