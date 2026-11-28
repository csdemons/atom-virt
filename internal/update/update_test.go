package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestCompare(t *testing.T) {
	cases := []struct {
		a, b string
		want int
	}{
		{"1.10.0", "1.9.0", 1}, // the case string comparison gets wrong
		{"v1.3.0", "1.3.0", 0},
		{"1.2.9", "1.2.10", -1},
		{"2.0", "1.99.99", 1},
		{"1.0.0-rc1", "1.0.0", 0},
		{"0.9", "0.9.0", 0},
	}
	for _, c := range cases {
		if got := Compare(c.a, c.b); got != c.want {
			t.Errorf("Compare(%q,%q) = %d, want %d", c.a, c.b, got, c.want)
		}
	}
}

func TestLatestAndPick(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/owner/repo/releases/latest" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		fmt.Fprint(w, `{
			"tag_name":"v1.4.0",
			"html_url":"https://example/rel",
			"body":"notes",
			"assets":[
				{"name":"atom-virt-1.4.0.tar.gz","browser_download_url":"http://x/tar"},
				{"name":"atom-virt_1.4.0_amd64.deb","browser_download_url":"http://x/deb","size":10}
			]
		}`)
	}))
	defer srv.Close()

	c := New("owner/repo")
	c.BaseURL = srv.URL
	c.HTTP = srv.Client()

	rel, err := c.Latest(context.Background())
	if err != nil {
		t.Fatalf("latest: %v", err)
	}
	if Version(rel.Tag) != "1.4.0" {
		t.Fatalf("tag = %q", rel.Tag)
	}
	asset, err := PickDeb(rel)
	if err != nil {
		t.Fatalf("pick: %v", err)
	}
	if asset.Name != "atom-virt_1.4.0_amd64.deb" {
		t.Fatalf("picked %q", asset.Name)
	}
}

func TestPickDebMissing(t *testing.T) {
	if _, err := PickDeb(Release{Tag: "v1", Assets: []Asset{{Name: "x.tar.gz"}}}); err == nil {
		t.Fatal("expected an error when the release has no deb")
	}
}

func TestDownloadVerifiesDigest(t *testing.T) {
	body := []byte("package-bytes")
	sum := sha256.Sum256(body)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write(body)
	}))
	defer srv.Close()

	dir := t.TempDir()
	c := New("o/r")
	c.HTTP = srv.Client()

	good := Asset{Name: "atom-virt_1.0.0_amd64.deb", URL: srv.URL,
		Digest: "sha256:" + hex.EncodeToString(sum[:])}
	path, err := c.Download(context.Background(), good, dir)
	if err != nil {
		t.Fatalf("download: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("file not written: %v", err)
	}

	bad := good
	bad.Digest = "sha256:0000000000000000000000000000000000000000000000000000000000000000"
	if _, err := c.Download(context.Background(), bad, dir); err == nil {
		t.Fatal("a corrupted download must be rejected")
	}
	if _, err := os.Stat(filepath.Join(dir, bad.Name)); err == nil {
		t.Fatal("the rejected file was left on disk")
	}
}

func TestCompareWithPrefixes(t *testing.T) {
	if Compare("v1.2.3", "1.2.3") != 0 {
		t.Fatal("the v prefix must not change the comparison")
	}
}
