package downloader

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/arash-jafarpour/dlm/config"
	apperrors "github.com/arash-jafarpour/dlm/errors"
	"golang.org/x/net/proxy"
)

type Downloader struct {
	OutputDir  string
	NumChunks  int
	MaxRetries int
	Client     *http.Client
	// Reporter receives lifecycle notifications and progress callbacks. New
	// installs a no-op default when it is nil.
	Reporter Reporter
	// Backoff is the expo-base delay for retrying: the first retry waits
	// Backoff, the second doubles it, and so on. Zero disables sleeping
	// (useful in tests).
	Backoff time.Duration
	// MaxBackoff caps the exponentially grown retry delay (before jitter).
	MaxBackoff time.Duration
}

// NewHTTPClient builds the proxy- and TLS-aware HTTP client used by downloads
// and the self-update path. No client timeout is set: downloads may run for
// minutes, so callers that need one set it themselves.
func NewHTTPClient(cfg *config.Config) *http.Client {
	dialer := &net.Dialer{
		Timeout:   cfg.DialTimeout,
		KeepAlive: cfg.KeepAlive,
	}
	transport := &http.Transport{
		MaxIdleConns:          cfg.MaxIdleConns,
		IdleConnTimeout:       cfg.IdleConnTimeout,
		TLSHandshakeTimeout:   cfg.TLSHandshakeTimeout,
		ResponseHeaderTimeout: cfg.ResponseHeaderTimeout,
		ExpectContinueTimeout: cfg.ExpectContinueTimeout,
		TLSClientConfig:       &tls.Config{InsecureSkipVerify: cfg.InsecureSkipVerify},
		DialContext:           dialer.DialContext,
	}
	if cfg.Proxy == "" {
		transport.Proxy = http.ProxyFromEnvironment
		return &http.Client{Timeout: 0, Transport: transport}
	}
	u, err := url.Parse(cfg.Proxy)
	if err != nil {
		return &http.Client{Timeout: 0, Transport: transport}
	}
	switch u.Scheme {
	case "http", "https":
		transport.Proxy = http.ProxyURL(u)
	case "socks5", "socks5h":
		var auth *proxy.Auth
		if u.User != nil {
			password, _ := u.User.Password()
			auth = &proxy.Auth{User: u.User.Username(), Password: password}
		}
		if socksDialer, err := proxy.SOCKS5("tcp", u.Host, auth, dialer); err == nil {
			transport.DialContext = func(_ context.Context, network, addr string) (net.Conn, error) {
				return socksDialer.Dial(network, addr)
			}
		}
	}
	return &http.Client{Timeout: 0, Transport: transport}
}

func New(cfg *config.Config, rep Reporter) *Downloader {
	if rep == nil {
		rep = noopReporter{}
	}
	return &Downloader{
		OutputDir:  cfg.OutputDir,
		NumChunks:  cfg.NumChunks,
		MaxRetries: cfg.MaxRetries,
		Client:     NewHTTPClient(cfg),
		Reporter:   rep,
		Backoff:    2 * time.Second,
		MaxBackoff: 8 * time.Second,
	}
}

func (d *Downloader) Download(ctx context.Context, urlStr string) (bool, error) {
	var lastErr error
	var completed bool
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			// User/system initiated stop: never retry it.
			return false, apperrors.MarkPermanent(err)
		}
		completed, lastErr = d.doDownload(ctx, urlStr)
		if lastErr == nil {
			return completed, nil
		}
		if errors.Is(lastErr, context.Canceled) || errors.Is(lastErr, context.DeadlineExceeded) {
			return false, apperrors.MarkPermanent(lastErr)
		}
		if !apperrors.IsRetryable(lastErr) {
			return false, lastErr // permanent error, stop immediately
		}
		if attempt >= d.MaxRetries {
			return false, lastErr
		}
		d.Reporter.Retry(attempt, lastErr)
		d.sleepCtx(ctx, attempt, lastErr)
	}
}

// WithReporter returns a shallow copy of the downloader with rep installed.
// HTTP transport and settings are shared; only bars and notifications
// differ. Parallel queue mode uses it to run bar-free while the reporter
// attached by the root command keeps serving single-file commands.
func (d *Downloader) WithReporter(rep Reporter) *Downloader {
	cp := *d
	if rep == nil {
		rep = noopReporter{}
	}
	cp.Reporter = rep
	return &cp
}

