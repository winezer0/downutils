package downutils

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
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

func TestResolveGitHubReleaseReturnsTagAndExactAsset(t *testing.T) {
	digest := strings.Repeat("a", sha256.Size*2)
	releaseBody, err := json.Marshal(githubLatestRelease{
		TagName: "v3.20.18",
		Assets: []githubReleaseAsset{
			{Name: "murphysec_v3.20.18_windows_amd64.zip", BrowserDownloadURL: "https://github.com/winezer0/murphysec/releases/download/v3.20.18/murphysec_v3.20.18_windows_amd64.zip", Digest: "sha256:" + digest},
			{Name: "murphysec_v3.20.18_linux_amd64.tar.gz", BrowserDownloadURL: "https://github.com/winezer0/murphysec/releases/download/v3.20.18/murphysec_v3.20.18_linux_amd64.tar.gz", Digest: "sha256:" + digest},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	client := githubReleaseTestClient(t, http.StatusOK, releaseBody)
	got, handled, err := ResolveGitHubRelease(context.Background(), client, "https://github.com/winezer0/murphysec/releases/latest?pattern=murphysec_*_linux_amd64.tar.gz")
	if err != nil {
		t.Fatalf("ResolveGitHubRelease() error = %v", err)
	}
	if !handled {
		t.Fatal("ResolveGitHubRelease() did not recognize the latest release URL")
	}
	wantURL := "https://github.com/winezer0/murphysec/releases/download/v3.20.18/murphysec_v3.20.18_linux_amd64.tar.gz"
	if got.TagName != "v3.20.18" || got.AssetName != "murphysec_v3.20.18_linux_amd64.tar.gz" || got.DownloadURL != wantURL || got.Digest != "sha256:"+digest {
		t.Fatalf("release info = %#v", got)
	}
}

func TestIsGitHubLatestReleaseURL(t *testing.T) {
	tests := []struct {
		name string
		url  string
		want bool
	}{
		{name: "latest release route", url: "https://github.com/owner/repo/releases/latest?pattern=tool_*.zip", want: true},
		{name: "ordinary host", url: "https://downloads.example.test/tool.zip"},
		{name: "fixed GitHub asset", url: "https://github.com/owner/repo/releases/download/v1.0/tool.zip"},
		{name: "lookalike hostname", url: "https://github.com.example.test/owner/repo/releases/latest?pattern=tool.zip"},
		{name: "GitHub in query only", url: "https://downloads.example.test/tool.zip?source=github.com/owner/repo/releases/latest"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := IsGitHubLatestReleaseURL(test.url); got != test.want {
				t.Fatalf("IsGitHubLatestReleaseURL(%q) = %t, want %t", test.url, got, test.want)
			}
		})
	}
}

func TestResolveGitHubReleaseLeavesOrdinaryURLsUntouched(t *testing.T) {
	client := &http.Client{Transport: githubReleaseRoundTripper(func(*http.Request) (*http.Response, error) {
		t.Fatal("ordinary URL unexpectedly triggered an API request")
		return nil, nil
	})}
	for _, source := range []string{
		"https://downloads.example.test/tool.zip",
		"https://github.com/owner/repo/releases/download/v1.0/tool.zip",
		"https://github.com.example.test/owner/repo/releases/latest?pattern=tool.zip",
	} {
		got, handled, err := ResolveGitHubRelease(context.Background(), client, source)
		if err != nil || handled || got != (GitHubReleaseInfo{}) {
			t.Fatalf("ResolveGitHubRelease(%q) = %#v, %t, %v; want empty, false, nil", source, got, handled, err)
		}
	}
}

func TestRetryableGitHubReleaseError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "network error", err: DownloadError{Type: ErrNetworkError}, want: true},
		{name: "timeout", err: DownloadError{Type: ErrTimeout}, want: true},
		{name: "rate limit status", err: DownloadError{Type: "HTTP_ERROR", StatusCode: http.StatusTooManyRequests}, want: true},
		{name: "server status", err: DownloadError{Type: "HTTP_ERROR", StatusCode: http.StatusServiceUnavailable}, want: true},
		{name: "rate limit forbidden", err: DownloadError{Type: "HTTP_ERROR", StatusCode: http.StatusForbidden, Message: "API rate limit exceeded"}, want: true},
		{name: "ordinary forbidden", err: DownloadError{Type: "HTTP_ERROR", StatusCode: http.StatusForbidden, Message: "access denied"}},
		{name: "not found", err: DownloadError{Type: ErrResourceNotFound, StatusCode: http.StatusNotFound}},
		{name: "asset pattern error", err: errors.New("GitHub release has no matching asset")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := retryableGitHubReleaseError(test.err); got != test.want {
				t.Fatalf("retryableGitHubReleaseError() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestResolveGitHubLatestURLHonorsCancellation(t *testing.T) {
	requestStarted := make(chan struct{})
	client := &http.Client{Transport: githubReleaseRoundTripper(func(request *http.Request) (*http.Response, error) {
		close(requestStarted)
		<-request.Context().Done()
		return nil, request.Context().Err()
	})}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, handled, err := resolveGitHubLatestURL(ctx, client, "https://github.com/owner/repo/releases/latest?pattern=tool.zip")
		if !handled && err == nil {
			err = errors.New("latest release URL was not handled")
		}
		result <- err
	}()
	<-requestStarted
	cancel()
	err := <-result
	var downloadErr DownloadError
	if !errors.As(err, &downloadErr) || downloadErr.Type != ErrDownloadCancelled {
		t.Fatalf("resolveGitHubLatestURL() error = %v, want cancellation", err)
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

	override := []DownItem{{
		Module:       "murphysec",
		FileName:     "murphysec-wrong-checksum.tar.gz",
		StorageDir:   t.TempDir(),
		DownloadURLs: []string{"https://github.com/winezer0/murphysec/releases/latest?pattern=murphysec_*_linux_amd64.tar.gz"},
		Checksum:     "sha256:" + strings.Repeat("0", sha256.Size*2),
	}}
	overrideResult := ProcessDownItems(client, override, options)
	if len(overrideResult) != 1 || overrideResult[0].Status != TaskStatusFailed || !strings.Contains(strings.ToLower(overrideResult[0].ErrorMsg), "checksum") {
		t.Fatalf("configured checksum must override the release digest: %#v", overrideResult)
	}
}

func TestProcessDownItemsDoesNotRetryInvalidAssetPattern(t *testing.T) {
	var requests int
	releaseBody, err := json.Marshal(githubLatestRelease{
		TagName: "v1.0.0",
		Assets: []githubReleaseAsset{
			{Name: "tool_one_linux_amd64.tar.gz", BrowserDownloadURL: "https://github.com/owner/repo/releases/download/v1.0.0/tool_one_linux_amd64.tar.gz"},
			{Name: "tool_two_linux_amd64.tar.gz", BrowserDownloadURL: "https://github.com/owner/repo/releases/download/v1.0.0/tool_two_linux_amd64.tar.gz"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: githubReleaseRoundTripper(func(request *http.Request) (*http.Response, error) {
		requests++
		return githubReleaseHTTPResponse(request, http.StatusOK, releaseBody), nil
	})}
	options := NewDefaultDownOptions()
	options.MaxConcurrent = 1
	options.MaxRetries = 3
	options.DisableResume = true
	options.ShowProgress = false
	items := []DownItem{{
		Module:       "tool",
		FileName:     "tool.tar.gz",
		StorageDir:   t.TempDir(),
		DownloadURLs: []string{"https://github.com/owner/repo/releases/latest?pattern=tool_*_linux_amd64.tar.gz"},
	}}
	results := ProcessDownItems(client, items, options)
	if len(results) != 1 || results[0].Status != TaskStatusFailed || !strings.Contains(results[0].ErrorMsg, "matched 2 assets") {
		t.Fatalf("ProcessDownItems() = %#v, want ambiguous asset failure", results)
	}
	if requests != 1 {
		t.Fatalf("GitHub API request count = %d, want 1 for deterministic asset mismatch", requests)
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
