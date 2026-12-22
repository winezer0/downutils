package downutils

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestUntrustedPartialIsNeverAppended(t *testing.T) {
	for _, mode := range []string{"legacy", "malformed", "oversized", "wrong-url", "weak", "disabled"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") != "" {
					t.Error("untrusted partial was reused")
				}
				io.WriteString(w, "fresh")
			}))
			defer server.Close()
			target := filepath.Join(t.TempDir(), "target")
			partial := generateTempFileName(target, server.URL)
			if err := os.WriteFile(partial, []byte("stale"), 0600); err != nil {
				t.Fatal(err)
			}
			meta := resumeMetadata{URL: server.URL, ResourceURL: server.URL, ETag: `"v1"`, Total: 10}
			if mode == "wrong-url" {
				meta.URL = server.URL + "/other"
			}
			if mode == "weak" {
				meta.ETag = `W/"v1"`
			}
			if mode != "legacy" {
				if err := writeResumeMetadata(partial, meta); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "malformed" || mode == "oversized" {
				data := "{"
				if mode == "oversized" {
					data = strings.Repeat("x", resumeMetadataLimit+1)
				}
				if err := os.WriteFile(partial+resumeMetadataSuffix, []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := downloadFile(context.Background(), server.Client(), server.URL, target, &DownloadTaskConfig{DisableResume: mode == "disabled"}); err != nil {
				t.Fatal(err)
			}
			assertResumeFile(t, target, "fresh")
		})
	}
}

func TestCancellationRetainsOnlyValidatedPartial(t *testing.T) {
	for _, etag := range []string{`"v1"`, "", `W/"v1"`} {
		t.Run(etag, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("ETag", etag)
				w.Header().Set("Content-Length", "6")
				io.WriteString(w, "abc")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			target := filepath.Join(t.TempDir(), "target")
			if err := downloadFile(ctx, server.Client(), server.URL, target, &DownloadTaskConfig{}); err == nil {
				t.Fatal("expected cancellation")
			}
			partial := generateTempFileName(target, server.URL)
			if strongETag(etag) {
				assertResumeFile(t, partial, "abc")
				_, offset, err := readResumeMetadata(partial, server.URL)
				if err != nil || offset != 3 {
					t.Fatalf("resume identity lost: %d %v", offset, err)
				}
			} else if _, err := os.Stat(partial); !os.IsNotExist(err) {
				t.Fatalf("unverifiable bytes retained: %v", err)
			}
		})
	}
}
