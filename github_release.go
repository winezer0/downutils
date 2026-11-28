package downutils

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"
)

const (
	githubHost                   = "github.com"
	githubAPIHost                = "api.github.com"
	githubReleaseResponseMaxSize = 2 << 20
	githubReleaseUserAgent       = "downutils"
	githubReleaseAPIVersion      = "2022-11-28"
)

type githubLatestSource struct {
	Owner        string
	Repository   string
	AssetPattern string
}

type githubLatestRelease struct {
	TagName    string               `json:"tag_name"`
	Draft      bool                 `json:"draft"`
	Prerelease bool                 `json:"prerelease"`
	Assets     []githubReleaseAsset `json:"assets"`
}

type githubReleaseAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Digest             string `json:"digest"`
}

// GitHubReleaseInfo contains release metadata and the uniquely matched asset.
type GitHubReleaseInfo struct {
	TagName     string
	AssetName   string
	DownloadURL string
	Digest      string
}

// IsGitHubLatestReleaseURL reports whether sourceURL targets the GitHub latest-release route.
func IsGitHubLatestReleaseURL(sourceURL string) bool {
	_, handled, _ := parseGitHubLatestSourceURL(sourceURL)
	return handled
}

// ResolveGitHubRelease resolves a GitHub latest-release URL to its tag and matching asset.
// It returns handled=false for ordinary download URLs without making a request.
func ResolveGitHubRelease(ctx context.Context, client *http.Client, sourceURL string) (GitHubReleaseInfo, bool, error) {
	source, handled, err := parseGitHubLatestSourceURL(sourceURL)
	if !handled || err != nil {
		return GitHubReleaseInfo{}, handled, err
	}
	if client == nil {
		return GitHubReleaseInfo{}, true, errors.New("HTTP client must not be nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	apiURL := "https://" + githubAPIHost + "/repos/" + url.PathEscape(source.Owner) + "/" + url.PathEscape(source.Repository) + "/releases/latest"
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL, nil)
	if err != nil {
		return GitHubReleaseInfo{}, true, fmt.Errorf("create GitHub release request: %w", err)
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("User-Agent", githubReleaseUserAgent)
	request.Header.Set("X-GitHub-Api-Version", githubReleaseAPIVersion)

	response, err := client.Do(request)
	if err != nil {
		return GitHubReleaseInfo{}, true, classifyGitHubReleaseTransportError(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return GitHubReleaseInfo{}, true, githubReleaseResponseError(response)
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, githubReleaseResponseMaxSize+1))
	if err != nil {
		return GitHubReleaseInfo{}, true, classifyGitHubReleaseBodyReadError(err)
	}
	if len(body) > githubReleaseResponseMaxSize {
		return GitHubReleaseInfo{}, true, errors.New("GitHub release response exceeds 2 MiB")
	}
	var release githubLatestRelease
	if err := json.Unmarshal(body, &release); err != nil {
		return GitHubReleaseInfo{}, true, fmt.Errorf("decode GitHub release response: %w", err)
	}
	if release.Draft || release.Prerelease || strings.TrimSpace(release.TagName) == "" {
		return GitHubReleaseInfo{}, true, errors.New("GitHub latest release response has no stable release tag")
	}

	asset, err := selectGitHubReleaseAsset(release.Assets, source.AssetPattern)
	if err != nil {
		return GitHubReleaseInfo{}, true, err
	}
	if err := validateGitHubBrowserDownloadURL(asset.BrowserDownloadURL, source.Owner, source.Repository, asset.Name); err != nil {
		return GitHubReleaseInfo{}, true, err
	}
	digest, err := normalizeGitHubAssetDigest(asset.Digest)
	if err != nil {
		return GitHubReleaseInfo{}, true, err
	}
	return GitHubReleaseInfo{
		TagName:     strings.TrimSpace(release.TagName),
		AssetName:   asset.Name,
		DownloadURL: asset.BrowserDownloadURL,
		Digest:      digest,
	}, true, nil
}

func resolveGitHubLatestURL(ctx context.Context, client *http.Client, sourceURL string) (GitHubReleaseInfo, bool, error) {
	return ResolveGitHubRelease(ctx, client, sourceURL)
}

func classifyGitHubReleaseTransportError(err error) error {
	classified := classifyError(err, 0)
	var downloadErr DownloadError
	if errors.As(classified, &downloadErr) {
		return classified
	}
	var urlError *url.Error
	if errors.As(err, &urlError) {
		err = urlError.Err
	}
	var operationError *net.OpError
	if errors.As(err, &operationError) {
		return DownloadError{Message: fmt.Sprintf("GitHub release request failed: %v", err), Type: ErrNetworkError}
	}
	var dnsError *net.DNSError
	if errors.As(err, &dnsError) && (dnsError.IsTimeout || dnsError.IsTemporary) {
		return DownloadError{Message: fmt.Sprintf("GitHub release request failed: %v", err), Type: ErrNetworkError}
	}
	return fmt.Errorf("GitHub release request failed: %w", err)
}

func classifyGitHubReleaseBodyReadError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return classifyGitHubReleaseTransportError(err)
	}
	return DownloadError{Message: fmt.Sprintf("read GitHub release response: %v", err), Type: ErrNetworkError}
}

func retryableGitHubReleaseError(err error) bool {
	var downloadErr DownloadError
	if !errors.As(err, &downloadErr) {
		return false
	}
	switch downloadErr.Type {
	case ErrNetworkError, ErrTimeout:
		return true
	}
	switch downloadErr.StatusCode {
	case http.StatusRequestTimeout, http.StatusTooManyRequests:
		return true
	case http.StatusForbidden:
		return strings.Contains(strings.ToLower(downloadErr.Message), "rate limit")
	default:
		return downloadErr.StatusCode >= http.StatusInternalServerError
	}
}

