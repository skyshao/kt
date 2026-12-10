package transfer

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type tarSlice struct {
	Offset int64
	Size   int64
}

type manifestEntry struct {
	Digest    string
	MediaType string
	Data      []byte
}

// EphemeralRegistry is a pure-Go, zero-extraction, read-only OCI Distribution v2 HTTP server
// backed directly by a local OCI/Docker tar archive or OCI layout directory.
type EphemeralRegistry struct {
	ListenIP  string
	Port      int
	Username  string
	Password  string
	Repos     []string // advertised repo:tag names discovered inside archive
	tarFile   *os.File
	ociDir    string
	blobs     map[string]tarSlice
	manifests map[string]manifestEntry // key: "<repo>:<tag>" or "<digest>"
	srv       *http.Server
	ln        net.Listener
}

type ociIndex struct {
	SchemaVersion int             `json:"schemaVersion"`
	MediaType     string          `json:"mediaType,omitempty"`
	Manifests     []ociDescriptor `json:"manifests"`
}

type ociDescriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      string            `json:"digest"`
	Size        int64             `json:"size"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type dockerArchiveItem struct {
	Config   string   `json:"Config"`
	RepoTags []string `json:"RepoTags"`
	Layers   []string `json:"Layers"`
}

type v2Manifest struct {
	SchemaVersion int             `json:"schemaVersion"`
	MediaType     string          `json:"mediaType"`
	Config        ociDescriptor   `json:"config"`
	Layers        []ociDescriptor `json:"layers"`
}

// StartEphemeralRegistry opens srcPath (OCI dir, OCI tar, or Docker tar) and starts an HTTP OCI v2 server.
func StartEphemeralRegistry(srcPath, listenIP, portRange, token string) (*EphemeralRegistry, error) {
	if token == "" {
		token = GenerateSessionToken()
	}
	reg := &EphemeralRegistry{
		ListenIP:  listenIP,
		Username:  "kt",
		Password:  token,
		blobs:     make(map[string]tarSlice),
		manifests: make(map[string]manifestEntry),
	}

	st, err := os.Stat(srcPath)
	if err != nil {
		return nil, err
	}
	if st.IsDir() {
		if err := reg.indexOCIDir(srcPath); err != nil {
			return nil, err
		}
	} else {
		if err := reg.indexTarArchive(srcPath); err != nil {
			reg.Close()
			return nil, err
		}
	}

	ln, port, err := listenInRange(listenIP, portRange)
	if err != nil {
		reg.Close()
		return nil, err
	}
	reg.ln = ln
	reg.Port = port
	if reg.ListenIP == "" {
		reg.ListenIP = "127.0.0.1"
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/v2/", reg.handleV2)
	reg.srv = &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 15 * time.Second,
	}
	go func() {
		_ = reg.srv.Serve(ln)
	}()
	return reg, nil
}

// Close stops the HTTP server and closes any underlying tar file descriptor.
func (r *EphemeralRegistry) Close() {
	if r.srv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = r.srv.Shutdown(ctx)
		cancel()
	}
	if r.tarFile != nil {
		_ = r.tarFile.Close()
		r.tarFile = nil
	}
}

// Endpoint returns host:port for clients to pull from.
func (r *EphemeralRegistry) Endpoint() string {
	return net.JoinHostPort(r.ListenIP, strconv.Itoa(r.Port))
}

func (r *EphemeralRegistry) indexOCIDir(dir string) error {
	r.ociDir = dir
	idxBytes, err := os.ReadFile(filepath.Join(dir, "index.json"))
	if err != nil {
		return fmt.Errorf("读取 OCI 目录 index.json 失败: %w", err)
	}
	var idx ociIndex
	if err := json.Unmarshal(idxBytes, &idx); err != nil {
		return err
	}
	for _, m := range idx.Manifests {
		hexPart := strings.TrimPrefix(m.Digest, "sha256:")
		b, err := os.ReadFile(filepath.Join(dir, "blobs", "sha256", hexPart))
		if err != nil {
			continue
		}
		mt := m.MediaType
		if mt == "" {
			mt = "application/vnd.oci.image.manifest.v1+json"
		}
		r.manifests[m.Digest] = manifestEntry{Digest: m.Digest, MediaType: mt, Data: b}
		if ref := m.Annotations["org.opencontainers.image.ref.name"]; ref != "" {
			repo, tag := splitRepoTag(ref)
			r.manifests[repo+":"+tag] = manifestEntry{Digest: m.Digest, MediaType: mt, Data: b}
			r.Repos = append(r.Repos, ref)
		}
	}
	if len(idx.Manifests) == 1 {
		m := idx.Manifests[0]
		if e, ok := r.manifests[m.Digest]; ok {
			r.manifests["default"] = e
		}
	} else if len(idx.Manifests) > 1 {
		sum := sha256.Sum256(idxBytes)
		dig := "sha256:" + hex.EncodeToString(sum[:])
		mt := idx.MediaType
		if mt == "" {
			mt = "application/vnd.oci.image.index.v1+json"
		}
		r.manifests["default"] = manifestEntry{Digest: dig, MediaType: mt, Data: idxBytes}
	}
	return nil
}

func (r *EphemeralRegistry) indexTarArchive(tarPath string) error {
	f, err := os.Open(tarPath)
	if err != nil {
		return err
	}
	r.tarFile = f

	entries := make(map[string]tarSlice)
	tr := tar.NewReader(f)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("解析 tar 归档失败: %w", err)
		}
		if hdr.Typeflag == tar.TypeDir {
			continue
		}
		off, err := f.Seek(0, io.SeekCurrent)
		if err != nil {
			return err
		}
		clean := strings.TrimPrefix(filepath.ToSlash(hdr.Name), "./")
		entries[clean] = tarSlice{Offset: off, Size: hdr.Size}
	}

	if idxSlice, ok := entries["index.json"]; ok {
		return r.loadOCIArchiveEntries(entries, idxSlice)
	}
	if mSlice, ok := entries["manifest.json"]; ok {
		return r.loadDockerArchiveEntries(entries, mSlice)
	}
	return fmt.Errorf("%s 既不是 OCI 归档 (缺少 index.json) 也不是 Docker 归档 (缺少 manifest.json)", tarPath)
}

func (r *EphemeralRegistry) loadOCIArchiveEntries(entries map[string]tarSlice, idxSlice tarSlice) error {
	for name, sl := range entries {
		if strings.HasPrefix(name, "blobs/sha256/") {
			hexPart := strings.TrimPrefix(name, "blobs/sha256/")
			r.blobs["sha256:"+hexPart] = sl
		}
	}

	idxBytes, err := r.readSlice(idxSlice)
	if err != nil {
		return err
	}
	var idx ociIndex
	if err := json.Unmarshal(idxBytes, &idx); err != nil {
		return err
	}

	for _, m := range idx.Manifests {
		sl, ok := r.blobs[m.Digest]
		if !ok {
			continue
		}
		b, err := r.readSlice(sl)
		if err != nil {
			return err
		}
		mt := m.MediaType
		if mt == "" {
			mt = "application/vnd.oci.image.manifest.v1+json"
		}
		entry := manifestEntry{Digest: m.Digest, MediaType: mt, Data: b}
		r.manifests[m.Digest] = entry

		// Also index child manifests if m is an OCI image index / manifest list
		var childIdx ociIndex
		if json.Unmarshal(b, &childIdx) == nil && len(childIdx.Manifests) > 0 {
			for _, cm := range childIdx.Manifests {
				if csl, ok := r.blobs[cm.Digest]; ok {
					if cb, err := r.readSlice(csl); err == nil {
						cmt := cm.MediaType
						if cmt == "" {
							cmt = "application/vnd.oci.image.manifest.v1+json"
						}
						r.manifests[cm.Digest] = manifestEntry{Digest: cm.Digest, MediaType: cmt, Data: cb}
					}
				}
			}
		}

		if ref := m.Annotations["org.opencontainers.image.ref.name"]; ref != "" {
			repo, tag := splitRepoTag(ref)
			r.manifests[repo+":"+tag] = entry
			r.Repos = append(r.Repos, ref)
		}
	}

	if len(idx.Manifests) == 1 {
		if e, ok := r.manifests[idx.Manifests[0].Digest]; ok {
			r.manifests["default"] = e
		}
	} else if len(idx.Manifests) > 1 {
		sum := sha256.Sum256(idxBytes)
		dig := "sha256:" + hex.EncodeToString(sum[:])
		mt := idx.MediaType
		if mt == "" {
			mt = "application/vnd.oci.image.index.v1+json"
		}
		r.manifests["default"] = manifestEntry{Digest: dig, MediaType: mt, Data: idxBytes}
	}
	return nil
}

func (r *EphemeralRegistry) loadDockerArchiveEntries(entries map[string]tarSlice, mSlice tarSlice) error {
	mBytes, err := r.readSlice(mSlice)
	if err != nil {
		return err
	}
	var items []dockerArchiveItem
	if err := json.Unmarshal(mBytes, &items); err != nil {
		return err
	}
	for idx, it := range items {
		cfgSlice, ok := entries[strings.TrimPrefix(it.Config, "./")]
		if !ok {
			return fmt.Errorf("docker archive missing config %s", it.Config)
		}
		cfgDig, err := r.digestSlice(cfgSlice)
		if err != nil {
			return err
		}
		r.blobs[cfgDig] = cfgSlice

		var layers []ociDescriptor
		for _, lName := range it.Layers {
			lSlice, ok := entries[strings.TrimPrefix(lName, "./")]
			if !ok {
				return fmt.Errorf("docker archive missing layer %s", lName)
			}
			lDig, err := r.digestSlice(lSlice)
			if err != nil {
				return err
			}
			r.blobs[lDig] = lSlice
			layers = append(layers, ociDescriptor{
				MediaType: "application/vnd.docker.image.rootfs.diff.tar",
				Digest:    lDig,
				Size:      lSlice.Size,
			})
		}

		man := v2Manifest{
			SchemaVersion: 2,
			MediaType:     "application/vnd.docker.distribution.manifest.v2+json",
			Config: ociDescriptor{
				MediaType: "application/vnd.docker.container.image.v1+json",
				Digest:    cfgDig,
				Size:      cfgSlice.Size,
			},
			Layers: layers,
		}
		manBytes, _ := json.Marshal(man)
		sum := sha256.Sum256(manBytes)
		manDig := "sha256:" + hex.EncodeToString(sum[:])
		entry := manifestEntry{
			Digest:    manDig,
			MediaType: man.MediaType,
			Data:      manBytes,
		}
		r.manifests[manDig] = entry
		if idx == 0 {
			r.manifests["default"] = entry
		}
		for _, rt := range it.RepoTags {
			repo, tag := splitRepoTag(rt)
			r.manifests[repo+":"+tag] = entry
			r.Repos = append(r.Repos, rt)
		}
	}
	return nil
}

func (r *EphemeralRegistry) readSlice(sl tarSlice) ([]byte, error) {
	buf := make([]byte, sl.Size)
	sr := io.NewSectionReader(r.tarFile, sl.Offset, sl.Size)
	if _, err := io.ReadFull(sr, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func (r *EphemeralRegistry) digestSlice(sl tarSlice) (string, error) {
	sr := io.NewSectionReader(r.tarFile, sl.Offset, sl.Size)
	h := sha256.New()
	if _, err := io.Copy(h, sr); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

func (r *EphemeralRegistry) handleV2(w http.ResponseWriter, req *http.Request) {
	if !r.checkAuth(req) {
		w.Header().Set("WWW-Authenticate", `Basic realm="kt"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")

	p := strings.TrimPrefix(req.URL.Path, "/v2")
	if p == "" || p == "/" {
		w.WriteHeader(http.StatusOK)
		return
	}

	if idx := strings.LastIndex(p, "/manifests/"); idx >= 0 {
		repo := strings.Trim(p[:idx], "/")
		ref := p[idx+len("/manifests/"):]
		entry, ok := r.lookupManifest(repo, ref)
		if !ok {
			http.Error(w, "manifest unknown", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", entry.MediaType)
		w.Header().Set("Docker-Content-Digest", entry.Digest)
		w.Header().Set("Content-Length", strconv.Itoa(len(entry.Data)))
		if req.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(entry.Data)
		return
	}

	if idx := strings.LastIndex(p, "/blobs/"); idx >= 0 {
		digest := p[idx+len("/blobs/"):]
		if r.ociDir != "" {
			hexPart := strings.TrimPrefix(digest, "sha256:")
			blobPath := filepath.Join(r.ociDir, "blobs", "sha256", hexPart)
			f, err := os.Open(blobPath)
			if err != nil {
				http.Error(w, "blob unknown", http.StatusNotFound)
				return
			}
			defer f.Close()
			st, _ := f.Stat()
			w.Header().Set("Docker-Content-Digest", digest)
			http.ServeContent(w, req, digest, st.ModTime(), f)
			return
		}
		sl, ok := r.blobs[digest]
		if !ok {
			http.Error(w, "blob unknown", http.StatusNotFound)
			return
		}
		w.Header().Set("Docker-Content-Digest", digest)
		sr := io.NewSectionReader(r.tarFile, sl.Offset, sl.Size)
		http.ServeContent(w, req, digest, time.Time{}, sr)
		return
	}

	http.Error(w, "not found", http.StatusNotFound)
}

func (r *EphemeralRegistry) lookupManifest(repo, ref string) (manifestEntry, bool) {
	if strings.HasPrefix(ref, "sha256:") {
		e, ok := r.manifests[ref]
		return e, ok
	}
	if e, ok := r.manifests[repo+":"+ref]; ok {
		return e, true
	}
	if e, ok := r.manifests[filepath.Base(repo)+":"+ref]; ok {
		return e, true
	}
	e, ok := r.manifests["default"]
	return e, ok
}

func (r *EphemeralRegistry) checkAuth(req *http.Request) bool {
	auth := req.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "Basic ") {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(auth, "Basic "))
	if err != nil {
		return false
	}
	want := r.Username + ":" + r.Password
	return subtle.ConstantTimeCompare(raw, []byte(want)) == 1
}

func splitRepoTag(ref string) (repo, tag string) {
	ref = strings.TrimPrefix(ref, "docker://")
	if idx := strings.LastIndex(ref, ":"); idx > strings.LastIndex(ref, "/") {
		return ref[:idx], ref[idx+1:]
	}
	return ref, "latest"
}

func listenInRange(listenIP, portRange string) (net.Listener, int, error) {
	ip := listenIP
	if ip == "" {
		ip = "0.0.0.0"
	}
	start, end := 18500, 18599
	if portRange != "" {
		parts := strings.Split(portRange, "-")
		if len(parts) == 2 {
			if a, err := strconv.Atoi(strings.TrimSpace(parts[0])); err == nil {
				start = a
			}
			if b, err := strconv.Atoi(strings.TrimSpace(parts[1])); err == nil {
				end = b
			}
		}
	}
	for p := start; p <= end; p++ {
		ln, err := net.Listen("tcp", net.JoinHostPort(ip, strconv.Itoa(p)))
		if err == nil {
			return ln, p, nil
		}
	}
	// Fallback to OS-assigned ephemeral port
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		return nil, 0, err
	}
	return ln, ln.Addr().(*net.TCPAddr).Port, nil
}
