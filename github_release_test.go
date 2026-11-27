package downutils

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type githubReleaseRoundTripper func(*http.Request) (*http.Response, error)

func (roundTripper githubReleaseRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTripper(request)
}

func TestParseGitHubLatestSourceURL(t *testing.T) {
	tests := []struct {
		name        string
		url         string
		handled     bool
		wantOwner   string
		wantRepo    string
		wantPattern string
		wantError   string
	}{
		{
			name:        "latest release source",
			url:         "https://github.com/winezer0/murphysec/releases/latest?pattern=murphysec_*_linux_amd64.tar.gz",
			handled:     true,
			wantOwner:   "winezer0",
			wantRepo:    "murphysec",
			wantPattern: "murphysec_*_linux_amd64.tar.gz",
		},
		{name: "ordinary download", url: "https://downloads.example.test/tool.zip"},
		{name: "missing pattern", url: "https://github.com/owner/repo/releases/latest", handled: true, wantError: "requires exactly one pattern"},
		{name: "duplicate pattern", url: "https://github.com/owner/repo/releases/latest?pattern=a&pattern=b", handled: true, wantError: "requires exactly one pattern"},
		{name: "invalid protocol", url: "http://github.com/owner/repo/releases/latest?pattern=tool.zip", handled: true, wantError: "must use HTTPS"},
		{name: "path pattern", url: "https://github.com/owner/repo/releases/latest?pattern=../tool.zip", handled: true, wantError: "pattern is invalid"},
		{name: "invalid glob", url: "https://github.com/owner/repo/releases/latest?pattern=[tool.zip", handled: true, wantError: "pattern is invalid"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, handled, err := parseGitHubLatestSourceURL(test.url)
			if handled != test.handled {
				t.Fatalf("handled = %t, want %t", handled, test.handled)
			}
			if test.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantError) {
					t.Fatalf("error = %v, want substring %q", err, test.wantError)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseGitHubLatestSourceURL() error = %v", err)
			}
			if got.Owner != test.wantOwner || got.Repository != test.wantRepo || got.AssetPattern != test.wantPattern {
				t.Fatalf("source = %#v, want owner=%q repo=%q pattern=%q", got, test.wantOwner, test.wantRepo, test.wantPattern)
			}
		})
	}
}

