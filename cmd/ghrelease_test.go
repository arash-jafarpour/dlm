package cmd

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/arash-jafarpour/dlm/config"
)

// hexSHA256 returns the lowercase hex digest of a blob.
func hexSHA256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// swapGHAPI points the release-lookup base at url for the duration of the
// test.
func swapGHAPI(t *testing.T, url string) {
	t.Helper()
	prev := ghAPIBase
	ghAPIBase = url
	t.Cleanup(func() { ghAPIBase = prev })
}

// archiveName is the GoReleaser asset name for the running platform, with
// the requested archive extension.
func archiveName(ext string) string {
	return fmt.Sprintf("dlm_%s_%s.%s", runtime.GOOS, runtime.GOARCH, ext)
}

// makeTarGz builds a tar.gz archive containing a single "dlm" entry.
func makeTarGz(t *testing.T, binary []byte) []byte {
	t.Helper()
	buf := &bytes.Buffer{}
	gz := gzip.NewWriter(buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{
		Name: "dlm",
		Mode: 0o755,
		Size: int64(len(binary)),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(binary); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// makeZip builds a zip archive containing a single "dlm" entry.
func makeZip(t *testing.T, binary []byte) []byte {
	t.Helper()
	buf := &bytes.Buffer{}
	zw := zip.NewWriter(buf)
	zf, err := zw.Create("dlm")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := zf.Write(binary); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// fakeReleaseServer serves the /releases/latest JSON for a release with one
// archive asset and its .sha256 sidecar, both locally hosted. Sidecar
// content can be overridden for tamper tests.
type fakeReleaseServer struct {
	archive        []byte
	archiveName    string
	tag            string
	sidecarContent string

	srv *httptest.Server
}

func newFakeReleaseServer(t *testing.T, archiveName string, tag string, archive []byte, sidecar string) *fakeReleaseServer {
	t.Helper()
	if sidecar == "" {
		sidecar = hexSHA256(archive) + "  " + archiveName + "\n"
	}
	f := &fakeReleaseServer{archive: archive, archiveName: archiveName, tag: tag, sidecarContent: sidecar}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/" + repoSlug + "/releases/latest":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(ghRelease{
				TagName: f.tag,
				Name:    "dlm " + f.tag,
				Body:    "release notes",
				Assets: []ghAsset{
					{
						Name:               f.archiveName,
						Size:               int64(len(f.archive)),
						BrowserDownloadURL: f.srv.URL + "/" + f.archiveName,
					},
					{
						Name:               f.archiveName + ".sha256",
						Size:               int64(len(f.sidecarContent)),
						BrowserDownloadURL: f.srv.URL + "/" + f.archiveName + ".sha256",
					},
				},
			})
		case "/" + f.archiveName + ".sha256":
			_, _ = w.Write([]byte(f.sidecarContent))
		case "/" + f.archiveName:
			_, _ = w.Write(f.archive)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// fetchFake is a shorthand: swap the API base to the fake server and fetch.
func fetchFake(t *testing.T, f *fakeReleaseServer) *ghRelease {
	t.Helper()
	swapGHAPI(t, f.srv.URL)
	rel, err := fetchLatestRelease(repoSlug, config.Default())
	if err != nil {
		t.Fatalf("fetchLatestRelease: %v", err)
	}
	return rel
}

func TestFetchLatestReleaseParses(t *testing.T) {
	f := newFakeReleaseServer(t, archiveName("tar.gz"), "v1.2.3", []byte{1}, "")
	rel := fetchFake(t, f)
	if rel.TagName != "v1.2.3" {
		t.Errorf("TagName = %q, want v1.2.3", rel.TagName)
	}
	if len(rel.Assets) != 2 {
		t.Errorf("assets = %d, want 2 (archive + checksum sidecar)", len(rel.Assets))
	}
}

func TestFetchLatestReleaseRateLimited(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	swapGHAPI(t, srv.URL)

	_, err := fetchLatestRelease(repoSlug, config.Default())
	if err == nil || !strings.Contains(err.Error(), "rate limit") {
		t.Fatalf("expected a rate-limit error, got %v", err)
	}
}

func TestAssetForPlatformMatches(t *testing.T) {
	release := &ghRelease{
		TagName: "v1.0.0",
		Assets: []ghAsset{
			{Name: "dlm_darwin_arm64.tar.gz"},
			{Name: "dlm_windows_amd64.zip"},
		},
	}
	if _, err := release.assetForPlatform(); err != nil {
		// This host's platform is not in the fixture; install it and retry.
		release.Assets = append(release.Assets, ghAsset{Name: archiveName("tar.gz")})
		if _, err := release.assetForPlatform(); err != nil {
			t.Fatalf("assetForPlatform: %v", err)
		}
	}
}

func TestChecksumForFormats(t *testing.T) {
	payloadSum := hexSHA256([]byte("payload"))
	layouts := []string{
		payloadSum + "  target.tar.gz\n", // "hex  name" list format
		payloadSum + "\n",                // bare single-line file
		"# comment\n" + payloadSum + "  target.tar.gz\n",
		payloadSum + "  other.tar.gz\n" + payloadSum + "  target.tar.gz\n",
	}
	for i, contents := range layouts {
		contents := contents
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(contents))
		}))
		release := &ghRelease{
			TagName: "v1",
			Assets: []ghAsset{{
				Name:               "target.tar.gz.sha256",
				BrowserDownloadURL: srv.URL + "/sums",
			}},
		}
		got, err := release.checksumFor("target.tar.gz", config.Default())
		if err != nil {
			t.Errorf("case %d: checksumFor: %v", i, err)
			srv.Close()
			continue
		}
		if got != payloadSum {
			t.Errorf("case %d: checksum = %q, want %q", i, got, payloadSum)
		}
		srv.Close()
	}
}