// backoffFor returns the wait before retrying the given attempt number:
// exponential in Backoff, capped at MaxBackoff, padded with ±25% jitter so
// parallel chunk retries do not re-collide on a rate-limited server.
func (d *Downloader) backoffFor(attempt int) time.Duration {
	if d.Backoff <= 0 {
		return 0
	}
	delay := d.Backoff
	for i := 1; i < attempt; i++ {
		delay *= 2
		if d.MaxBackoff > 0 && delay >= d.MaxBackoff {
			delay = d.MaxBackoff
			break
		}
	}
	return time.Duration(float64(delay) * (0.75 + 0.5*rand.Float64()))
}

// backoffDelay is the effective retry delay: the backoff schedule, raised
// when the server declares a longer Retry-After than we would wait anyway.
func (d *Downloader) backoffDelay(attempt int, err error) time.Duration {
	delay := d.backoffFor(attempt)
	var httpErr *apperrors.HTTPError
	if errors.As(err, &httpErr) && httpErr.RetryAfter > delay {
		delay = httpErr.RetryAfter
	}
	return delay
}

// sleepCtx sleeps the backoff delay but returns early when the context is
// canceled, so a stop request takes effect between attempts too.
func (d *Downloader) sleepCtx(ctx context.Context, attempt int, err error) {
	delay := d.backoffDelay(attempt, err)
	select {
	case <-ctx.Done():
	case <-time.After(delay):
	}
}

func (d *Downloader) doDownload(ctx context.Context, urlStr string) (bool, error) {
	if err := os.MkdirAll(d.OutputDir, 0o755); err != nil {
		return false, apperrors.WrapFileError(d.OutputDir, "mkdir", err)
	}

	// Try HEAD first
	req, err := d.newRequest("HEAD", urlStr)
	if err != nil {
		return false, err
	}
	req = req.WithContext(ctx)
	resp, err := d.Client.Do(req)

	// If HEAD fails (network) or is rejected by the server (>=400), try a
	// plain GET just to read the metadata headers.
	if err != nil || (resp != nil && resp.StatusCode >= 400) {
		if resp != nil {
			resp.Body.Close()
		}
		req, _ = d.newRequest("GET", urlStr)
		req = req.WithContext(ctx)
		resp, err = d.Client.Do(req)
		if err != nil || (resp != nil && resp.StatusCode >= 400) {
			// A rejected fallback must surface as a proper status error
			// (retryable per IsRetryable) rather than being treated as
			// healthy metadata — a 503 body is not the file.
			code := -1
			if err == nil {
				code = resp.StatusCode
				resp.Body.Close()
			}
			return false, apperrors.WrapHTTPError(
				urlStr,
				"metadata fetch failed (HEAD and GET both failed)",
				code,
				err,
			)
		}
	}
	defer resp.Body.Close()

	// check if resp is nil before using it
	if resp == nil {
		return false, apperrors.ErrNilResponse
	}

	finalURL := resp.Request.URL.String()
	fileName := resolveFilename(resp, finalURL)
	totalSize := resp.ContentLength

	// A server supports ranges if it advertises "Accept-Ranges: bytes", or
	// if it already answered with a ranged response ("Content-Range").
	// Without range support the whole file must be streamed in one piece.
	rangeSupport := resp.Header.Get("Accept-Ranges") == "bytes" ||
		resp.Header.Get("Content-Range") != ""
	supportsRanges := rangeSupport && totalSize > 0

	if supportsRanges {
		return d.chunkedDownload(ctx, urlStr, fileName, totalSize)
	}
	return d.streamDownload(ctx, urlStr, fileName, totalSize)
}

func checkExistingFile(path string, expectedSize int64) (exists bool, size int64, complete bool) {
	info, err := os.Stat(path)
	if err != nil {
		return false, 0, false
	}
	return true, info.Size(), info.Size() == expectedSize
}

// verifyContentRange checks that a "bytes S-E/T" Content-Range header matches
// the chunk bounds that were requested. Unparseable headers are tolerated:
// the header has no strict grammar guarantee, and a mismatch is what actually
// proves corruption.
func verifyContentRange(cr string, start, end int64) error {
	body := strings.TrimSpace(strings.TrimPrefix(strings.ToLower(cr), "bytes"))
	parts := strings.Split(body, "/")
	if len(parts) < 2 {
		return nil
	}
	bounds := strings.Split(parts[0], "-")
	if len(bounds) != 2 {
		return nil
	}
	gotStart, errStart := strconv.ParseInt(strings.TrimSpace(bounds[0]), 10, 64)
	gotEnd, errEnd := strconv.ParseInt(strings.TrimSpace(bounds[1]), 10, 64)
	if errStart != nil || errEnd != nil {
		return nil
	}
	if gotStart != start || gotEnd != end {
		return fmt.Errorf("server returned bytes %d-%d, want %d-%d", gotStart, gotEnd, start, end)
	}
	return nil
}

