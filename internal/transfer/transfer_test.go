package transfer

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"kt/internal/vault"
)

func TestPlanTreeWavesLogarithmic(t *testing.T) {
	var pending []string
	for i := 1; i <= 15; i++ {
		pending = append(pending, fmt.Sprintf("node%02d", i))
	}
	// With fanout=1 (binomial tree): wave1=1, wave2=2, wave3=4, wave4=8 -> 4 waves for 15 nodes
	waves := PlanTreeWaves([]string{"src"}, pending, 1)
	if len(waves) != 4 {
		t.Fatalf("expected 4 binomial waves for 15 nodes, got %d", len(waves))
	}
	total := 0
	for _, w := range waves {
		total += len(w)
	}
	if total != 15 {
		t.Fatalf("expected 15 total scheduled transfers, got %d", total)
	}
}

func TestLocalSeederRangeAndAuth(t *testing.T) {
	tmp := t.TempDir()
	payload := []byte("0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ")
	if err := os.WriteFile(filepath.Join(tmp, "weights.bin"), payload, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "skip.log"), []byte("ignore"), 0644); err != nil {
		t.Fatal(err)
	}

	tok := GenerateSessionToken()
	ls, err := StartLocalSeeder(tmp, "127.0.0.1", tok, []string{"*.log"})
	if err != nil {
		t.Fatal(err)
	}
	defer ls.Close()

	if len(ls.Manifest) != 1 || ls.Manifest[0].RelPath != "weights.bin" {
		t.Fatalf("unexpected manifest: %+v", ls.Manifest)
	}

	base := fmt.Sprintf("http://127.0.0.1:%d", ls.Port)

	// 1. Unauthorized without token
	resp, err := http.Get(base + "/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got %d", resp.StatusCode)
	}

	// 2. Partial Range fetch from offset 10
	req, _ := http.NewRequest(http.MethodGet, base+"/file/weights.bin", nil)
	req.Header.Set("X-KT-Token", tok)
	req.Header.Set("Range", "bytes=10-")
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusPartialContent {
		t.Fatalf("expected 206 Partial Content, got %d", resp2.StatusCode)
	}
	part, _ := io.ReadAll(resp2.Body)
	if string(part) != string(payload[10:]) {
		t.Fatalf("range mismatch: got %q, want %q", part, payload[10:])
	}
}

