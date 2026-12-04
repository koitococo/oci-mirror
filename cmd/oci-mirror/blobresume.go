package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// blobTransferFailure carries diagnostic metadata without changing the cause.
type blobTransferFailure struct {
	stage, reason  string
	offset         int64
	upstreamStatus int
	err            error
}

func (e *blobTransferFailure) Error() string { return e.err.Error() }
func (e *blobTransferFailure) Unwrap() error { return e.err }

func newBlobTransferFailure(stage, reason string, offset int64, status int, err error) *blobTransferFailure {
	return &blobTransferFailure{stage: stage, reason: reason, offset: offset, upstreamStatus: status, err: err}
}

const (
	blobResumeAttempts = 3
	blobResumeProgress = 1 << 20
)

func copyVerifiedBlob(ctx context.Context, file *os.File, initial *http.Response, resume func(int64, string) (*http.Response, error), digest string, limit int64, exact, quotaBound bool, progress io.Writer, partial *blobPartial) (int64, error) {
	body := initial.Body
	defer func() {
		_ = body.Close()
	}()

	// All segments share the stage, hash, and progress writer. io.Copy counts
	// only bytes accepted by all of them.
	if partial.hash == nil {
		partial.hash = sha256.New()
	}
	writers := [3]io.Writer{file, partial.hash, progress}
	count := 2
	if progress != nil {
		count++
	}
	stage := io.MultiWriter(writers[:count]...)
	stageName, status := "transfer", initial.StatusCode
	etag := blobStrongETag(initial.Header)
	canResume := exact && etag != "" && blobIdentityEncoding(initial) && resume != nil
	n := partial.size
	var retryOffset int64
	attempts := 0
	for {
		copied, err := io.Copy(stage, io.LimitReader(blobReadSource{body}, limit-n))
		n += copied
		reason := "upstream_read_failed"
		if readErr, ok := err.(blobReadError); ok {
			err = readErr.error
		} else if err != nil {
			return 0, newBlobTransferFailure(stageName, "stage_write_failed", n, status, blobStageWriteError(err))
		} else if exact && n < limit {
			err = io.ErrUnexpectedEOF
			reason = "upstream_blob_short"
		}
		if err == nil {
			break
		}
		if !canResume || n <= 0 || n >= limit {
			return 0, newBlobTransferFailure(stageName, reason, n, status, err)
		}
		if attempts == 0 || n-retryOffset >= blobResumeProgress {
			retryOffset, attempts = n, 0
		}
		_ = body.Close()
		body = http.NoBody
		for {
			if canceled := ctx.Err(); canceled != nil {
				return 0, newBlobTransferFailure("resume", "resume_request_canceled", n, 0, canceled)
			}
			if attempts == blobResumeAttempts {
				return 0, newBlobTransferFailure(stageName, reason, n, status, err)
			}
			attempts++
			stageName = "resume"
			suffix, requestErr := resume(n, etag)
			if requestErr != nil {
				status = fetchUpstreamStatus(requestErr)
				reason, err = "resume_request_failed", requestErr
				if retryableBlobResumeRequest(requestErr, status) {
					continue
				}
				if status != 0 {
					reason = "resume_status_rejected"
				}
				return 0, newBlobTransferFailure(stageName, reason, n, status, err)
			}
			body, status = suffix.Body, suffix.StatusCode
			if !validBlobSuffix(suffix, n, limit, etag) {
				reason := "resume_response_rejected"
				if status != http.StatusPartialContent {
					reason = "resume_status_rejected"
				}
				return 0, newBlobTransferFailure(stageName, reason, n, status,
					errors.New("upstream blob resume response does not match the requested suffix"))
			}
			break
		}
	}

	// Check EOF without writing an extra byte past the staging reservation.
	if n == limit {
		var tail [1]byte
		if _, err := io.ReadFull(body, tail[:]); err != io.EOF {
			if err != nil {
				return 0, newBlobTransferFailure(stageName, "upstream_read_failed", n, status, err)
			}
			if !exact && quotaBound {
				return 0, newBlobTransferFailure(stageName, "upstream_blob_excess", n, status, errCacheFull)
			}
			return 0, newBlobTransferFailure(stageName, "upstream_blob_excess", n, status,
				errors.New("upstream blob longer than allowed"))
		}
	}
	if "sha256:"+hex.EncodeToString(partial.hash.Sum(nil)) != digest {
		return 0, newBlobTransferFailure("verify", "digest_mismatch", n, status,
			errors.New("upstream blob digest mismatch"))
	}
	return n, nil
}