// partsMarkerPath is a small sidecar recording the chunk layout (count and
// total size) that produced a download's .part files. Resuming across a
// different layout would mix bytes from different chunk boundaries and
// corrupt the merged file, so a marker mismatch restarts the parts.
func partsMarkerPath(output string) string { return output + ".dlmmeta" }

// invalidatePartsIfLayoutChanged removes stale .part files when the current
// chunk layout differs from the one they were created with (e.g. the user
// changed num_chunks between runs). Changing the layout deliberately
// restarts the download from the beginning — the safe behavior.
func (d *Downloader) invalidatePartsIfLayoutChanged(output string, totalSize int64) {
	data, err := os.ReadFile(partsMarkerPath(output))
	if err != nil {
		return // no marker: fresh download, or parts from an older dlm
	}
	fields := strings.Fields(string(data))
	if len(fields) == 2 &&
		fields[0] == fmt.Sprintf("%d", d.NumChunks) &&
		fields[1] == fmt.Sprintf("%d", totalSize) {
		return // same layout: parts are resumable
	}

	// Unknown previous layout: clean the maximum chunk range.
	prev := d.NumChunks
	if n, err := strconv.Atoi(fields[0]); err == nil && n > prev {
		prev = n
	}
	if prev > 64 {
		prev = 64
	}
	for i := 0; i < prev; i++ {
		_ = os.Remove(fmt.Sprintf("%s.part%d", output, i))
	}
	_ = os.Remove(partsMarkerPath(output))
}

// recordPartsLayout writes the layout marker before chunks start; the marker
// is removed again once the parts were merged successfully.
func (d *Downloader) recordPartsLayout(output string, totalSize int64) {
	_ = os.WriteFile(
		partsMarkerPath(output),
		[]byte(fmt.Sprintf("%d %d\n", d.NumChunks, totalSize)),
		0o644,
	)
}

// chunkedDownload splits the file into numChunks parallel range requests
func (d *Downloader) chunkedDownload(
	ctx context.Context,
	urlStr, fileName string,
	totalSize int64,
) (bool, error) {
	output := filepath.Join(d.OutputDir, fileName)

	_, currentSize, complete := checkExistingFile(output, totalSize)
	if complete {
		d.Reporter.AlreadyComplete(fileName)
		return false, nil
	}

	// A changed num_chunks (or file size) invalidates existing parts: the
	// old chunk boundaries do not line up with the new ones.
	d.invalidatePartsIfLayoutChanged(output, totalSize)
	d.recordPartsLayout(output, totalSize)

	bar := d.Reporter.Progress(totalSize, fileName, currentSize)
	defer bar.Done()
	start := time.Now()

	chunkSize := totalSize / int64(d.NumChunks)
	type result struct {
		index int
		err   error
	}

	tmpFiles := make([]string, d.NumChunks)
	results := make(chan result, d.NumChunks)
	var wg sync.WaitGroup

	for i := range d.NumChunks {
		start := int64(i) * chunkSize
		end := start + chunkSize - 1
		if i == d.NumChunks-1 {
			end = totalSize - 1 // last chunk gets the remainder
		}

		tmpPath := fmt.Sprintf("%s.part%d", output, i)
		tmpFiles[i] = tmpPath

		wg.Add(1)
		go func(index int, s, e int64, path string) {
			defer wg.Done()
			err := d.chunkWithRetries(ctx, urlStr, index, s, e, path, bar)
			results <- result{index: index, err: err}
		}(i, start, end, tmpPath)
	}

	wg.Wait()
	close(results)

	for res := range results {
		if res.err != nil {
			return false, apperrors.WrapChunkError(urlStr, res.index, res.err)
		}
	}

	// merge chunks
	if err := mergeFiles(output, tmpFiles); err != nil {
		return false, apperrors.WrapChunkError(urlStr, -1, err)
	}
	_ = os.Remove(partsMarkerPath(output))

	// Close the bar before reporting the saved path so the final frame and
	// its newline land before the follow-up message.
	bar.Done()
	d.reportTransferDone(totalSize, start)
	d.Reporter.Saved(output)
	return true, nil // actually completed
}