func TestEphemeralRegistryOCIAndDockerArchives(t *testing.T) {
	tmp := t.TempDir()

	// 1. Build a valid minimal OCI archive tar
	cfgBytes := []byte(`{"architecture":"amd64","os":"linux"}`)
	cfgDig := sha256Dig(cfgBytes)
	layerBytes := []byte("fake-tar-layer-payload-0123456789")
	layerDig := sha256Dig(layerBytes)

	manObj := v2Manifest{
		SchemaVersion: 2,
		MediaType:     "application/vnd.oci.image.manifest.v1+json",
		Config: ociDescriptor{
			MediaType: "application/vnd.oci.image.config.v1+json",
			Digest:    cfgDig,
			Size:      int64(len(cfgBytes)),
		},
		Layers: []ociDescriptor{{
			MediaType: "application/vnd.oci.image.layer.v1.tar",
			Digest:    layerDig,
			Size:      int64(len(layerBytes)),
		}},
	}
	manBytes, _ := json.Marshal(manObj)
	manDig := sha256Dig(manBytes)

	idxObj := ociIndex{
		SchemaVersion: 2,
		Manifests: []ociDescriptor{{
			MediaType:   "application/vnd.oci.image.manifest.v1+json",
			Digest:      manDig,
			Size:        int64(len(manBytes)),
			Annotations: map[string]string{"org.opencontainers.image.ref.name": "harbor.local/app/demo:v1"},
		}},
	}
	idxBytes, _ := json.Marshal(idxObj)

	ociTar := filepath.Join(tmp, "oci.tar")
	writeTarEntries(t, ociTar, map[string][]byte{
		"oci-layout":                                  []byte(`{"imageLayoutVersion":"1.0.0"}`),
		"index.json":                                  idxBytes,
		"blobs/sha256/" + strings.TrimPrefix(cfgDig, "sha256:"):   cfgBytes,
		"blobs/sha256/" + strings.TrimPrefix(layerDig, "sha256:"): layerBytes,
		"blobs/sha256/" + strings.TrimPrefix(manDig, "sha256:"):   manBytes,
	})

	reg, err := StartEphemeralRegistry(ociTar, "127.0.0.1", "18520-18550", "regtok")
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()

	// Auth check
	rUnauth, err := http.Get("http://" + reg.Endpoint() + "/v2/")
	if err != nil {
		t.Fatal(err)
	}
	rUnauth.Body.Close()
	if rUnauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauth /v2/, got %d", rUnauth.StatusCode)
	}

	// Fetch manifest & blob with Basic auth
	reqMan, _ := http.NewRequest(http.MethodGet, "http://"+reg.Endpoint()+"/v2/harbor.local/app/demo/manifests/v1", nil)
	reqMan.SetBasicAuth("kt", "regtok")
	rMan, err := http.DefaultClient.Do(reqMan)
	if err != nil {
		t.Fatal(err)
	}
	gotMan, _ := io.ReadAll(rMan.Body)
	rMan.Body.Close()
	if rMan.StatusCode != 200 || rMan.Header.Get("Docker-Content-Digest") != manDig || !bytes.Equal(gotMan, manBytes) {
		t.Fatalf("OCI manifest mismatch: status=%d digest=%s", rMan.StatusCode, rMan.Header.Get("Docker-Content-Digest"))
	}

	reqBlob, _ := http.NewRequest(http.MethodGet, "http://"+reg.Endpoint()+"/v2/harbor.local/app/demo/blobs/"+layerDig, nil)
	reqBlob.SetBasicAuth("kt", "regtok")
	rBlob, err := http.DefaultClient.Do(reqBlob)
	if err != nil {
		t.Fatal(err)
	}
	gotLayer, _ := io.ReadAll(rBlob.Body)
	rBlob.Body.Close()
	if rBlob.StatusCode != 200 || !bytes.Equal(gotLayer, layerBytes) {
		t.Fatalf("OCI blob mismatch: status=%d got=%q", rBlob.StatusCode, gotLayer)
	}

	// 2. Build a Docker archive tar and verify synthesized v2 manifest + blob streaming
	dockerMan, _ := json.Marshal([]dockerArchiveItem{{
		Config:   "cfg.json",
		RepoTags: []string{"nginx:1.25"},
		Layers:   []string{"layer0.tar"},
	}})
	dockerTar := filepath.Join(tmp, "docker.tar")
	writeTarEntries(t, dockerTar, map[string][]byte{
		"manifest.json": dockerMan,
		"cfg.json":      cfgBytes,
		"layer0.tar":    layerBytes,
	})

	dReg, err := StartEphemeralRegistry(dockerTar, "127.0.0.1", "18520-18550", "dtok")
	if err != nil {
		t.Fatal(err)
	}
	defer dReg.Close()

	reqDM, _ := http.NewRequest(http.MethodGet, "http://"+dReg.Endpoint()+"/v2/nginx/manifests/1.25", nil)
	reqDM.SetBasicAuth("kt", "dtok")
	rDM, err := http.DefaultClient.Do(reqDM)
	if err != nil {
		t.Fatal(err)
	}
	dmBytes, _ := io.ReadAll(rDM.Body)
	rDM.Body.Close()
	if rDM.StatusCode != 200 {
		t.Fatalf("Docker manifest GET failed: %d", rDM.StatusCode)
	}
	var parsedV2 v2Manifest
	if err := json.Unmarshal(dmBytes, &parsedV2); err != nil || len(parsedV2.Layers) != 1 || parsedV2.Layers[0].Digest != layerDig {
		t.Fatalf("unexpected synthesized docker v2 manifest: %s, err=%v", dmBytes, err)
	}
}