func TestResolveGitHubLatestURLSelectsExactAsset(t *testing.T) {
	digest := strings.Repeat("a", sha256.Size*2)
	releaseBody, err := json.Marshal(githubLatestRelease{
		TagName: "v3.20.18",
		Assets: []githubReleaseAsset{
			{Name: "murphysec_v3.20.18_windows_amd64.zip", BrowserDownloadURL: "https://github.com/winezer0/murphysec/releases/download/v3.20.18/murphysec_v3.20.18_windows_amd64.zip", Digest: "sha256:" + digest, Size: 123},
			{Name: "murphysec_v3.20.18_linux_amd64.tar.gz", BrowserDownloadURL: "https://github.com/winezer0/murphysec/releases/download/v3.20.18/murphysec_v3.20.18_linux_amd64.tar.gz", Digest: "sha256:" + digest, Size: 456},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	client := githubReleaseTestClient(t, http.StatusOK, releaseBody)
	got, handled, err := resolveGitHubLatestURL(context.Background(), client, "https://github.com/winezer0/murphysec/releases/latest?pattern=murphysec_*_linux_amd64.tar.gz")
	if err != nil {
		t.Fatalf("resolveGitHubLatestURL() error = %v", err)
	}
	if !handled {
		t.Fatal("resolveGitHubLatestURL() did not recognize the latest release URL")
	}
	wantURL := "https://github.com/winezer0/murphysec/releases/download/v3.20.18/murphysec_v3.20.18_linux_amd64.tar.gz"
	if got.URL != wantURL || got.Name != "murphysec_v3.20.18_linux_amd64.tar.gz" || got.Tag != "v3.20.18" || got.Size != 456 || got.Digest != "sha256:"+digest {
		t.Fatalf("resolved asset = %#v", got)
	}
}

func TestResolveGitHubLatestURLRejectsAssetSelectionErrors(t *testing.T) {
	base := githubLatestRelease{TagName: "v1.0.0"}
	tests := []struct {
		name    string
		assets  []githubReleaseAsset
		pattern string
		want    string
	}{
		{name: "no match", pattern: "tool_*_linux_amd64.tar.gz", want: "no asset matching"},
		{
			name:    "ambiguous match",
			pattern: "tool_*_linux_amd64.tar.gz",
			assets: []githubReleaseAsset{
				{Name: "tool_one_linux_amd64.tar.gz", BrowserDownloadURL: "https://github.com/owner/repo/releases/download/v1/tool_one_linux_amd64.tar.gz"},
				{Name: "tool_two_linux_amd64.tar.gz", BrowserDownloadURL: "https://github.com/owner/repo/releases/download/v1/tool_two_linux_amd64.tar.gz"},
			},
			want: "matched 2 assets",
		},
		{
			name:    "external asset host",
			pattern: "tool_linux_amd64.tar.gz",
			assets:  []githubReleaseAsset{{Name: "tool_linux_amd64.tar.gz", BrowserDownloadURL: "https://downloads.example.test/tool_linux_amd64.tar.gz"}},
			want:    "invalid download URL",
		},
		{
			name:    "digest format",
			pattern: "tool_linux_amd64.tar.gz",
			assets:  []githubReleaseAsset{{Name: "tool_linux_amd64.tar.gz", BrowserDownloadURL: "https://github.com/owner/repo/releases/download/v1/tool_linux_amd64.tar.gz", Digest: "md5:bad"}},
			want:    "must be a SHA-256 digest",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			release := base
			release.Assets = test.assets
			body, err := json.Marshal(release)
			if err != nil {
				t.Fatal(err)
			}
			client := githubReleaseTestClient(t, http.StatusOK, body)
			_, handled, err := resolveGitHubLatestURL(context.Background(), client, "https://github.com/owner/repo/releases/latest?pattern="+test.pattern)
			if !handled {
				t.Fatal("latest release URL was not handled")
			}
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want substring %q", err, test.want)
			}
		})
	}
}

func TestProcessSingleItemResolvesReleaseAndVerifiesAPIHash(t *testing.T) {
	payload := []byte("release archive payload")
	hash := sha256.Sum256(payload)
	digest := "sha256:" + hex.EncodeToString(hash[:])
	assetURL := "https://github.com/winezer0/murphysec/releases/download/v3.20.18/murphysec_v3.20.18_linux_amd64.tar.gz"
	releaseBody, err := json.Marshal(githubLatestRelease{
		TagName: "v3.20.18",
		Assets: []githubReleaseAsset{{
			Name:               "murphysec_v3.20.18_linux_amd64.tar.gz",
			BrowserDownloadURL: assetURL,
			Digest:             digest,
			Size:               int64(len(payload)),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: githubReleaseRoundTripper(func(request *http.Request) (*http.Response, error) {
		if request.URL.Host == githubAPIHost {
			return githubReleaseHTTPResponse(request, http.StatusOK, releaseBody), nil
		}
		if request.URL.String() == assetURL {
			body := io.NopCloser(bytes.NewReader(payload))
			if request.Method == http.MethodHead {
				body = http.NoBody
			}
			return &http.Response{
				StatusCode:    http.StatusOK,
				Status:        "200 OK",
				Header:        http.Header{"Content-Length": []string{fmt.Sprint(len(payload))}},
				Body:          body,
				ContentLength: int64(len(payload)),
				Request:       request,
			}, nil
		}
		return nil, fmt.Errorf("unexpected URL %q", request.URL.String())
	})}
	storage := t.TempDir()
	options := NewDefaultDownOptions()
	options.UpdateForce = true
	options.DisableResume = true
	options.MaxRetries = 1
	options.ShowProgress = false
	items := []DownItem{{
		Module:       "murphysec",
		FileName:     "murphysec.tar.gz",
		StorageDir:   storage,
		DownloadURLs: []string{"https://github.com/winezer0/murphysec/releases/latest?pattern=murphysec_*_linux_amd64.tar.gz"},
	}}
	got := ProcessDownItems(client, items, options)
	if len(got) != 1 || got[0].Status != TaskStatusSuccess {
		t.Fatalf("ProcessDownItems() = %#v", got)
	}
	if got[0].DownloadURL != assetURL {
		t.Fatalf("DownloadURL = %q, want %q", got[0].DownloadURL, assetURL)
	}
	contents, err := os.ReadFile(filepath.Join(storage, "murphysec.tar.gz"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(contents, payload) {
		t.Fatalf("downloaded file = %q, want %q", contents, payload)
	}
}

func githubReleaseTestClient(t *testing.T, status int, body []byte) *http.Client {
	t.Helper()
	return &http.Client{Transport: githubReleaseRoundTripper(func(request *http.Request) (*http.Response, error) {
		if request.URL.Host != githubAPIHost {
			return nil, fmt.Errorf("unexpected URL %q", request.URL.String())
		}
		if request.URL.Path != "/repos/owner/repo/releases/latest" && request.URL.Path != "/repos/winezer0/murphysec/releases/latest" {
			return nil, fmt.Errorf("unexpected API path %q", request.URL.Path)
		}
		if request.Header.Get("Accept") != "application/vnd.github+json" {
			return nil, fmt.Errorf("Accept header = %q", request.Header.Get("Accept"))
		}
		return githubReleaseHTTPResponse(request, status, body), nil
	})}
}

func githubReleaseHTTPResponse(request *http.Request, status int, body []byte) *http.Response {
	return &http.Response{
		StatusCode:    status,
		Status:        fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:        http.Header{"Content-Type": []string{"application/json"}},
		Body:          io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       request,
	}
}
