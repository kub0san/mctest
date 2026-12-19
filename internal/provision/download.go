package provision

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"
)

// DownloadOpts configures one hardened download.
type DownloadOpts struct {
	URL            string
	DestDir        string
	AllowedHosts   []string
	RedirectHosts  []string // additional hosts a redirect may target (e.g. GitHub asset CDNs)
	Headers        map[string]string
	MaxBytes       int64
	Timeout        time.Duration
	HeaderTimeout  time.Duration
	MaxRetries     int
	ExpectedSHA256 string
	ExpectedSize   int64
	Client         *http.Client
	Sleeper        func(time.Duration)
	DiskFree       func(dir string) (uint64, error)
}

var errRedirectDenied = errors.New("redirect denied by policy")

// DownloadFile fetches URL over HTTPS into DestDir as <sha256>.jar:
// host allowlist + redirect policy, overall timeout, streamed .part file,
// sha256+size verification, atomic rename, bounded retries with backoff, and
// cleanup on every error path. Returns the final path.
func DownloadFile(ctx context.Context, o DownloadOpts) (string, error) {
	u, err := url.Parse(o.URL)
	if err != nil {
		return "", fmt.Errorf("INVALID_URL: %w", err)
	}
	if u.Scheme != "https" {
		return "", fmt.Errorf("HTTPS_ONLY: %q", o.URL)
	}
	hostAllowed := func(h string) bool {
		if len(o.AllowedHosts) == 0 {
			return false
		}
		for _, a := range o.AllowedHosts {
			if h == a {
				return true
			}
		}
		return false
	}
	if !hostAllowed(u.Hostname()) {
		return "", fmt.Errorf("HOST_NOT_ALLOWED: %q", u.Hostname())
	}
	if !isSHA256Hex(o.ExpectedSHA256) {
		return "", fmt.Errorf("INVALID_REQUEST: expected sha256 %q is not 64 hex chars", o.ExpectedSHA256)
	}

	final := filepath.Join(o.DestDir, o.ExpectedSHA256+".jar")
	if fi, err := os.Stat(final); err == nil && fi.Mode().IsRegular() {
		if sum, herr := fileSHA256Hex(final); herr == nil && sum == o.ExpectedSHA256 {
			return final, nil // content-addressed cache hit, verified
		}
	}
	if err := os.MkdirAll(o.DestDir, 0o755); err != nil {
		return "", err
	}

	diskFree := o.DiskFree
	if diskFree == nil {
		diskFree = defaultDiskFree
	}
	free, err := diskFree(o.DestDir)
	if err != nil {
		return "", err
	}
	if free < uint64(o.ExpectedSize)+1<<20 {
		return "", fmt.Errorf("DISK_SPACE: %d bytes free, need %d", free, o.ExpectedSize)
	}

	base := o.Client
	if base == nil {
		base = &http.Client{}
	}
	client := *base
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errRedirectDenied
		}
		host := req.URL.Hostname()
		allowed := hostAllowed(host)
		if !allowed {
			for _, h := range o.RedirectHosts {
				if host == h {
					allowed = true
					break
				}
			}
		}
		if req.URL.Scheme != "https" || !allowed {
			return errRedirectDenied
		}
		return nil
	}

	sleeper := o.Sleeper
	if sleeper == nil {
		sleeper = time.Sleep
	}
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()

	var lastErr error
	for attempt := 0; attempt <= o.MaxRetries; attempt++ {
		if attempt > 0 {
			sleeper(time.Duration(1<<uint(attempt-1)) * 250 * time.Millisecond)
		}
		path, retryable, err := downloadAttempt(ctx, &client, o, final)
		if err == nil {
			return path, nil
		}
		lastErr = err
		if !retryable {
			return "", err
		}
	}
	return "", fmt.Errorf("after %d attempts: %w", o.MaxRetries+1, lastErr)
}

func downloadAttempt(ctx context.Context, client *http.Client, o DownloadOpts, final string) (string, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, o.URL, nil)
	if err != nil {
		return "", false, err
	}
	for k, v := range o.Headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, errRedirectDenied) {
			return "", false, fmt.Errorf("REDIRECT_DENIED: %w", err)
		}
		return "", true, err // network error: retryable
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return "", true, fmt.Errorf("HTTP_%d: %s", resp.StatusCode, o.URL)
	case resp.StatusCode == http.StatusNotFound:
		return "", false, fmt.Errorf("PROVISIONING_FAILED: HTTP 404 for %s", o.URL)
	case resp.StatusCode != http.StatusOK:
		return "", false, fmt.Errorf("HTTP_%d: %s", resp.StatusCode, o.URL)
	}

	part := final + ".part." + fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	f, err := os.Create(part)
	if err != nil {
		return "", false, err
	}
	cleanup := func() {
		f.Close()
		os.Remove(part)
	}

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, o.MaxBytes+1))
	if err != nil {
		cleanup()
		return "", true, err // truncated stream: retryable
	}
	if n > o.MaxBytes {
		cleanup()
		return "", false, fmt.Errorf("MAX_BYTES: download exceeded %d bytes", o.MaxBytes)
	}
	if o.ExpectedSize > 0 && n != o.ExpectedSize {
		cleanup()
		return "", false, fmt.Errorf("CHECKSUM_MISMATCH: size %d, expected %d", n, o.ExpectedSize)
	}
	if sum := hex.EncodeToString(h.Sum(nil)); o.ExpectedSHA256 != "" && sum != o.ExpectedSHA256 {
		cleanup()
		return "", false, fmt.Errorf("CHECKSUM_MISMATCH: sha256 %s, expected %s", sum, o.ExpectedSHA256)
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return "", false, err
	}
	if err := f.Close(); err != nil {
		os.Remove(part)
		return "", false, err
	}
	if err := os.Rename(part, final); err != nil {
		os.Remove(part)
		return "", false, err
	}
	return final, false, nil
}

// isSHA256Hex rejects sha256 values that are not 64 lowercase hex chars: they
// become file names and must never carry path separators or anything else.
func isSHA256Hex(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// fileSHA256Hex hashes one file.
func fileSHA256Hex(path string) (string, error) {
	f, err := os.Open(path)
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

// defaultDiskFree reports free bytes on the volume holding dir.
func defaultDiskFree(dir string) (uint64, error) {
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, err
	}
	var free, total, avail uint64
	if err := windows.GetDiskFreeSpaceEx(p, &free, &total, &avail); err != nil {
		return 0, err
	}
	return avail, nil
}
