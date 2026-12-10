// Package transfer implements kt's adaptive data plane: east-west tree/peer
// directory dissemination with per-node fallback, zero-disk streaming relay,
// hub staging, and an ephemeral read-only OCI v2 registry.
package transfer

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"kt/internal/sshpool"
)

// ManifestEntry describes one file in a synced directory tree.
type ManifestEntry struct {
	RelPath string `json:"path"`
	Size    int64  `json:"size"`
	Mode    uint32 `json:"mode"`
	Mtime   int64  `json:"mtime"`
	SHA256  string `json:"sha256"`
}

// TreeTransfer pairs a receiver node with its assigned seeder ID for one wave.
type TreeTransfer struct {
	Seeder   string
	Receiver string
}

// GenerateSessionToken returns a random 256-bit hex token for ephemeral data-plane auth.
func GenerateSessionToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// DetectOutboundIP finds the local IP address used to reach targetAddr without sending packets.
func DetectOutboundIP(targetAddr string) string {
	if targetAddr != "" {
		conn, err := net.DialTimeout("udp", net.JoinHostPort(targetAddr, "22"), 2*time.Second)
		if err == nil {
			defer conn.Close()
			if ua, ok := conn.LocalAddr().(*net.UDPAddr); ok && ua.IP != nil && !ua.IP.IsLoopback() {
				return ua.IP.String()
			}
		}
	}
	ifaces, err := net.Interfaces()
	if err == nil {
		for _, iface := range ifaces {
			if (iface.Flags&net.FlagUp) == 0 || (iface.Flags&net.FlagLoopback) != 0 {
				continue
			}
			addrs, _ := iface.Addrs()
			for _, a := range addrs {
				if ipnet, ok := a.(*net.IPNet); ok && ipnet.IP != nil {
					if v4 := ipnet.IP.To4(); v4 != nil && !v4.IsLoopback() {
						return v4.String()
					}
				}
			}
		}
	}
	return "127.0.0.1"
}

// PlanTreeWaves computes parallel dissemination waves from initial seeders to pending receivers.
// Each seeder serves up to fanout receivers per wave; once a receiver finishes, it joins seeders.
func PlanTreeWaves(seeders []string, pending []string, fanout int) [][]TreeTransfer {
	if fanout <= 0 {
		fanout = 2
	}
	ready := append([]string{}, seeders...)
	rem := append([]string{}, pending...)
	var waves [][]TreeTransfer

	for len(rem) > 0 && len(ready) > 0 {
		var wave []TreeTransfer
		var nextReady []string
		capPerWave := len(ready) * fanout
		take := capPerWave
		if take > len(rem) {
			take = len(rem)
		}
		for i := 0; i < take; i++ {
			seeder := ready[i%len(ready)]
			recv := rem[i]
			wave = append(wave, TreeTransfer{Seeder: seeder, Receiver: recv})
			nextReady = append(nextReady, recv)
		}
		waves = append(waves, wave)
		ready = append(ready, nextReady...)
		rem = rem[take:]
	}
	return waves
}

// ProbeReachability tests TCP reachability from each target to host:port in parallel.
func ProbeReachability(ctx context.Context, pool *sshpool.Pool, targets []sshpool.Target, host string, port int, timeoutSec int) (reachable, isolated []sshpool.Target) {
	if timeoutSec <= 0 {
		timeoutSec = 2
	}
	probeCmd := fmt.Sprintf(`
if command -v python3 >/dev/null 2>&1; then
  python3 -c 'import socket,sys; s=socket.create_connection((sys.argv[1],int(sys.argv[2])),timeout=float(sys.argv[3])); s.close()' %s %d %d 2>/dev/null && exit 0
fi
if command -v nc >/dev/null 2>&1; then
  nc -z -w %d %s %d 2>/dev/null && exit 0
fi
timeout %d bash -c "</dev/tcp/%s/%d" 2>/dev/null
`, sshpool.ShellQuote(host), port, timeoutSec, timeoutSec, sshpool.ShellQuote(host), port, timeoutSec, host, port)

	results := sshpool.RunBatch(ctx, targets, minInt(16, maxInt(1, len(targets))), func(ctx context.Context, t sshpool.Target) (bool, error) {
		res, err := pool.Exec(ctx, t, probeCmd, sshpool.ExecOpts{
			Timeout: time.Duration(timeoutSec+3) * time.Second,
		})
		return err == nil && res.ExitCode == 0, nil
	})
	for _, r := range results {
		if r.Err == nil && r.Value {
			reachable = append(reachable, r.Target)
		} else {
			isolated = append(isolated, r.Target)
		}
	}
	return reachable, isolated
}