func TestBuildCopyPlanAndImageList(t *testing.T) {
	ledger := &vault.Ledger{
		RegistryCredentials: map[string]vault.RegistryCredential{
			"harbor.rise.io": {Username: "admin", Password: "secret"},
		},
	}

	// Default multi-arch copy
	pl, err := BuildCopyPlan(".", "skopeo", CopyOpts{
		Src:      "docker://a/b:1",
		Dest:     "docker://harbor.rise.io/b:1",
		All:      true,
		Insecure: true,
		UseVault: true,
	}, ledger)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(pl.Args, " ")
	if !strings.Contains(joined, "copy --all") || !strings.Contains(joined, "--dest-creds admin:secret") || !strings.Contains(joined, "--src-tls-verify=false") {
		t.Fatalf("unexpected default copy args: %s", joined)
	}

	// --no-all disables --all
	plNoAll, err := BuildCopyPlan(".", "skopeo", CopyOpts{
		Src:   "docker://a/b:1",
		Dest:  "docker://c/d:1",
		All:   true,
		NoAll: true,
	}, nil)
	if err != nil || plNoAll.AllArch || strings.Contains(strings.Join(plNoAll.Args, " "), "--all") {
		t.Fatalf("expected --no-all to disable --all: %+v err=%v", plNoAll, err)
	}

	// Local tar export defaults to oci-archive when multi-arch
	plTar, err := BuildCopyPlan(".", "skopeo", CopyOpts{
		Src:  "docker://a/b:1",
		Dest: "./out.tar",
		All:  true,
	}, nil)
	if err != nil || plTar.NormDest != "oci-archive:./out.tar" || !plTar.AllArch {
		t.Fatalf("unexpected local tar default: %+v err=%v", plTar, err)
	}

	// --format docker auto-falls back to single arch; explicit --all + --format docker errors
	plDoc, err := BuildCopyPlan(".", "skopeo", CopyOpts{
		Src:       "docker://a/b:1",
		Dest:      "./out.tar",
		All:       true,
		Format:    "docker",
		FormatSet: true,
	}, nil)
	if err != nil || plDoc.AllArch || plDoc.AutoSingleReason == "" {
		t.Fatalf("expected auto single-arch fallback for --format docker: %+v err=%v", plDoc, err)
	}

	if _, err := BuildCopyPlan(".", "skopeo", CopyOpts{
		Src:         "docker://a/b:1",
		Dest:        "./out.tar",
		All:         true,
		ExplicitAll: true,
		Format:      "docker",
		FormatSet:   true,
	}, nil); err == nil {
		t.Fatalf("expected error for explicit --all with --format docker")
	}

	// ParseImageListFile text + dest-prefix + YAML
	tmp := t.TempDir()
	txtList := filepath.Join(tmp, "images.txt")
	_ = os.WriteFile(txtList, []byte("# comment\nnginx:1.25\nquay.io/coreos/etcd:v3.5 harbor.rise.io/k8s/etcd:v3.5\n"), 0644)
	pairs, err := ParseImageListFile(txtList, "docker://harbor.rise.io/mirror")
	if err != nil || len(pairs) != 2 {
		t.Fatalf("ParseImageListFile failed: %+v err=%v", pairs, err)
	}
	if pairs[0].Dest != "docker://harbor.rise.io/mirror/nginx:1.25" || pairs[1].Dest != "docker://harbor.rise.io/k8s/etcd:v3.5" {
		t.Fatalf("unexpected dest prefix mapping: %+v", pairs)
	}
}

func sha256Dig(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

func writeTarEntries(t *testing.T, outPath string, entries map[string][]byte) {
	t.Helper()
	f, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tw := tar.NewWriter(f)
	for name, data := range entries {
		if err := tw.WriteHeader(&tar.Header{
			Name: name,
			Mode: 0644,
			Size: int64(len(data)),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
}
