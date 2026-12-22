package downutils

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
)

func TestResumeAcrossProcesses(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"v1"`)
		if calls.Add(1) == 1 {
			w.Header().Set("Content-Length", "6")
			io.WriteString(w, "abc")
			return
		}
		if r.Header.Get("Range") != "bytes=3-" || r.Header.Get("If-Match") != `"v1"` {
			t.Errorf("invalid resumed process request: %v", r.Header)
		}
		w.Header().Set("Content-Range", "bytes 3-5/6")
		w.WriteHeader(http.StatusPartialContent)
		io.WriteString(w, "def")
	}))
	defer server.Close()
	target := filepath.Join(t.TempDir(), "target")
	for _, expected := range []string{"failed", "success"} {
		command := exec.Command(os.Args[0], "-test.run=^TestResumeProcessHelper$")
		command.Env = append(os.Environ(), "DOWNUTILS_RESUME_HELPER=1", "DOWNUTILS_RESUME_URL="+server.URL, "DOWNUTILS_RESUME_TARGET="+target, "DOWNUTILS_RESUME_EXPECT="+expected)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("child download: %v %s", err, output)
		}
	}
	assertResumeFile(t, target, "abcdef")
	if calls.Load() != 2 {
		t.Fatalf("unexpected request count: %d", calls.Load())
	}
}

func TestResumeProcessHelper(t *testing.T) {
	if os.Getenv("DOWNUTILS_RESUME_HELPER") != "1" {
		return
	}
	config := DownloadTaskConfig{}
	err := downloadFile(context.Background(), http.DefaultClient, os.Getenv("DOWNUTILS_RESUME_URL"), os.Getenv("DOWNUTILS_RESUME_TARGET"), &config)
	if os.Getenv("DOWNUTILS_RESUME_EXPECT") == "failed" {
		if err == nil {
			t.Fatal("expected partial transfer failure")
		}
	} else if err != nil || !config.resumed {
		t.Fatalf("expected resumed success: %v, resumed=%v", err, config.resumed)
	}
}
