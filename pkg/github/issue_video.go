package github

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	gogithub "github.com/google/go-github/v92/github"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	maxIssueVideoBytes = 100_000_000
	// Base64 adds one third. 3.75 MB leaves about 240 KB for JSON and comment text under the 5 MiB HTTP limit.
	maxInlineIssueVideoBytes = 3_750_000
	inlineIssueVideoPrefix   = "data:video/mp4;base64,"
)

var issueVideoAssetURL = regexp.MustCompile(`^https://github\.com/user-attachments/assets/[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func uploadIssueVideo(ctx context.Context, client *gogithub.Client, owner, repo, sourceURL string) (string, error) {
	var source *url.URL
	var inlineVideo []byte
	var err error
	if strings.HasPrefix(sourceURL, "data:") {
		inlineVideo, err = decodeInlineIssueVideo(sourceURL)
	} else {
		source, err = issueVideoSource(sourceURL, time.Now())
	}
	if err != nil {
		return "", err
	}
	if client.UploadURL() != "https://uploads.github.com/" {
		return "", errors.New("native video uploads are supported on GitHub.com")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	target, _, err := client.Repositories.Get(ctx, owner, repo)
	if err != nil || target.GetID() <= 0 {
		return "", errors.New("could not resolve the repository with the current GitHub credential")
	}
	if permissions := target.GetPermissions(); permissions != nil && permissions.Push != nil && !*permissions.Push {
		return "", errors.New("attaching videos requires repository write access")
	}
	if inlineVideo != nil {
		return postIssueVideo(ctx, client, target.GetID(), "attachment.mp4", bytes.NewReader(inlineVideo), int64(len(inlineVideo)))
	}

	// Use an unauthenticated client for the signed download. Neither transfer follows redirects.
	downloadReq, err := http.NewRequestWithContext(ctx, http.MethodGet, source.String(), nil)
	if err != nil {
		return "", errors.New("could not read the signed video URL")
	}
	downloadReq.Header.Set("Accept-Encoding", "identity")
	downloadClient := &http.Client{CheckRedirect: refuseVideoRedirect}
	download, err := downloadClient.Do(downloadReq)
	if err != nil {
		return "", errors.New("could not download the video from Cloud Storage")
	}
	defer download.Body.Close()
	if download.StatusCode != http.StatusOK {
		return "", fmt.Errorf("signed video download returned HTTP %d from Cloud Storage", download.StatusCode)
	}
	if download.ContentLength < 12 || download.ContentLength > maxIssueVideoBytes || download.Header.Get("Content-Encoding") != "" {
		return "", errors.New("the signed URL must serve an unencoded MP4 of known size up to 100 MB")
	}
	var header [12]byte
	if _, err := io.ReadFull(download.Body, header[:]); err != nil || string(header[4:8]) != "ftyp" {
		return "", errors.New("the signed URL did not serve an MP4 file")
	}
	video := io.MultiReader(bytes.NewReader(header[:]), download.Body)
	return postIssueVideo(ctx, client, target.GetID(), path.Base(source.Path), video, download.ContentLength)
}

func decodeInlineIssueVideo(source string) ([]byte, error) {
	encoded, ok := strings.CutPrefix(source, inlineIssueVideoPrefix)
	if !ok {
		return nil, errors.New("inline videos require a data:video/mp4;base64 URL")
	}
	if len(encoded) > base64.StdEncoding.EncodedLen(maxInlineIssueVideoBytes) {
		return nil, errors.New("inline MP4s are limited to 3.75 MB")
	}
	video, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return nil, errors.New("inline video has invalid base64 data")
	}
	if len(video) > maxInlineIssueVideoBytes {
		return nil, errors.New("inline MP4s are limited to 3.75 MB")
	}
	if len(video) < 12 || string(video[4:8]) != "ftyp" {
		return nil, errors.New("inline video did not contain an MP4 file")
	}
	return video, nil
}

func issueVideoSource(rawURL string, now time.Time) (*url.URL, error) {
	source, err := url.Parse(rawURL)
	if err != nil || source.Scheme != "https" || source.Host != "storage.googleapis.com" || source.User != nil || source.Fragment != "" {
		return nil, errors.New("use a V4 signed HTTPS video URL on storage.googleapis.com")
	}
	bucket, object, ok := strings.Cut(strings.TrimPrefix(source.Path, "/"), "/")
	if !ok || bucket == "" || !strings.EqualFold(path.Ext(object), ".mp4") {
		return nil, errors.New("the signed URL must point to an MP4 object")
	}
	query := source.Query()
	if query.Get("X-Goog-Algorithm") != "GOOG4-RSA-SHA256" || query.Get("X-Goog-Signature") == "" || query.Get("X-Goog-Credential") == "" || query.Get("X-Goog-SignedHeaders") != "host" {
		return nil, errors.New("use a Google Cloud Storage V4 signed GET URL")
	}
	start, dateErr := time.Parse("20060102T150405Z", query.Get("X-Goog-Date"))
	seconds, expiryErr := strconv.ParseInt(query.Get("X-Goog-Expires"), 10, 64)
	if dateErr != nil || expiryErr != nil || start.After(now) || seconds <= 0 || seconds > 3600 || !start.Add(time.Duration(seconds)*time.Second).After(now) {
		return nil, errors.New("the signed video URL must be valid now and expire within one hour of signing")
	}
	return source, nil
}

func postIssueVideo(ctx context.Context, client *gogithub.Client, repoID int64, filename string, video io.Reader, length int64) (string, error) {
	query := url.Values{"name": {filename}, "content_type": {"video/mp4"}, "repository_id": {strconv.FormatInt(repoID, 10)}}
	req, err := client.NewUploadRequest(ctx, "user-attachments/assets?"+query.Encode(), video, length, "application/octet-stream")
	if err != nil {
		return "", errors.New("could not prepare the GitHub video upload")
	}
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	uploadClient := client.Client()
	uploadClient.CheckRedirect = refuseVideoRedirect
	resp, err := uploadClient.Do(req)
	if err != nil {
		return "", errors.New("could not upload the video to GitHub")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", errors.New("GitHub refused the upload with this credential or repository permission (HTTP 404)")
	}
	if resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("GitHub returned HTTP %d for the video upload", resp.StatusCode)
	}
	var asset struct {
		URL string `json:"url"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&asset); err != nil || !issueVideoAssetURL.MatchString(asset.URL) {
		return "", errors.New("GitHub did not return a native attachment URL")
	}
	return asset.URL, nil
}

func refuseVideoRedirect(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

func issueVideoCommentError(result *mcp.CallToolResult, assetURL string) *mcp.CallToolResult {
	if assetURL != "" {
		result.Content = append(result.Content, &mcp.TextContent{Text: "The video uploaded successfully. Check the issue before retrying. If the comment is missing, reuse this attachment URL on its own line:\n\n" + assetURL})
	}
	return result
}