// LocalSeeder serves a local directory over HTTP with Range support and X-KT-Token auth.
type LocalSeeder struct {
	RootDir  string
	Token    string
	Addr     string
	Port     int
	Manifest []ManifestEntry
	srv      *http.Server
	ln       net.Listener
}

// StartLocalSeeder scans rootDir, builds its SHA-256 manifest, and listens on listenIP:0.
func StartLocalSeeder(rootDir, listenIP, token string, excludes []string) (*LocalSeeder, error) {
	manifest, err := buildLocalManifest(rootDir, excludes)
	if err != nil {
		return nil, err
	}
	if listenIP == "" {
		listenIP = "0.0.0.0"
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(listenIP, "0"))
	if err != nil {
		return nil, err
	}
	port := ln.Addr().(*net.TCPAddr).Port

	ls := &LocalSeeder{
		RootDir:  rootDir,
		Token:    token,
		Addr:     listenIP,
		Port:     port,
		Manifest: manifest,
		ln:       ln,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/manifest.json", ls.handleManifest)
	mux.HandleFunc("/file/", ls.handleFile)

	ls.srv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 15 * time.Second,
	}
	go func() {
		_ = ls.srv.Serve(ln)
	}()
	return ls, nil
}

// Close shuts down the local HTTP seeder.
func (ls *LocalSeeder) Close() {
	if ls.srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = ls.srv.Shutdown(ctx)
	}
}

func (ls *LocalSeeder) authorized(r *http.Request) bool {
	tok := r.Header.Get("X-KT-Token")
	return subtle.ConstantTimeCompare([]byte(tok), []byte(ls.Token)) == 1
}

func (ls *LocalSeeder) handleManifest(w http.ResponseWriter, r *http.Request) {
	if !ls.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(ls.Manifest)
}

func (ls *LocalSeeder) handleFile(w http.ResponseWriter, r *http.Request) {
	if !ls.authorized(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	rel := strings.TrimPrefix(r.URL.Path, "/file/")
	clean := path.Clean("/" + rel)
	clean = strings.TrimPrefix(clean, "/")
	if clean == "" || clean == "." {
		http.Error(w, "bad path", http.StatusBadRequest)
		return
	}
	full := filepath.Join(ls.RootDir, filepath.FromSlash(clean))
	if !strings.HasPrefix(full, filepath.Clean(ls.RootDir)+string(os.PathSeparator)) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	f, err := os.Open(full)
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	http.ServeContent(w, r, st.Name(), st.ModTime(), f)
}

func buildLocalManifest(rootDir string, excludes []string) ([]ManifestEntry, error) {
	var out []ManifestEntry
	err := filepath.WalkDir(rootDir, func(cur string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(rootDir, cur)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if matchExclude(relSlash, d.Name(), excludes) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		sum, err := sha256File(cur)
		if err != nil {
			return err
		}
		out = append(out, ManifestEntry{
			RelPath: relSlash,
			Size:    fi.Size(),
			Mode:    uint32(fi.Mode().Perm()),
			Mtime:   fi.ModTime().Unix(),
			SHA256:  sum,
		})
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].RelPath < out[j].RelPath })
	return out, err
}