// reportTransferDone feeds the optional StatsSink (size + elapsed).
func (d *Downloader) reportTransferDone(size int64, start time.Time) {
	if sink, ok := d.Reporter.(StatsSink); ok {
		sink.TransferDone(size, time.Since(start))
	}
}

// chunkWithRetries runs downloadChunk for one chunk with its own retry
// budget. Because downloadChunk resumes from the existing .part file on
// every call, each retry continues exactly where the previous one stopped —
// no bytes are re-fetched. When the whole budget is exhausted the final
// error is marked permanent so the outer Download loop does not restart the
// entire download just to hit the same failure again.
func (d *Downloader) chunkWithRetries(
	ctx context.Context,
	urlStr string,
	index int,
	start, end int64,
	path string,
	bar ProgressBar,
) error {
	for attempt := 1; ; attempt++ {
		err := d.downloadChunk(ctx, urlStr, start, end, path, bar)
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return apperrors.MarkPermanent(err)
		}
		if err == nil {
			return nil
		}
		if !apperrors.IsRetryable(err) {
			return err
		}
		if attempt >= d.MaxRetries {
			return apperrors.MarkPermanent(err)
		}
		d.Reporter.ChunkRetry(index, attempt, err)
		d.sleepCtx(ctx, attempt, err)
	}
}

// download a single chunk
func (d *Downloader) downloadChunk(
	ctx context.Context,
	urlStr string,
	start, end int64,
	path string,
	bar ProgressBar,
) error {
	// Check if chunk already exists and adjust range
	existingSize := int64(0)
	if info, err := os.Stat(path); err == nil {
		existingSize = info.Size()
		if existingSize == (end - start + 1) {
			// Chunk already complete
			bar.Add(int(existingSize))
			return nil
		}
		// Resume from where we left off
		start += existingSize
	}

	req, err := d.newRequest("GET", urlStr)
	if err != nil {
		return err
	}

	// Set Range header
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	req = req.WithContext(ctx)

	resp, err := d.Client.Do(req)
	if err != nil {
		return apperrors.WrapHTTPError(urlStr, "chunk request failed", -1, err)
	}
	defer resp.Body.Close()

	// A Range request must be answered with 206 Partial Content. A 200
	// response means the server ignored the header and sent the full body;
	// writing or appending it into the part file would corrupt the merged
	// file. Fail instead and leave any existing parts untouched.
	if resp.StatusCode == http.StatusOK {
		return apperrors.WrapHTTPError(
			urlStr,
			"server ignored Range request (got 200, want 206)",
			resp.StatusCode,
			nil,
		)
	}
	if resp.StatusCode != http.StatusPartialContent {
		return apperrors.NewStatusError(urlStr, resp)
	}
	if cr := resp.Header.Get("Content-Range"); cr != "" {
		if err := verifyContentRange(cr, start, end); err != nil {
			return apperrors.WrapHTTPError(
				urlStr,
				"unexpected Content-Range",
				resp.StatusCode,
				err,
			)
		}
	}

	// Open file in append mode for resume
	flag := os.O_CREATE | os.O_WRONLY
	if existingSize > 0 {
		flag |= os.O_APPEND
		bar.Add(int(existingSize)) // Update bar with existing progress
	}

	f, err := os.OpenFile(path, flag, 0o644)
	if err != nil {
		return apperrors.WrapFileError(path, "open", err)
	}
	defer f.Close()

	if err := copyToFile(resp.Body, f, bar, urlStr, path); err != nil {
		return err
	}

	return nil
}

