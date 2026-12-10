package tx

import (
	"archive/tar"
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseBackupAndExtractTar(t *testing.T) {
	var tarBuf bytes.Buffer
	tw := tar.NewWriter(&tarBuf)
	content := []byte("server ntp.aliyun.com iburst\n")
	if err := tw.WriteHeader(&tar.Header{
		Name: "etc/chrony.conf",
		Mode: 0644,
		Size: int64(len(content)),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	_ = tw.Close()

	stdout := "META|/etc/chrony.conf|29|1700000000\nABSENT|/etc/localtime\nTAR_BEGIN\n" +
		base64.StdEncoding.EncodeToString(tarBuf.Bytes()) + "\nTAR_END\n"

	meta, absent, b64 := parseBackupOutput(stdout)
	if len(meta) != 1 || meta[0].Path != "/etc/chrony.conf" || meta[0].Size != 29 {
		t.Fatalf("unexpected meta: %+v", meta)
	}
	if len(absent) != 1 || absent[0] != "/etc/localtime" {
		t.Fatalf("unexpected absent: %v", absent)
	}

	rawTar, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	destBase := filepath.Join(tmp, "backup", "time", "node1", "20261210-000001")
	if err := extractTarToDir(rawTar, destBase); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(destBase, "etc", "chrony.conf"))
	if err != nil || string(got) != string(content) {
		t.Fatalf("extracted mismatch: got %q, err=%v", got, err)
	}

	meta[0].Host = "node1"
	if err := writeManifest(destBase, "node1", "20261210-000001", meta); err != nil {
		t.Fatal(err)
	}
	mRaw, err := os.ReadFile(filepath.Join(destBase, "MANIFEST.txt"))
	if err != nil {
		t.Fatal(err)
	}
	wantLine := "node1 /etc/chrony.conf size=29 mtime=1700000000 run=20261210-000001"
	if !strings.Contains(string(mRaw), wantLine) {
		t.Fatalf("MANIFEST mismatch: got %q", string(mRaw))
	}

	sums, err := ListBackups(tmp)
	if err != nil || len(sums) != 1 || sums[0].Service != "time" || sums[0].HostCount != 1 || sums[0].FileCount != 1 {
		t.Fatalf("unexpected ListBackups: %+v, err=%v", sums, err)
	}

	files, runID, err := ShowBackup(tmp, "time", "")
	if err != nil || runID != "20261210-000001" || len(files) != 1 || files[0] != "node1/20261210-000001/etc/chrony.conf" {
		t.Fatalf("unexpected ShowBackup: files=%v run=%q err=%v", files, runID, err)
	}

	plan, _, err := CollectRestorePlan(tmp, "time", "", "node*")
	if err != nil || len(plan["node1"]) != 1 || plan["node1"][0].RemotePath != "/etc/chrony.conf" {
		t.Fatalf("unexpected CollectRestorePlan: %+v, err=%v", plan, err)
	}
}

func TestBuildLineDiff(t *testing.T) {
	d := buildLineDiff("/etc/chrony.conf", "server a\n", "server b\n", false)
	if !strings.Contains(d, "- server a") || !strings.Contains(d, "+ server b") {
		t.Fatalf("unexpected diff:\n%s", d)
	}
	dNew := buildLineDiff("/etc/new.conf", "", "line1\n", true)
	if !strings.Contains(dNew, "--- /dev/null") || !strings.Contains(dNew, "+ line1") {
		t.Fatalf("unexpected new file diff:\n%s", dNew)
	}
}