func TestInstallAssetReplacesBinary(t *testing.T) {
	newBin := []byte("new binary v1")
	archive := makeTarGz(t, newBin)
	f := newFakeReleaseServer(t, archiveName("tar.gz"), "v1.0.0", archive, "")

	rel := fetchFake(t, f)
	exe := exeWithContent(t, []byte("old binary v0"))

	if err := installAsset(rel, exe, config.Default()); err != nil {
		t.Fatalf("installAsset: %v", err)
	}

	got, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, newBin) {
		t.Errorf("binary = %q, want %q", got, newBin)
	}
	info, err := os.Stat(exe)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Errorf("mode = %o, want 755", info.Mode().Perm())
	}

	// No staging files may be left behind.
	entries, _ := os.ReadDir(filepath.Dir(exe))
	if len(entries) != 1 {
		t.Errorf("leftover files after update: %v", entries)
	}
}

func TestInstallAssetHandlesZip(t *testing.T) {
	newBin := []byte("zipped new binary")
	archive := makeZip(t, newBin)
	f := newFakeReleaseServer(t, archiveName("zip"), "v9.9.9", archive, "")

	rel := fetchFake(t, f)
	exe := exeWithContent(t, []byte("old"))

	if err := installAsset(rel, exe, config.Default()); err != nil {
		t.Fatalf("installAsset: %v", err)
	}
	if got, _ := os.ReadFile(exe); !bytes.Equal(got, newBin) {
		t.Errorf("binary = %q, want %q", got, newBin)
	}
}

func TestInstallAssetRejectsChecksumMismatch(t *testing.T) {
	archive := makeTarGz(t, []byte("tamper target"))
	f := newFakeReleaseServer(t, archiveName("tar.gz"), "v1.0.0", archive,
		hexSHA256([]byte("wrong payload"))+"  "+archiveName("tar.gz")+"\n")

	rel := fetchFake(t, f)
	exe := exeWithContent(t, []byte("old binary"))

	err := installAsset(rel, exe, config.Default())
	if err == nil || !strings.Contains(err.Error(), "sha256 mismatch") {
		t.Fatalf("expected a sha256 mismatch error, got %v", err)
	}
	// The existing binary must be untouched, no staging leftovers.
	if got, _ := os.ReadFile(exe); !bytes.Equal(got, []byte("old binary")) {
		t.Errorf("running binary was modified: %q", got)
	}
	entries, _ := os.ReadDir(filepath.Dir(exe))
	if len(entries) != 1 {
		t.Errorf("leftover files after failed update: %v", entries)
	}
}

// exeWithContent writes a fake installed binary and returns its path.
func exeWithContent(t *testing.T, content []byte) string {
	t.Helper()
	dir := t.TempDir()
	exe := filepath.Join(dir, "dlm")
	if err := os.WriteFile(exe, content, 0o755); err != nil {
		t.Fatal(err)
	}
	return exe
}

// withVersion pins the running build's version for the release-check tests and
// restores the injected value afterwards.
func withVersion(t *testing.T, v string) {
	t.Helper()
	prev := version
	version = v
	t.Cleanup(func() { version = prev })
}

