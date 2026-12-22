package downutils

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestResumeAcrossBatchCalls(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("ETag", `"v1"`)
		if requests == 1 {
			w.Header().Set("Content-Length", "6")
			io.WriteString(w, "abc")
			return
		}
		if r.Header.Get("Range") != "bytes=3-" || r.Header.Get("If-Match") != `"v1"` {
			t.Errorf("unsafe resume headers: %v", r.Header)
		}
		w.Header().Set("Content-Range", "bytes 3-5/6")
		w.WriteHeader(http.StatusPartialContent)
		io.WriteString(w, "def")
	}))
	defer server.Close()
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	unrelated := filepath.Join(dir, "unrelated.download")
	if err := os.WriteFile(unrelated, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	config := DownConfig{"test": {{Module: "test", FileName: "target", StorageDir: dir, DownloadURLs: []string{server.URL}, Enable: true}}}
	options := NewDefaultDownOptions()
	options.UpdateForce, options.ShowProgress, options.MaxRetries = true, false, 1
	first, err := ExecuteDownloadsWithClientContext(context.Background(), options, config, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	if first.FailedItems != 1 {
		t.Fatalf("expected failed transfer: %+v", first)
	}
	assertResumeFile(t, target, "old")
	partial := generateTempFileName(target, server.URL)
	assertResumeFile(t, partial, "abc")
	second, err := ExecuteDownloadsWithClientContext(context.Background(), options, config, server.Client())
	if err != nil || second.SuccessItems != 1 || !second.TaskInfos[0].Resumed {
		t.Fatalf("resume failed: %+v %v", second, err)
	}
	assertResumeFile(t, target, "abcdef")
	assertResumeFile(t, unrelated, "keep")
	for _, path := range []string{partial, partial + resumeMetadataSuffix} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("completed partial remains: %s %v", path, err)
		}
	}
}

func TestUnsafeResumeRestartsWithoutMixing(t *testing.T) {
	for _, mode := range []string{"changed", "ignored", "offset", "total", "end", "signed", "length", "weak", "missing", "416", "412"} {
		t.Run(mode, func(t *testing.T) {
			ranges, full := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("ETag", `"v1"`)
				if r.Header.Get("Range") == "" {
					full++
					io.WriteString(w, "UVWXYZ")
					return
				}
				ranges++
				if r.Header.Get("If-Match") != `"v1"` {
					t.Error("missing version precondition")
				}
				w.Header().Set("Content-Range", "bytes 3-5/6")
				switch mode {
				case "changed":
					w.Header().Set("ETag", `"v2"`)
				case "ignored":
					io.WriteString(w, "UVWXYZ")
					return
				case "offset":
					w.Header().Set("Content-Range", "bytes 2-5/6")
				case "total":
					w.Header().Set("Content-Range", "bytes 3-6/7")
				case "end":
					w.Header().Set("Content-Range", "bytes 3-4/6")
				case "signed":
					w.Header().Set("Content-Range", "bytes +3-5/6")
				case "length":
					w.Header().Set("Content-Length", "4")
				case "weak":
					w.Header().Set("ETag", `W/"v1"`)
				case "missing":
					w.Header().Del("ETag")
				case "416":
					w.WriteHeader(416)
					return
				case "412":
					w.WriteHeader(412)
					return
				}
				w.WriteHeader(http.StatusPartialContent)
				io.WriteString(w, "XYZ")
			}))
			defer server.Close()
			target := filepath.Join(t.TempDir(), "target")
			partial := generateTempFileName(target, server.URL)
			if err := os.WriteFile(partial, []byte("abc"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := writeResumeMetadata(partial, resumeMetadata{URL: server.URL, ResourceURL: server.URL, ETag: `"v1"`, Total: 6}); err != nil {
				t.Fatal(err)
			}
			config := DownloadTaskConfig{}
			if err := downloadFile(context.Background(), server.Client(), server.URL, target, &config); err != nil {
				t.Fatal(err)
			}
			assertResumeFile(t, target, "UVWXYZ")
			if ranges != 1 || full != 1 || config.resumed {
				t.Fatalf("unbounded or unsafe fallback: %d/%d resumed=%v", ranges, full, config.resumed)
			}
		})
	}
}

func assertResumeFile(t *testing.T, path, expected string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil || string(data) != expected {
		t.Fatalf("%s: %q, %v", path, data, err)
	}
}