func sha256File(p string) (string, error) {
	f, err := os.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func matchExclude(relSlash, baseName string, excludes []string) bool {
	for _, pat := range excludes {
		if pat == "" {
			continue
		}
		if ok, _ := path.Match(pat, baseName); ok {
			return true
		}
		if ok, _ := path.Match(pat, relSlash); ok {
			return true
		}
	}
	return false
}

// remoteSeeder represents an ephemeral HTTP Range seeder running on a remote node.
type remoteSeeder struct {
	Target sshpool.Target
	Port   int
	PID    int
}

const pySeederScript = `
import hashlib, hmac, http.server, json, os, posixpath, socketserver, sys, threading, time, urllib.parse

ROOT = os.path.abspath(sys.argv[1])
TOKEN = sys.argv[2]
EXCLUDES = json.loads(sys.argv[3])
IDLE_TTL = int(sys.argv[4])

last_req = time.monotonic()

def excluded(rel, base):
    import fnmatch
    for pat in EXCLUDES:
        if fnmatch.fnmatch(base, pat) or fnmatch.fnmatch(rel, pat):
            return True
    return False

def build_manifest():
    items = []
    for dp, dns, fns in os.walk(ROOT):
        rel_dir = os.path.relpath(dp, ROOT).replace(os.sep, "/")
        if rel_dir == ".":
            rel_dir = ""
        dns[:] = [d for d in sorted(dns) if not excluded((rel_dir + "/" + d).lstrip("/"), d)]
        for fn in sorted(fns):
            rel = (rel_dir + "/" + fn).lstrip("/")
            if excluded(rel, fn):
                continue
            full = os.path.join(dp, fn)
            st = os.stat(full)
            h = hashlib.sha256()
            with open(full, "rb") as fh:
                for chunk in iter(lambda: fh.read(1048576), b""):
                    h.update(chunk)
            items.append({"path": rel, "size": st.st_size, "mode": st.st_mode & 0o777, "mtime": int(st.st_mtime), "sha256": h.hexdigest()})
    return json.dumps(items).encode("utf-8")

MANIFEST_BYTES = build_manifest()

class Handler(http.server.BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass
    def _auth(self):
        tok = self.headers.get("X-KT-Token", "")
        return hmac.compare_digest(tok, TOKEN)
    def do_POST(self):
        if not self._auth():
            self.send_error(401)
            return
        if self.path == "/shutdown":
            self.send_response(200)
            self.end_headers()
            threading.Thread(target=self.server.shutdown, daemon=True).start()
            return
        self.send_error(404)
    def do_GET(self):
        global last_req
        last_req = time.monotonic()
        if not self._auth():
            self.send_error(401)
            return
        if self.path == "/manifest.json":
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(MANIFEST_BYTES)))
            self.end_headers()
            self.wfile.write(MANIFEST_BYTES)
            return
        if self.path.startswith("/file/"):
            rel = urllib.parse.unquote(self.path[6:])
            clean = posixpath.normpath("/" + rel).lstrip("/")
            full = os.path.abspath(os.path.join(ROOT, clean))
            if not (full.startswith(ROOT + os.sep) or full == ROOT) or not os.path.isfile(full):
                self.send_error(404)
                return
            sz = os.path.getsize(full)
            rng = self.headers.get("Range", "")
            start, end = 0, sz - 1
            code = 200
            if rng.startswith("bytes="):
                parts = rng[6:].split("-", 1)
                if parts[0]:
                    start = int(parts[0])
                if len(parts) > 1 and parts[1]:
                    end = min(int(parts[1]), sz - 1)
                if start >= sz:
                    self.send_error(416)
                    return
                code = 206
            length = max(0, end - start + 1)
            self.send_response(code)
            self.send_header("Accept-Ranges", "bytes")
            self.send_header("Content-Length", str(length))
            if code == 206:
                self.send_header("Content-Range", f"bytes {start}-{end}/{sz}")
            self.end_headers()
            with open(full, "rb") as fh:
                fh.seek(start)
                left = length
                while left > 0:
                    buf = fh.read(min(1048576, left))
                    if not buf:
                        break
                    self.wfile.write(buf)
                    left -= len(buf)
            return
        self.send_error(404)

class ThreadedHTTP(socketserver.ThreadingMixIn, http.server.HTTPServer):
    daemon_threads = True

srv = ThreadedHTTP(("0.0.0.0", 0), Handler)
port = srv.server_address[1]
print(f"PORT={port} PID={os.getpid()}", flush=True)

def watchdog():
    while True:
        time.sleep(5)
        if time.monotonic() - last_req > IDLE_TTL:
            srv.shutdown()
            break

threading.Thread(target=watchdog, daemon=True).start()
srv.serve_forever()
`

const pyPullScript = `
import hashlib, json, os, posixpath, sys, urllib.parse, urllib.request

BASE_URL = sys.argv[1].rstrip("/")
TOKEN = sys.argv[2]
DEST = os.path.abspath(sys.argv[3])
DELETE = sys.argv[4] == "true"

os.makedirs(DEST, exist_ok=True)
req = urllib.request.Request(BASE_URL + "/manifest.json", headers={"X-KT-Token": TOKEN})
with urllib.request.urlopen(req, timeout=30) as resp:
    manifest = json.loads(resp.read().decode("utf-8"))

expected = set()
skipped = 0
downloaded = 0

for item in manifest:
    rel = item["path"]
    clean = posixpath.normpath("/" + rel).lstrip("/")
    expected.add(clean)
    dst = os.path.abspath(os.path.join(DEST, clean))
    if not (dst.startswith(DEST + os.sep) or dst == DEST):
        raise RuntimeError("unsafe path: " + rel)
    os.makedirs(os.path.dirname(dst), exist_ok=True)

    want_sha = item["sha256"]
    want_sz = int(item["size"])
    if os.path.isfile(dst) and os.path.getsize(dst) == want_sz:
        h = hashlib.sha256()
        with open(dst, "rb") as fh:
            for c in iter(lambda: fh.read(1048576), b""):
                h.update(c)
        if h.hexdigest() == want_sha:
            skipped += 1
            continue

    part = dst + ".kt-part"
    offset = os.path.getsize(part) if os.path.isfile(part) else 0
    if offset > want_sz:
        offset = 0
        os.remove(part)

    headers = {"X-KT-Token": TOKEN}
    if offset > 0 and offset < want_sz:
        headers["Range"] = f"bytes={offset}-"
    freq = urllib.request.Request(BASE_URL + "/file/" + urllib.parse.quote(clean), headers=headers)
    with urllib.request.urlopen(freq, timeout=120) as fresp:
        mode = "ab" if (fresp.status == 206 and offset > 0) else "wb"
        with open(part, mode) as out:
            while True:
                buf = fresp.read(1048576)
                if not buf:
                    break
                out.write(buf)

    h = hashlib.sha256()
    with open(part, "rb") as fh:
        for c in iter(lambda: fh.read(1048576), b""):
            h.update(c)
    if h.hexdigest() != want_sha:
        os.remove(part)
        raise RuntimeError(f"sha256 mismatch for {rel}")
    os.chmod(part, int(item.get("mode", 0o644)) & 0o777 or 0o644)
    os.replace(part, dst)
    downloaded += 1

if DELETE:
    for dp, _dns, fns in os.walk(DEST):
        for fn in fns:
            if fn.endswith(".kt-part"):
                continue
            full = os.path.join(dp, fn)
            rel = os.path.relpath(full, DEST).replace(os.sep, "/")
            if rel not in expected:
                os.remove(full)

print(f"SYNC_OK downloaded={downloaded} skipped={skipped}", flush=True)
`

func startRemoteSeeder(ctx context.Context, pool *sshpool.Pool, t sshpool.Target, dir, token string, excludes []string, become bool) (*remoteSeeder, error) {
	exclJSON, _ := json.Marshal(excludes)
	if len(excludes) == 0 {
		exclJSON = []byte("[]")
	}
	scriptB64 := encodeBase64String(pySeederScript)
	cmd := fmt.Sprintf(`
set -e
if ! command -v python3 >/dev/null 2>&1; then echo "NO_PYTHON3"; exit 2; fi
_sc=$(mktemp /tmp/.kt-seed-XXXXXX.py)
_lg=$(mktemp /tmp/.kt-seed-XXXXXX.log)
printf '%%s' %s | base64 -d > "$_sc"
nohup python3 "$_sc" %s %s %s 300 > "$_lg" 2>&1 </dev/null &
_pid=$!
for _ in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20; do
  if grep -q '^PORT=' "$_lg" 2>/dev/null; then
    cat "$_lg"
    rm -f "$_sc" "$_lg"
    exit 0
  fi
  if ! kill -0 "$_pid" 2>/dev/null; then
    cat "$_lg" >&2
    rm -f "$_sc" "$_lg"
    exit 1
  fi
  sleep 0.2
done
cat "$_lg" >&2
kill "$_pid" 2>/dev/null || true
rm -f "$_sc" "$_lg"
exit 1
`, sshpool.ShellQuote(scriptB64), sshpool.ShellQuote(dir), sshpool.ShellQuote(token), sshpool.ShellQuote(string(exclJSON)))

	res, err := pool.Exec(ctx, t, cmd, sshpool.ExecOpts{Become: become, Timeout: 20 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("%s: 启动临时 seeder 失败: %w (%s)", t.Name, err, strings.TrimSpace(res.Stdout+" "+res.Stderr))
	}
	var port, pid int
	for _, field := range strings.Fields(res.Stdout) {
		if strings.HasPrefix(field, "PORT=") {
			port, _ = strconv.Atoi(strings.TrimPrefix(field, "PORT="))
		} else if strings.HasPrefix(field, "PID=") {
			pid, _ = strconv.Atoi(strings.TrimPrefix(field, "PID="))
		}
	}
	if port <= 0 || pid <= 0 {
		return nil, fmt.Errorf("%s: 无法解析 seeder 端口/PID: %q", t.Name, res.Stdout)
	}
	return &remoteSeeder{Target: t, Port: port, PID: pid}, nil
}

func stopRemoteSeeder(pool *sshpool.Pool, rs *remoteSeeder, become bool) {
	if rs == nil || rs.PID <= 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = pool.Exec(ctx, rs.Target, fmt.Sprintf("kill %d 2>/dev/null || true", rs.PID), sshpool.ExecOpts{Become: become})
}

func pullFromSeederURL(ctx context.Context, pool *sshpool.Pool, recv sshpool.Target, baseURL, token, destDir string, deleteExtra, become bool) (string, error) {
	delStr := "false"
	if deleteExtra {
		delStr = "true"
	}
	pullB64 := encodeBase64String(pyPullScript)
	cmd := fmt.Sprintf(`
set -e
if ! command -v python3 >/dev/null 2>&1; then echo "NO_PYTHON3"; exit 2; fi
_sc=$(mktemp /tmp/.kt-pull-XXXXXX.py)
trap 'rm -f "$_sc"' EXIT
printf '%%s' %s | base64 -d > "$_sc"
python3 "$_sc" %s %s %s %s
`, sshpool.ShellQuote(pullB64), sshpool.ShellQuote(baseURL), sshpool.ShellQuote(token), sshpool.ShellQuote(destDir), sshpool.ShellQuote(delStr))

	res, err := pool.Exec(ctx, recv, cmd, sshpool.ExecOpts{Become: become, Timeout: 30 * time.Minute})
	if err != nil {
		return "", fmt.Errorf("%s: tree 拉取失败 (%s): %w (%s)", recv.Name, baseURL, err, strings.TrimSpace(res.Stderr))
	}
	return strings.TrimSpace(res.Stdout), nil
}

// RunTreeSync executes east-west binomial-tree dissemination with automatic per-node fallback list.
func RunTreeSync(
	ctx context.Context,
	pool *sshpool.Pool,
	srcIsLocal bool,
	srcTarget *sshpool.Target,
	srcPath string,
	targets []sshpool.Target,
	destPath string,
	excludes []string,
	deleteExtra, become bool,
	forks, probeTimeoutSec int,
	out io.Writer,
) (succeeded []string, fallbackTargets []sshpool.Target, err error) {
	token := GenerateSessionToken()

	var localSeeder *LocalSeeder
	var remoteSeeders []*remoteSeeder
	var seederMu sync.Mutex

	defer func() {
		if localSeeder != nil {
			localSeeder.Close()
		}
		seederMu.Lock()
		for _, rs := range remoteSeeders {
			stopRemoteSeeder(pool, rs, become)
		}
		seederMu.Unlock()
	}()

	seederURLs := make(map[string]string)
	initialSeederID := "__local__"

	if srcIsLocal {
		listenIP := DetectOutboundIP(targets[0].Addr)
		ls, sErr := StartLocalSeeder(srcPath, listenIP, token, excludes)
		if sErr != nil {
			return nil, targets, sErr
		}
		localSeeder = ls
		seederURLs[initialSeederID] = fmt.Sprintf("http://%s:%d", listenIP, ls.Port)
		fmt.Fprintf(out, "  [tree] 控制机 Seeder 就绪：%s（%d 个文件）\n", seederURLs[initialSeederID], len(ls.Manifest))

		reachable, isolated := ProbeReachability(ctx, pool, targets, listenIP, ls.Port, probeTimeoutSec)
		fallbackTargets = append(fallbackTargets, isolated...)
		if len(reachable) == 0 {
			return nil, targets, fmt.Errorf("所有目标节点均无法连接控制机临时端口 %s:%d", listenIP, ls.Port)
		}
		if len(isolated) > 0 {
			fmt.Fprintf(out, "  [WARN] %d 台节点无法连接控制机端口，自动降级 stream：%s\n", len(isolated), joinTargetNames(isolated))
		}
		targets = reachable
	} else {
		initialSeederID = srcTarget.Name
		rs, sErr := startRemoteSeeder(ctx, pool, *srcTarget, srcPath, token, excludes, become)
		if sErr != nil {
			return nil, targets, sErr
		}
		remoteSeeders = append(remoteSeeders, rs)
		seederURLs[initialSeederID] = fmt.Sprintf("http://%s:%d", srcTarget.Addr, rs.Port)
		fmt.Fprintf(out, "  [tree] 源节点 Seeder 就绪：%s -> %s\n", srcTarget.Name, seederURLs[initialSeederID])

		reachable, isolated := ProbeReachability(ctx, pool, targets, srcTarget.Addr, rs.Port, probeTimeoutSec)
		fallbackTargets = append(fallbackTargets, isolated...)
		if len(isolated) > 0 {
			fmt.Fprintf(out, "  [WARN] %d 台节点东西向不可达，自动降级 stream：%s\n", len(isolated), joinTargetNames(isolated))
		}
		targets = reachable
		if len(targets) == 0 {
			return nil, fallbackTargets, nil
		}
	}

	targetByName := make(map[string]sshpool.Target, len(targets))
	pendingNames := make([]string, len(targets))
	for i, t := range targets {
		targetByName[t.Name] = t
		pendingNames[i] = t.Name
	}

	fanout := maxInt(1, forks)
	waves := PlanTreeWaves([]string{initialSeederID}, pendingNames, fanout)

	for wi, wave := range waves {
		fmt.Fprintf(out, "  [tree] 波次 %d/%d（%d 个并发传输）\n", wi+1, len(waves), len(wave))
		var wg sync.WaitGroup
		var resMu sync.Mutex
		var waveSuccess []sshpool.Target

		for _, tr := range wave {
			wg.Add(1)
			go func(tr TreeTransfer) {
				defer wg.Done()
				recv := targetByName[tr.Receiver]
				seederURL := seederURLs[tr.Seeder]
				if seederURL == "" {
					seederURL = seederURLs[initialSeederID]
				}
				msg, pErr := pullFromSeederURL(ctx, pool, recv, seederURL, token, destPath, deleteExtra, become)
				if pErr != nil && tr.Seeder != initialSeederID {
					// Reroute via initial seeder before falling back to stream
					msg, pErr = pullFromSeederURL(ctx, pool, recv, seederURLs[initialSeederID], token, destPath, deleteExtra, become)
				}
				resMu.Lock()
				defer resMu.Unlock()
				if pErr != nil {
					fmt.Fprintf(out, "  [WARN] %s tree 拉取失败，加入 stream 降级队列：%v\n", recv.Name, pErr)
					fallbackTargets = append(fallbackTargets, recv)
				} else {
					fmt.Fprintf(out, "  [OK  ] %s <- %s (%s)\n", recv.Name, tr.Seeder, msg)
					succeeded = append(succeeded, recv.Name)
					waveSuccess = append(waveSuccess, recv)
				}
			}(tr)
		}
		wg.Wait()

		// Promote wave receivers to seeders if there are remaining waves
		if wi+1 < len(waves) && len(waveSuccess) > 0 {
			var pwg sync.WaitGroup
			for _, recv := range waveSuccess {
				pwg.Add(1)
				go func(t sshpool.Target) {
					defer pwg.Done()
					rs, sErr := startRemoteSeeder(ctx, pool, t, destPath, token, excludes, become)
					if sErr == nil {
						seederMu.Lock()
						remoteSeeders = append(remoteSeeders, rs)
						seederURLs[t.Name] = fmt.Sprintf("http://%s:%d", t.Addr, rs.Port)
						seederMu.Unlock()
					}
				}(recv)
			}
			pwg.Wait()
		}
	}

	return succeeded, fallbackTargets, nil
}

func joinTargetNames(ts []sshpool.Target) string {
	names := make([]string, len(ts))
	for i, t := range ts {
		names[i] = t.Name
	}
	return strings.Join(names, ", ")
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