func TestCheckForUpdateOffersNewerRelease(t *testing.T) {
	archive := makeTarGz(t, []byte("bin"))
	f := newFakeReleaseServer(t, archiveName("tar.gz"), "v1.1.0", archive, "")
	swapGHAPI(t, f.srv.URL)
	withVersion(t, "v1.0.0")

	got, err := checkForUpdate(config.Default())
	if err != nil {
		t.Fatalf("checkForUpdate: %v", err)
	}
	if got != "1.1.0" {
		t.Errorf("offered version = %q, want 1.1.0", got)
	}
}

func TestCheckForUpdateSilentWhenCurrentOrDev(t *testing.T) {
	archive := makeTarGz(t, []byte("bin"))
	f := newFakeReleaseServer(t, archiveName("tar.gz"), "v1.0.0", archive, "")
	swapGHAPI(t, f.srv.URL)

	// Same version: nothing to offer.
	withVersion(t, "v1.0.0")
	got, err := checkForUpdate(config.Default())
	if err != nil || got != "" {
		t.Fatalf("current build: got (%q, %v), want no offer and no error", got, err)
	}

	// A development build must not even reach GitHub, so a dead endpoint is
	// harmless: this is the "never nag" path for unreleased builds.
	withVersion(t, "dev")
	swapGHAPI(t, "http://127.0.0.1:1")
	got, err = checkForUpdate(config.Default())
	if err != nil || got != "" {
		t.Fatalf("dev build: got (%q, %v), want no offer and no error", got, err)
	}
}

func TestInstallUpdateToReplacesBinary(t *testing.T) {
	newBin := []byte("new binary v1.1")
	archive := makeTarGz(t, newBin)
	f := newFakeReleaseServer(t, archiveName("tar.gz"), "v1.1.0", archive, "")
	swapGHAPI(t, f.srv.URL)
	withVersion(t, "v1.0.0")

	exe := exeWithContent(t, []byte("old binary v1.0"))
	got, err := installUpdateTo(exe, config.Default())
	if err != nil {
		t.Fatalf("installUpdateTo: %v", err)
	}
	if got != "1.1.0" {
		t.Errorf("installed version = %q, want 1.1.0", got)
	}
	if content, err := os.ReadFile(exe); err != nil || !bytes.Equal(content, newBin) {
		t.Errorf("binary = %q (err %v), want %q", content, err, newBin)
	}
}

func TestInstallUpdateToRejectsCurrentBuild(t *testing.T) {
	archive := makeTarGz(t, []byte("bin"))
	f := newFakeReleaseServer(t, archiveName("tar.gz"), "v1.0.0", archive, "")
	swapGHAPI(t, f.srv.URL)
	withVersion(t, "v1.0.0")

	exe := exeWithContent(t, []byte("old"))
	if _, err := installUpdateTo(exe, config.Default()); err == nil || !strings.Contains(err.Error(), "up to date") {
		t.Fatalf("expected an up-to-date error, got %v", err)
	}
}

// TestFetchLatestReleaseUsesConfiguredProxy points the API base at a
// non-routable host and serves the release from a local forward proxy, so the
// call only succeeds when it routes through cfg.Proxy.
func TestFetchLatestReleaseUsesConfiguredProxy(t *testing.T) {
	type proxiedRequest struct {
		host string
		path string
	}
	seen := make(chan proxiedRequest, 1)
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case seen <- proxiedRequest{host: r.URL.Host, path: r.URL.Path}:
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ghRelease{TagName: "v9.9.9"})
	}))
	defer proxySrv.Close()

	cfg := config.Default()
	cfg.Proxy = proxySrv.URL
	swapGHAPI(t, "http://github.invalid")

	rel, err := fetchLatestRelease(repoSlug, cfg)
	if err != nil {
		t.Fatalf("fetchLatestRelease through proxy: %v", err)
	}
	if rel.TagName != "v9.9.9" {
		t.Errorf("TagName = %q, want v9.9.9", rel.TagName)
	}

	select {
	case req := <-seen:
		if req.host != "github.invalid" {
			t.Errorf("proxy saw host %q, want github.invalid", req.host)
		}
		if want := "/repos/" + repoSlug + "/releases/latest"; req.path != want {
			t.Errorf("proxy saw path %q, want %q", req.path, want)
		}
	default:
		t.Fatal("proxy did not receive the release API request")
	}
}