func parseGitHubLatestSourceURL(rawURL string) (githubLatestSource, bool, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return githubLatestSource{}, false, nil
	}
	if !strings.EqualFold(parsed.Hostname(), githubHost) || !isGitHubLatestReleasePath(parsed.Path) {
		return githubLatestSource{}, false, nil
	}
	if parsed.Scheme != "https" || parsed.Port() != "" || parsed.User != nil || parsed.Fragment != "" {
		return githubLatestSource{}, true, errors.New("GitHub latest release URL must use HTTPS without credentials, a port, or a fragment")
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) != 4 || !validGitHubPathSegment(parts[0]) || !validGitHubPathSegment(parts[1]) {
		return githubLatestSource{}, true, errors.New("GitHub latest release URL has an invalid repository path")
	}
	query, err := url.ParseQuery(parsed.RawQuery)
	if err != nil {
		return githubLatestSource{}, true, errors.New("GitHub latest release URL has an invalid query")
	}
	if len(query) != 1 || len(query["pattern"]) != 1 {
		return githubLatestSource{}, true, errors.New("GitHub latest release URL requires exactly one pattern query parameter")
	}
	pattern := strings.TrimSpace(query.Get("pattern"))
	if pattern == "" || len(pattern) > 512 || strings.ContainsAny(pattern, "/\\\x00") {
		return githubLatestSource{}, true, errors.New("GitHub latest release asset pattern is invalid")
	}
	if _, err := path.Match(pattern, "asset"); err != nil {
		return githubLatestSource{}, true, fmt.Errorf("GitHub latest release asset pattern is invalid: %w", err)
	}
	return githubLatestSource{Owner: parts[0], Repository: parts[1], AssetPattern: pattern}, true, nil
}

func isGitHubLatestReleasePath(value string) bool {
	parts := strings.Split(strings.Trim(value, "/"), "/")
	return len(parts) == 4 && strings.EqualFold(parts[2], "releases") && strings.EqualFold(parts[3], "latest")
}

func validGitHubPathSegment(value string) bool {
	if value == "" || value == "." || value == ".." {
		return false
	}
	for _, character := range value {
		if (character < 'a' || character > 'z') &&
			(character < 'A' || character > 'Z') &&
			(character < '0' || character > '9') && character != '-' && character != '_' && character != '.' {
			return false
		}
	}
	return true
}

func selectGitHubReleaseAsset(assets []githubReleaseAsset, pattern string) (githubReleaseAsset, error) {
	matches := make([]githubReleaseAsset, 0, 2)
	for _, asset := range assets {
		matched, err := path.Match(pattern, asset.Name)
		if err != nil {
			return githubReleaseAsset{}, fmt.Errorf("match GitHub release asset: %w", err)
		}
		if matched {
			matches = append(matches, asset)
		}
	}
	switch len(matches) {
	case 0:
		return githubReleaseAsset{}, fmt.Errorf("GitHub release has no asset matching %q", pattern)
	case 1:
		if strings.TrimSpace(matches[0].Name) == "" || strings.ContainsAny(matches[0].Name, "/\\\x00") {
			return githubReleaseAsset{}, errors.New("GitHub release asset has an invalid name")
		}
		if strings.TrimSpace(matches[0].BrowserDownloadURL) == "" {
			return githubReleaseAsset{}, errors.New("GitHub release asset has no download URL")
		}
		return matches[0], nil
	default:
		return githubReleaseAsset{}, fmt.Errorf("GitHub release asset pattern %q matched %d assets", pattern, len(matches))
	}
}

func validateGitHubBrowserDownloadURL(rawURL, owner, repository, name string) error {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme != "https" || !strings.EqualFold(parsed.Hostname(), githubHost) || parsed.Port() != "" || parsed.User != nil || parsed.Fragment != "" {
		return errors.New("GitHub release asset has an invalid download URL")
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) != 6 || !strings.EqualFold(parts[0], owner) || !strings.EqualFold(parts[1], repository) ||
		!strings.EqualFold(parts[2], "releases") || !strings.EqualFold(parts[3], "download") || parts[4] == "" || parts[5] != name {
		return errors.New("GitHub release asset download URL does not match the selected repository and asset")
	}
	return nil
}

func normalizeGitHubAssetDigest(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", nil
	}
	algorithm, digest, found := strings.Cut(value, ":")
	if !found || !strings.EqualFold(algorithm, string(ChecksumSHA256)) || len(digest) != sha256.Size*2 {
		return "", errors.New("GitHub release asset digest must be a SHA-256 digest")
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return "", errors.New("GitHub release asset digest must be hexadecimal")
	}
	return string(ChecksumSHA256) + ":" + strings.ToLower(digest), nil
}

func githubReleaseResponseError(response *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	message := "GitHub latest release lookup failed"
	var payload struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &payload) == nil && strings.TrimSpace(payload.Message) != "" {
		message += ": " + strings.TrimSpace(payload.Message)
	}
	if response.StatusCode == http.StatusNotFound {
		return DownloadError{StatusCode: response.StatusCode, Message: message, Type: ErrResourceNotFound}
	}
	classified := classifyError(errors.New(message), response.StatusCode)
	var downloadErr DownloadError
	if errors.As(classified, &downloadErr) {
		return downloadErr
	}
	return DownloadError{StatusCode: response.StatusCode, Message: message, Type: ErrNetworkError}
}
