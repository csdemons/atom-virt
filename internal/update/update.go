// Package update checks GitHub releases and installs a newer .deb.
//
// The panel and the CLI share it: the panel only asks "is there a newer
// version", while installing needs root and is done by `atom-virt -update`,
// which the packaged timer or an operator runs.
package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ErrNotFound reports that a release has no asset for this architecture.
var ErrNotFound = fmt.Errorf("asset not found")

// Asset is one file attached to a release.
type Asset struct {
	Name   string `json:"name"`
	URL    string `json:"browser_download_url"`
	Size   int64  `json:"size"`
	Digest string `json:"digest"` // "sha256:..." when GitHub provides it
}

// Release is the part of the GitHub API we use.
type Release struct {
	Tag         string    `json:"tag_name"`
	Name        string    `json:"name"`
	Body        string    `json:"body"`
	URL         string    `json:"html_url"`
	PublishedAt time.Time `json:"published_at"`
	Assets      []Asset   `json:"assets"`
}

// Version strips the leading v so tags and binaries compare as numbers.
func Version(tag string) string {
	return strings.TrimPrefix(strings.TrimSpace(tag), "v")
}

// Compare returns -1, 0 or 1 for a<b, a==b, a>b. It compares dotted numbers
// only: 1.10.0 is newer than 1.9.0, which string comparison gets wrong.
func Compare(a, b string) int {
	an, bn := numbers(Version(a)), numbers(Version(b))
	for i := 0; i < len(an) || i < len(bn); i++ {
		var x, y int
		if i < len(an) {
			x = an[i]
		}
		if i < len(bn) {
			y = bn[i]
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

func numbers(v string) []int {
	// A pre-release suffix ("1.2.0-rc1") compares as the release it precedes:
	// everything after the first dash is ignored on purpose.
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			n = 0
		}
		out = append(out, n)
	}
	return out
}

// Client talks to the GitHub releases API.
type Client struct {
	Repo      string // owner/name
	HTTP      *http.Client
	BaseURL   string // for tests; defaults to the public API
	Token     string
	UserAgent string
}

// New builds a client for a repository.
func New(repo string) *Client {
	return &Client{
		Repo:      repo,
		HTTP:      &http.Client{Timeout: 20 * time.Second},
		BaseURL:   "https://api.github.com",
		UserAgent: "atom-virt-updater",
	}
}

// Latest returns the newest published (non-draft, non-prerelease) release.
func (c *Client) Latest(ctx context.Context) (Release, error) {
	if c.Repo == "" {
		return Release{}, fmt.Errorf("update: repository is not configured")
	}
	base := c.BaseURL
	if base == "" {
		base = "https://api.github.com"
	}
	url := fmt.Sprintf("%s/repos/%s/releases/latest", base, c.Repo)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return Release{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", c.UserAgent)
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}

	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return Release{}, fmt.Errorf("check releases: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Release{}, fmt.Errorf("check releases: HTTP %d", resp.StatusCode)
	}

	var rel Release
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&rel); err != nil {
		return Release{}, fmt.Errorf("parse release: %w", err)
	}
	return rel, nil
}

// PickDeb finds the amd64 package in a release.
func PickDeb(rel Release) (Asset, error) {
	for _, a := range rel.Assets {
		if strings.HasSuffix(a.Name, "_amd64.deb") {
			return a, nil
		}
	}
	return Asset{}, fmt.Errorf("%w: no amd64 .deb in %s", ErrNotFound, rel.Tag)
}

// Download saves the asset into dir and verifies its digest when GitHub
// publishes one. A tampered or truncated download must never reach dpkg.
func (c *Client) Download(ctx context.Context, a Asset, dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, filepath.Base(a.Name))

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", c.UserAgent)
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}

	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("download %s: %w", a.Name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download %s: HTTP %d", a.Name, resp.StatusCode)
	}

	f, err := os.Create(path)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, hash), resp.Body); err != nil {
		f.Close()
		os.Remove(path)
		return "", fmt.Errorf("download %s: %w", a.Name, err)
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return "", err
	}

	if want, ok := digestValue(a.Digest); ok {
		got := hex.EncodeToString(hash.Sum(nil))
		if !strings.EqualFold(got, want) {
			os.Remove(path)
			return "", fmt.Errorf("checksum mismatch for %s: got %s, want %s", a.Name, got, want)
		}
	}
	return path, nil
}

func digestValue(d string) (string, bool) {
	if d == "" {
		return "", false
	}
	parts := strings.SplitN(d, ":", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "sha256") {
		return "", false
	}
	return parts[1], true
}

// Runner runs a command; dpkg and systemctl are what an install needs.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// Install puts the package on the system and restarts the service.
func Install(ctx context.Context, run Runner, debPath string) error {
	if out, err := run.Run(ctx, "dpkg", "-i", debPath); err != nil {
		return fmt.Errorf("dpkg -i: %v: %s", err, strings.TrimSpace(string(out)))
	}
	// try-restart: if the unit is not running we do not start it here.
	if out, err := run.Run(ctx, "systemctl", "try-restart", "atom-virt.service"); err != nil {
		return fmt.Errorf("systemctl try-restart: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
