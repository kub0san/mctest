package provision

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func baseOpts(t *testing.T, url string, content []byte) DownloadOpts {
	t.Helper()
	return DownloadOpts{
		URL:            url,
		DestDir:        t.TempDir(),
		AllowedHosts:   []string{"127.0.0.1"},
		MaxBytes:       1 << 20,
		Timeout:        5 * time.Second,
		HeaderTimeout:  2 * time.Second,
		MaxRetries:     3,
		ExpectedSHA256: sha256Hex(content),
		ExpectedSize:   int64(len(content)),
		Sleeper:        func(time.Duration) {},
	}
}

func tlsServer(t *testing.T, h http.HandlerFunc) (*httptest.Server, *http.Client) {
	t.Helper()
	ts := httptest.NewTLSServer(h)
	t.Cleanup(ts.Close)
	return ts, ts.Client()
}

func TestDownloadVerifiesSHA256AndSize(t *testing.T) {
	content := []byte("server jar bytes")
	ts, client := tlsServer(t, func(w http.ResponseWriter, r *http.Request) { w.Write(content) })

	o := baseOpts(t, ts.URL+"/jar", content)
	o.Client = client
	got, err := DownloadFile(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(got) != sha256Hex(content)+".jar" {
		t.Fatalf("cache path = %s", got)
	}

	o2 := baseOpts(t, ts.URL+"/jar", content)
	o2.Client = client
	o2.ExpectedSHA256 = sha256Hex([]byte("different"))
	if _, err := DownloadFile(context.Background(), o2); err == nil || !strings.Contains(err.Error(), "CHECKSUM_MISMATCH") {
		t.Fatalf("err = %v, want CHECKSUM_MISMATCH", err)
	}
}

func TestDownloadIsAtomic(t *testing.T) {
	content := []byte("abc")
	ts, client := tlsServer(t, func(w http.ResponseWriter, r *http.Request) { w.Write(content) })
	o := baseOpts(t, ts.URL+"/jar", content)
	o.Client = client
	o.ExpectedSHA256 = sha256Hex([]byte("wrong"))
	if _, err := DownloadFile(context.Background(), o); err == nil {
		t.Fatal("expected failure")
	}
	entries, _ := os.ReadDir(o.DestDir)
	if len(entries) != 0 {
		t.Fatalf("failed download left files: %v", entries)
	}
}

func TestHTTPSOnlyAndRedirectPolicy(t *testing.T) {
	var plainHits atomic.Int32
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		plainHits.Add(1)
		w.Write([]byte("x"))
	}))
	defer plain.Close()

	o := baseOpts(t, plain.URL+"/jar", []byte("x"))
	o.Client = plain.Client()
	if _, err := DownloadFile(context.Background(), o); err == nil || !strings.Contains(err.Error(), "HTTPS") {
		t.Fatalf("err = %v, want HTTPS-only rejection", err)
	}
	if plainHits.Load() != 0 {
		t.Fatal("http request must be rejected before hitting the server")
	}

	content := []byte("payload")
	ts, client := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "https://evil.example/stolen", http.StatusFound)
			return
		}
		w.Write(content)
	})

	o2 := baseOpts(t, ts.URL+"/redirect", content)
	o2.Client = client
	if _, err := DownloadFile(context.Background(), o2); err == nil || !strings.Contains(err.Error(), "REDIRECT_DENIED") {
		t.Fatalf("err = %v, want REDIRECT_DENIED for non-allowlisted host", err)
	}

	o3 := baseOpts(t, ts.URL+"/same-host-redirect", content)
	o3.Client = client
	// same-host redirect allowed: /same-host-redirect -> /jar
	got, err := DownloadFile(context.Background(), o3)
	if err != nil {
		t.Fatalf("same-host redirect refused: %v", err)
	}
	if filepath.Base(got) != sha256Hex(content)+".jar" {
		t.Fatalf("got %s", got)
	}

	// A redirect to a host listed in RedirectHosts passes the policy (the
	// connection itself then fails for a nonexistent host - the point is that
	// the failure is NOT the redirect policy).
	redirects, redirectsClient := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://redirect-target.invalid/x", http.StatusFound)
	})
	o4 := baseOpts(t, redirects.URL+"/start", content)
	o4.Client = redirectsClient
	o4.RedirectHosts = []string{"redirect-target.invalid"}
	_, err = DownloadFile(context.Background(), o4)
	if err == nil {
		t.Fatal("expected the connection to the fake host to fail")
	}
	if strings.Contains(err.Error(), "REDIRECT_DENIED") {
		t.Fatalf("allowlisted redirect host was denied: %v", err)
	}
}