// A failed read can leave a usable prefix; a write, size or digest failure cannot.
func checkpointOffset(err error, total int64) int64 {
	var failure *blobTransferFailure
	if !errors.As(err, &failure) || failure.offset <= 0 || failure.offset >= total {
		return 0
	}
	switch failure.reason {
	case "upstream_read_failed", "upstream_blob_short", "resume_request_canceled",
		"resume_request_failed", "resume_status_rejected", "resume_response_rejected":
		return failure.offset
	}
	return 0
}

// Tag non-EOF read errors so a failed stage write never causes a Range GET.
type blobReadError struct{ error }

type blobReadSource struct{ io.Reader }

func (r blobReadSource) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil && err != io.EOF {
		err = blobReadError{err}
	}
	return n, err
}

func blobStageWriteError(err error) error {
	var pathError *os.PathError
	if errors.As(err, &pathError) {
		return cacheStorageError(err)
	}
	return err
}

func retryableBlobResumeRequest(err error, status int) bool {
	switch status {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	case 0:
		var network net.Error
		var dns *net.DNSError
		return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
			errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.ECONNRESET) ||
			errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.EPIPE) ||
			errors.As(err, &dns) && dns.IsTemporary ||
			errors.As(err, &network) && network.Timeout()
	default:
		return false
	}
}

func setBlobRange(req *http.Request, offset int64, etag string) {
	req.Header.Set("Range", "bytes="+strconv.FormatInt(offset, 10)+"-")
	req.Header.Set("If-Range", etag)
}

func validBlobSuffix(resp *http.Response, offset, total int64, etag string) bool {
	if resp.StatusCode != http.StatusPartialContent || blobStrongETag(resp.Header) != etag || !blobIdentityEncoding(resp) {
		return false
	}
	for _, value := range resp.Header.Values("Content-Type") {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(value)), "multipart/") {
			return false
		}
	}
	length := total - offset
	if resp.ContentLength >= 0 && resp.ContentLength != length {
		return false
	}
	if values := resp.Header.Values("Content-Length"); len(values) != 0 && (len(values) != 1 || !blobDecimalIs(values[0], length)) {
		return false
	}
	values := resp.Header.Values("Content-Range")
	if len(values) != 1 {
		return false
	}
	interval, ok := strings.CutPrefix(values[0], "bytes ")
	if !ok {
		return false
	}
	start, rest, ok := strings.Cut(interval, "-")
	if !ok || !blobDecimalIs(start, offset) {
		return false
	}
	end, size, ok := strings.Cut(rest, "/")
	return ok && blobDecimalIs(end, total-1) && blobDecimalIs(size, total)
}

func blobDecimalIs(s string, want int64) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return err == nil && n == want
}

func blobIdentityEncoding(resp *http.Response) bool {
	values := resp.Header.Values("Content-Encoding")
	return !resp.Uncompressed && (len(values) == 0 || len(values) == 1 && strings.EqualFold(values[0], "identity"))
}

func blobStrongETag(header http.Header) string {
	values := header.Values("ETag")
	if len(values) != 1 {
		return ""
	}
	tag := values[0]
	if len(tag) < 2 || tag[0] != '"' || tag[len(tag)-1] != '"' {
		return ""
	}
	// RFC entity-tag: etagc is %x21 / %x23-7E / obs-text.
	for i := 1; i < len(tag)-1; i++ {
		if b := tag[i]; b < 0x21 || b == '"' || b == 0x7f {
			return ""
		}
	}
	return tag
}