// streamDownload is the fallback single-stream path
func (d *Downloader) streamDownload(
	ctx context.Context,
	urlStr, fileName string,
	totalSize int64,
) (bool, error) {
	output := filepath.Join(d.OutputDir, fileName)

	_, existingSize, complete := checkExistingFile(output, totalSize)
	if complete {
		d.Reporter.AlreadyComplete(fileName)
		return false, nil
	}

	// Now make the GET request
	req, err := d.newRequest("GET", urlStr)
	if err != nil {
		return false, apperrors.WrapDownloadError(urlStr, "creating GET request", err)
	}

	// Add Range header if resuming
	if existingSize > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", existingSize))
	}
	req = req.WithContext(ctx)

	resp, err := d.Client.Do(req)
	if err != nil {
		return false, apperrors.WrapHTTPError(urlStr, "GET request failed", -1, err)
	}
	defer resp.Body.Close()

	// If we asked for a Range and got a plain 200, the server ignored the
	// header and sent the full body again. Appending it would duplicate the
	// already-downloaded bytes, so a resume is impossible without losing
	// progress. Fail with a clear message instead of corrupting the file.
	if existingSize > 0 && resp.StatusCode == http.StatusOK {
		return false, apperrors.WrapHTTPError(
			urlStr,
			"cannot resume: server ignored Range request (got full 200 body)",
			resp.StatusCode,
			nil,
		)
	}

	// Accept both 200 (full) and 206 (partial content)
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return false, apperrors.NewStatusError(urlStr, resp)
	}

	// Open in append mode if resuming
	flag := os.O_CREATE | os.O_WRONLY
	if existingSize > 0 {
		flag |= os.O_APPEND
	}

	f, err := os.OpenFile(output, flag, 0o644)
	if err != nil {
		return false, apperrors.WrapFileError(output, "open", err)
	}
	defer f.Close()

	bar := d.Reporter.Progress(totalSize, fileName, existingSize)
	defer bar.Done()
	start := time.Now()

	if err := copyToFile(resp.Body, f, bar, urlStr, output); err != nil {
		return false, err
	}

	// Close the bar before reporting the saved path so the final frame and
	// its newline land before the follow-up message.
	bar.Done()
	d.reportTransferDone(totalSize, start)
	d.Reporter.Saved(output)
	return true, nil
}

// mergeFiles concatenates tmpFiles into dst in order, then removes them
func mergeFiles(dst string, tmpFiles []string) error {
	out, err := os.Create(dst)
	if err != nil {
		return apperrors.WrapFileError(dst, "create", err)
	}
	defer out.Close()

	for _, tmp := range tmpFiles {
		f, err := os.Open(tmp)
		if err != nil {
			return apperrors.WrapFileError(tmp, "open", err)
		}
		if _, err := io.Copy(out, f); err != nil {
			_ = f.Close()
			return apperrors.WrapFileError(tmp, "copy", err)
		}
		_ = f.Close()
		// Leftover part files are cleaned up best effort: a failed
		// os.Remove must not fail an otherwise complete download.
		_ = os.Remove(tmp)
	}
	return nil
}

// copyToFile reads from r and writes to f, updating bar. Returns any read/write error.
func copyToFile(r io.Reader, f *os.File, bar ProgressBar, urlStr, path string) error {
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			if _, werr := f.Write(buf[:n]); werr != nil {
				return apperrors.WrapFileError(path, "write", werr)
			}
			bar.Add(n)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return apperrors.WrapHTTPError(urlStr, "reading body", -1, err)
		}
	}
	return nil
}

func (d *Downloader) newRequest(method, urlStr string) (*http.Request, error) {
	req, err := http.NewRequest(method, urlStr, nil)
	if err != nil {
		return nil, apperrors.WrapDownloadError(
			urlStr,
			fmt.Sprintf("creating %s request failed", method),
			err,
		)
	}
	// req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; dlm/1.0)")
	req.Header.Set(
		"User-Agent",
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36",
	)
	return req, nil
}

// resolveFilename tries Content-Disposition first, falls back to the last
// non-empty path segment of the URL's path, and finally to a timestamped
// name. The segment loop only ever sees u.Path, so a path-less or malformed
// URL (e.g. "https://example.com") can no longer resolve to the host or
// scheme, which previously produced files named like "127.0.0.1:8080" or
// "https:".
func resolveFilename(resp *http.Response, urlStr string) string {
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		for _, part := range splitHeader(cd) {
			if len(part) > 9 && part[:9] == "filename=" {
				return strings.Trim(part[9:], `"`)
			}
		}
	}

	if u, err := url.Parse(urlStr); err == nil {
		segments := strings.Split(strings.Trim(u.Path, "/"), "/")
		for i := len(segments) - 1; i >= 0; i-- {
			if segments[i] == "" {
				continue
			}
			if decoded, derr := url.PathUnescape(segments[i]); derr == nil && decoded != "" {
				return decoded
			}
			return segments[i]
		}
	}

	return fmt.Sprintf("download_%d", time.Now().Unix())
}

func splitHeader(s string) []string {
	var parts []string
	for _, p := range strings.Split(s, ";") {
		parts = append(parts, strings.TrimSpace(p))
	}
	return parts
}
