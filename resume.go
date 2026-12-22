package downutils

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
)

const (
	headerETag                    = "ETag"
	headerIfMatch                 = "If-Match"
	headerRange                   = "Range"
	headerContentRange            = "Content-Range"
	headerAcceptEncoding          = "Accept-Encoding"
	headerContentEncoding         = "Content-Encoding"
	encodingIdentity              = "identity"
	ErrInvalidRangeResponse       = "INVALID_RANGE_RESPONSE"
	errInvalidRangeResponse       = "invalid download range response"
	errUnexpectedDownloadEncoding = "download response is not identity encoded"
	errIncompleteDownload         = "download length does not match response total"
)

type archiveResponse struct {
	response  *http.Response
	offset    int64
	total     int64
	resumable bool
}

func strongETag(value string) bool {
	if len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' {
		return false
	}
	for _, b := range []byte(value[1 : len(value)-1]) {
		if b < 0x21 || b == '"' || b == 0x7f {
			return false
		}
	}
	return true
}

func responseResourceURL(response *http.Response, fallback string) string {
	if response.Request != nil && response.Request.URL != nil {
		return response.Request.URL.String()
	}
	return fallback
}

func identityResponse(response *http.Response) bool {
	encoding := response.Header.Get(headerContentEncoding)
	return !response.Uncompressed && (encoding == "" || strings.EqualFold(encoding, encodingIdentity))
}

// parseResumeRange accepts exactly the remaining representation, never a different
// starting offset, changed total, multipart response or silently truncated range.
func parseResumeRange(response *http.Response, offset, total int64) bool {
	value := response.Header.Get(headerContentRange)
	unit, value, ok := strings.Cut(value, " ")
	if !ok || unit != "bytes" {
		return false
	}
	span, length, ok := strings.Cut(value, "/")
	if !ok {
		return false
	}
	start, end, ok := strings.Cut(span, "-")
	if !ok {
		return false
	}
	for _, number := range []string{start, end, length} {
		if number == "" || strings.IndexFunc(number, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
			return false
		}
	}
	first, e1 := strconv.ParseInt(start, 10, 64)
	last, e2 := strconv.ParseInt(end, 10, 64)
	size, e3 := strconv.ParseInt(length, 10, 64)
	if e1 != nil || e2 != nil || e3 != nil || first != offset || size != total || offset <= 0 || total <= offset || last != total-1 {
		return false
	}
	return response.ContentLength < 0 || response.ContentLength == total-offset
}

// prepareArchiveResponse retains partials on transient failures, and falls back
// once to a fresh GET when a representation or range cannot be verified.
func prepareArchiveResponse(ctx context.Context, client *http.Client, source, partial string, disabled bool) (archiveResponse, error) {
	meta, offset, err := readResumeMetadata(partial, source)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		// Malformed metadata is untrusted and can be replaced, but filesystem
		// permission errors must not silently discard a recoverable download.
		if os.IsPermission(err) {
			return archiveResponse{}, err
		}
	}
	if disabled || err != nil || offset == 0 {
		return freshArchiveResponse(ctx, client, source, partial, disabled)
	}
	response, err := requestDownloadRange(ctx, client, source, offset, meta.ETag)
	if err != nil {
		return archiveResponse{}, err
	}
	if response.StatusCode == http.StatusPartialContent && identityResponse(response) && response.Header.Get(headerETag) == meta.ETag && responseResourceURL(response, source) == meta.ResourceURL && parseResumeRange(response, offset, meta.Total) {
		return archiveResponse{response: response, offset: offset, total: meta.Total, resumable: true}, nil
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusPartialContent && response.StatusCode != http.StatusPreconditionFailed && response.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		return archiveResponse{}, classifyError(errors.New(errInvalidRangeResponse), response.StatusCode)
	}
	return freshArchiveResponse(ctx, client, source, partial, disabled)
}

func freshArchiveResponse(ctx context.Context, client *http.Client, source, partial string, disabled bool) (archiveResponse, error) {
	if err := discardPartial(partial); err != nil {
		return archiveResponse{}, err
	}
	response, err := requestDownloadRange(ctx, client, source, 0, "")
	if err != nil {
		return archiveResponse{}, err
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		if response.StatusCode >= 400 {
			return archiveResponse{}, classifyError(errors.New(errInvalidRangeResponse), response.StatusCode)
		}
		return archiveResponse{}, DownloadError{Message: errInvalidRangeResponse, Type: ErrInvalidRangeResponse}
	}
	if !identityResponse(response) {
		response.Body.Close()
		return archiveResponse{}, errors.New(errUnexpectedDownloadEncoding)
	}
	resumable := !disabled && strongETag(response.Header.Get(headerETag)) && response.ContentLength > 0
	return archiveResponse{response: response, total: response.ContentLength, resumable: resumable}, nil
}

func openArchivePartial(partial, source string, download archiveResponse) (*os.File, error) {
	if download.offset > 0 {
		file, err := os.OpenFile(partial, os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return nil, err
		}
		info, err := file.Stat()
		if err != nil || info.Size() != download.offset {
			file.Close()
			return nil, errors.New(errInvalidRangeResponse)
		}
		return file, nil
	}
	file, err := os.OpenFile(partial, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	if download.resumable {
		meta := resumeMetadata{URL: source, ResourceURL: responseResourceURL(download.response, source), ETag: download.response.Header.Get(headerETag), Total: download.total}
		if err := writeResumeMetadata(partial, meta); err != nil {
			file.Close()
			return nil, fmt.Errorf("save resume identity: %w", err)
		}
	}
	return file, nil
}