func TestDownloadTimeoutsAndMaxBytes(t *testing.T) {
	content := []byte("0123456789")
	slow, slowClient := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(1500 * time.Millisecond)
		w.Write(content)
	})
	o := baseOpts(t, slow.URL+"/jar", content)
	o.Client = slowClient
	o.Timeout = 100 * time.Millisecond
	o.MaxRetries = 0
	if _, err := DownloadFile(context.Background(), o); err == nil {
		t.Fatal("expected timeout")
	}
	entries, _ := os.ReadDir(o.DestDir)
	if len(entries) != 0 {
		t.Fatalf("timeout left files: %v", entries)
	}

	big, bigClient := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write(make([]byte, 4096))
	})
	o2 := baseOpts(t, big.URL+"/jar", content)
	o2.Client = bigClient
	o2.MaxBytes = 1000
	o2.MaxRetries = 0
	if _, err := DownloadFile(context.Background(), o2); err == nil || !strings.Contains(err.Error(), "MAX_BYTES") {
		t.Fatalf("err = %v, want MAX_BYTES", err)
	}
	entries, _ = os.ReadDir(o2.DestDir)
	if len(entries) != 0 {
		t.Fatalf("oversized download left files: %v", entries)
	}
}

func TestRetriesBounded(t *testing.T) {
	var hits atomic.Int32
	content := []byte("retry me")
	ts, client := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n <= 2 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Write(content)
	})
	var sleeps []time.Duration
	o := baseOpts(t, ts.URL+"/jar", content)
	o.Client = client
	o.Sleeper = func(d time.Duration) { sleeps = append(sleeps, d) }
	if _, err := DownloadFile(context.Background(), o); err != nil {
		t.Fatalf("429 twice then 200 must succeed: %v", err)
	}
	if hits.Load() != 3 {
		t.Fatalf("attempts = %d, want 3", hits.Load())
	}
	if len(sleeps) != 2 {
		t.Fatalf("backoff sleeps = %v, want 2", sleeps)
	}
	for i := 1; i < len(sleeps); i++ {
		if sleeps[i] < sleeps[i-1] {
			t.Fatalf("backoff must not shrink: %v", sleeps)
		}
	}

	var notFoundHits atomic.Int32
	nf, nfClient := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
		notFoundHits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	})
	o2 := baseOpts(t, nf.URL+"/jar", content)
	o2.Client = nfClient
	if _, err := DownloadFile(context.Background(), o2); err == nil {
		t.Fatal("expected 404 error")
	}
	if notFoundHits.Load() != 1 {
		t.Fatalf("404 attempts = %d, want exactly 1 (no retry)", notFoundHits.Load())
	}

	alwaysErr := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer alwaysErr.Close()
	o3 := baseOpts(t, alwaysErr.URL+"/jar", content)
	o3.Client = alwaysErr.Client()
	o3.MaxRetries = 3
	if _, err := DownloadFile(context.Background(), o3); err == nil {
		t.Fatal("expected failure after retries")
	}
}

// TestHeaderTimeoutBoundsStalledHeaders (#53): a server that never sends
// response headers must be bounded by HeaderTimeout, much shorter than Timeout.
func TestHeaderTimeoutBoundsStalledHeaders(t *testing.T) {
	content := []byte("never delivered")
	release := make(chan struct{})
	ts, client := tlsServer(t, func(w http.ResponseWriter, r *http.Request) {
		<-release
		w.Write(content)
	})
	t.Cleanup(func() { close(release) })
	o := baseOpts(t, ts.URL+"/jar", content)
	o.Client = client
	o.HeaderTimeout = 100 * time.Millisecond
	o.Timeout = 5 * time.Second
	o.MaxRetries = 0
	start := time.Now()
	_, err := DownloadFile(context.Background(), o)
	if err == nil {
		t.Fatal("stalled headers should fail")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("HeaderTimeout did not bound the header wait: %v", time.Since(start))
	}
}

func TestDiskPreflightBeforeWrite(t *testing.T) {
	content := []byte("needs space")
	ts, client := tlsServer(t, func(w http.ResponseWriter, r *http.Request) { w.Write(content) })
	o := baseOpts(t, ts.URL+"/jar", content)
	o.Client = client
	o.DiskFree = func(dir string) (uint64, error) { return 1, nil } // far below the expected size
	if _, err := DownloadFile(context.Background(), o); err == nil || !strings.Contains(err.Error(), "DISK_SPACE") {
		t.Fatalf("err = %v, want DISK_SPACE", err)
	}
	entries, _ := os.ReadDir(o.DestDir)
	if len(entries) != 0 {
		t.Fatalf("preflight failure must create nothing: %v", entries)
	}
}
