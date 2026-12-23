package provision

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fakeJDK lays out a JDK-like directory with a release file.
func fakeJDK(t *testing.T, root, name, version, implementor string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", "java.exe"), []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	release := "JAVA_VERSION=\"" + version + "\"\nIMPLEMENTOR=\"" + implementor + "\"\n"
	if err := os.WriteFile(filepath.Join(dir, "release"), []byte(release), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestDetectToolsJavaNeverRedownloads(t *testing.T) {
	tools := t.TempDir()
	fakeJDK(t, tools, "zulu25", "25.0.5.1", "Azul Systems, Inc.")
	fakeJDK(t, tools, "jdk-21", "21.0.13.1", "Eclipse Adoptium")

	var apiHits int
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { apiHits++ }))
	defer ts.Close()

	m := NewJavaMgr([]string{tools}, filepath.Join(t.TempDir(), "java"))
	m.apiBase = ts.URL
	m.Client = ts.Client()
	got, err := m.Detect()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("detected %d runtimes, want 2: %+v", len(got), got)
	}
	if apiHits != 0 {
		t.Fatalf("Detect hit the Adoptium API %d times; local JDKs must never be re-downloaded", apiHits)
	}
	byMajor := map[int]JavaRuntime{}
	for _, r := range got {
		byMajor[r.Major] = r
	}
	if !strings.Contains(byMajor[25].Implementor, "Azul") || byMajor[25].Managed {
		t.Fatalf("zulu25 = %+v", byMajor[25])
	}
	if !strings.Contains(byMajor[21].Implementor, "Adoptium") {
		t.Fatalf("jdk-21 = %+v", byMajor[21])
	}
}

func TestResolvePrefersHighestGE(t *testing.T) {
	tools := t.TempDir()
	fakeJDK(t, tools, "zulu25", "25.0.5.1", "Azul Systems, Inc.")
	fakeJDK(t, tools, "jdk-21", "21.0.13.1", "Eclipse Adoptium")
	m := NewJavaMgr([]string{tools}, filepath.Join(t.TempDir(), "java"))

	if r, err := m.Resolve(21); err != nil || r.Major != 25 {
		t.Fatalf("Resolve(21) = %+v %v, want major 25", r, err)
	}
	if r, err := m.Resolve(25); err != nil || r.Major != 25 {
		t.Fatalf("Resolve(25) = %+v %v", r, err)
	}
	if _, err := m.Resolve(26); err == nil || !strings.Contains(err.Error(), "JAVA_MISSING") {
		t.Fatalf("Resolve(26) err = %v, want JAVA_MISSING", err)
	}
}

// jdkZip builds a minimal JDK zip with a release file.
func jdkZip(t *testing.T, version, implementor string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	entries := map[string]string{
		"jdk-25-test/release":  "JAVA_VERSION=\"" + version + "\"\nIMPLEMENTOR=\"" + implementor + "\"\n",
		"jdk-25-test/bin/java.exe": "fake",
	}
	for name, content := range entries {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(content))
	}
	zw.Close()
	return buf.Bytes()
}

// TestInstallAdoptiumFollowsGitHubAssetRedirect (#166): the Adoptium asset link
// is on github.com and answers 302 to the release-asset CDN. The download must
// follow that redirect, while any other host stays denied.
func TestInstallAdoptiumFollowsGitHubAssetRedirect(t *testing.T) {
	jdk := jdkZip(t, "25.0.5.1", "Eclipse Adoptium")
	checksum := sha256Hex(jdk)
	const assetHost = "release-assets.githubusercontent.com"
	const assetPath = "/adoptium/temurin25-binaries/releases/download/jdk.zip"
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v3/assets/latest/25/hotspot"):
			json.NewEncoder(w).Encode([]map[string]any{{
				"binary": map[string]any{"package": map[string]any{
					"link":     "https://github.com" + assetPath,
					"checksum": checksum,
					"name":     "OpenJDK25U-jdk_x64_windows_hotspot.zip",
					"size":     len(jdk),
				}},
				"release_name": "jdk-25.0.5.1+2",
			}})
		case r.Host == "github.com" && r.URL.Path == assetPath:
			http.Redirect(w, r, "https://"+assetHost+"/real/jdk.zip", http.StatusFound)
		case r.Host == assetHost && r.URL.Path == "/real/jdk.zip":
			w.Write(jdk)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	// Every host name in the fake chain resolves to the test server: only the
	// redirect policy sees the real host names.
	tr := ts.Client().Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, ts.Listener.Addr().String())
	}
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}

	cache := filepath.Join(t.TempDir(), "java")
	m := NewJavaMgr(nil, cache)
	m.apiBase = ts.URL
	m.Client = &http.Client{Transport: tr}
	m.DiskFree = func(string) (uint64, error) { return 1 << 40, nil }

	if _, err := m.InstallAdoptium(context.Background(), 25); err != nil {
		t.Fatalf("InstallAdoptium over the GitHub asset redirect: %v", err)
	}
}

func TestInstallUsesVerifiedArchive(t *testing.T) {
	jdk := jdkZip(t, "25.0.5.1", "Eclipse Adoptium")
	checksum := sha256Hex(jdk)
	var downloadHits int
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/v3/assets/latest/25/hotspot"):
			json.NewEncoder(w).Encode([]map[string]any{{
				"binary": map[string]any{"package": map[string]any{
					"link":     "https://" + r.Host + "/jdk.zip",
					"checksum": checksum,
					"name":     "OpenJDK25U-jdk_x64_windows_hotspot.zip",
				}},
				"release_name": "jdk-25.0.5.1+2",
			}})
		case r.URL.Path == "/jdk.zip":
			downloadHits++
			w.Write(jdk)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	cache := filepath.Join(t.TempDir(), "java")
	m := NewJavaMgr(nil, cache)
	m.apiBase = ts.URL
	m.Client = ts.Client()
	m.DiskFree = func(string) (uint64, error) { return 1 << 40, nil }

	rt, err := m.InstallAdoptium(context.Background(), 25)
	if err != nil {
		t.Fatal(err)
	}
	if rt.Major != 25 || !rt.Managed || !strings.Contains(rt.Implementor, "Adoptium") {
		t.Fatalf("runtime = %+v", rt)
	}
	if _, err := os.Stat(filepath.Join(rt.Path, "bin", "java.exe")); err != nil {
		t.Fatalf("extracted runtime missing java.exe: %v", err)
	}
	if downloadHits != 1 {
		t.Fatalf("download hits = %d", downloadHits)
	}

	// Checksum mismatch: nothing may be extracted into cache\java\.
	checksum = sha256Hex([]byte("different content"))
	badCache := filepath.Join(t.TempDir(), "java")
	m2 := NewJavaMgr(nil, badCache)
	m2.apiBase = ts.URL
	m2.Client = ts.Client()
	m2.DiskFree = func(string) (uint64, error) { return 1 << 40, nil }
	if _, err := m2.InstallAdoptium(context.Background(), 25); err == nil {
		t.Fatal("checksum mismatch must fail")
	}
	entries, _ := os.ReadDir(badCache)
	for _, e := range entries {
		if e.Name() != "downloads" { // the download cache dir is legitimate; a runtime dir is not
			t.Fatalf("failed install left entries: %v", entries)
		}
	}
}
