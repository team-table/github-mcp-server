package github

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/github/github-mcp-server/v2/pkg/http/transport"
	"github.com/github/github-mcp-server/v2/pkg/translations"
	gogithub "github.com/google/go-github/v92/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInlineIssueVideoComment(t *testing.T) {
	t.Parallel()
	const asset = "https://github.com/user-attachments/assets/12345678-1234-4321-8765-123456789abc"
	const permalink = "https://github.com/owner/repo/issues/42#issuecomment-456"
	video := []byte("\x00\x00\x00\x18ftypmp42example")
	httpClient, mock := NewMockHTTPClient()
	mock.OnRequest(http.MethodGet, "/repos/owner/repo", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":63,"permissions":{"push":true}}`)
	})
	mock.OnRequest(http.MethodPost, "/user-attachments/assets", func(w http.ResponseWriter, r *http.Request) {
		payload, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		assert.Equal(t, video, payload)
		assert.Equal(t, "attachment.mp4", r.URL.Query().Get("name"))
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"url":%q}`, asset)
	})
	mock.OnRequest(http.MethodPost, "/repos/owner/repo/issues/42/comments", func(w http.ResponseWriter, r *http.Request) {
		payload, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		assert.JSONEq(t, fmt.Sprintf(`{"body":%q}`, "Review clip\n\n"+asset), string(payload))
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"id":456,"html_url":%q}`, permalink)
	})
	deps := BaseDeps{Client: mustNewGHClient(t, httpClient)}
	tool := AddIssueComment(translations.NullTranslationHelper)
	request := createMCPRequest(map[string]any{
		"owner": "owner", "repo": "repo", "issue_number": float64(42), "body": "Review clip",
		"video_source_url": inlineIssueVideoPrefix + base64.StdEncoding.EncodeToString(video),
	})
	result, err := tool.Handler(deps)(ContextWithDeps(t.Context(), deps), &request)
	require.NoError(t, err)
	require.False(t, result.IsError, "%v", result.Content)
	assert.Contains(t, getTextResult(t, result).Text, permalink)
}

func TestDecodeInlineIssueVideo(t *testing.T) {
	t.Parallel()
	video := make([]byte, maxInlineIssueVideoBytes)
	copy(video, "\x00\x00\x00\x18ftypmp42")
	decoded, err := decodeInlineIssueVideo(inlineIssueVideoPrefix + base64.StdEncoding.EncodeToString(video))
	require.NoError(t, err)
	require.True(t, bytes.Equal(video, decoded))

	for _, tc := range []struct{ source, errorText string }{
		{"data:image/png;base64,AAAA", "require a data:video/mp4;base64 URL"},
		{inlineIssueVideoPrefix + "@@@", "invalid base64"},
		{inlineIssueVideoPrefix + "AAAA", "did not contain an MP4 file"},
		{inlineIssueVideoPrefix + strings.Repeat("A", base64.StdEncoding.EncodedLen(maxInlineIssueVideoBytes)+4), "limited to 3.75 MB"},
	} {
		_, err := decodeInlineIssueVideo(tc.source)
		require.ErrorContains(t, err, tc.errorText)
	}
}

func TestIssueVideoSource(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 30, 13, 1, 0, 0, time.UTC)
	signed := "https://storage.googleapis.com/test-bucket/demo.mp4?X-Goog-Algorithm=GOOG4-RSA-SHA256&X-Goog-Credential=test&X-Goog-Signature=test&X-Goog-SignedHeaders=host&X-Goog-Date=20261130T130000Z&X-Goog-Expires=600"
	for _, tc := range []struct {
		name string
		url  string
		ok   bool
	}{
		{"valid", signed, true},
		{"other host", strings.Replace(signed, ".com/", ".com.example/", 1), false},
		{"credentials in URL", strings.Replace(signed, "https://", "https://user@", 1), false},
		{"expired", strings.Replace(signed, "Expires=600", "Expires=59", 1), false},
		{"long lived", strings.Replace(signed, "Expires=600", "Expires=3601", 1), false},
		{"wrong extension", strings.Replace(signed, ".mp4", ".png", 1), false},
		{"unsigned", strings.SplitN(signed, "?", 2)[0], false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parsed, err := issueVideoSource(tc.url, now)
			if tc.ok {
				require.NoError(t, err)
				assert.Equal(t, tc.url, parsed.String())
				return
			}
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "X-Goog-Signature")
		})
	}
}

func TestPostIssueVideo(t *testing.T) {
	t.Parallel()
	const nativeURL = "https://github.com/user-attachments/assets/12345678-1234-4321-8765-123456789abc"
	video := []byte("\x00\x00\x00\x18ftypmp42example")
	for _, tc := range []struct {
		name      string
		status    int
		body      string
		wantError string
	}{
		{"uploaded", http.StatusCreated, `{"url":"` + nativeURL + `"}`, ""},
		{"unsupported credential", http.StatusNotFound, `{}`, "GitHub refused the upload"},
		{"redirect", http.StatusTemporaryRedirect, `{}`, "HTTP 307"},
		{"invalid asset", http.StatusCreated, `{"url":"https://example.com/video.mp4"}`, "native attachment URL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			httpClient, mock := NewMockHTTPClient()
			httpClient.Transport = &transport.BearerAuthTransport{Transport: mock, Token: "test-token", AllowedHosts: []string{"uploads.github.com"}}
			mock.OnRequest(http.MethodPost, "/user-attachments/assets", func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "uploads.github.com", r.URL.Host)
				assert.Equal(t, "63", r.URL.Query().Get("repository_id"))
				assert.Equal(t, "demo.mp4", r.URL.Query().Get("name"))
				assert.Equal(t, "video/mp4", r.URL.Query().Get("content_type"))
				assert.Equal(t, "application/octet-stream", r.Header.Get("Content-Type"))
				assert.Equal(t, "token test-token", r.Header.Get("Authorization"))
				assert.Equal(t, int64(len(video)), r.ContentLength)
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				assert.Equal(t, video, body)
				w.Header().Set("Location", "https://example.com/")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			client, err := gogithub.NewClient(gogithub.WithHTTPClient(httpClient))
			require.NoError(t, err)
			asset, err := postIssueVideo(t.Context(), client, 63, "demo.mp4", bytes.NewReader(video), int64(len(video)))
			if tc.wantError == "" {
				require.NoError(t, err)
				assert.Equal(t, nativeURL, asset)
			} else {
				require.ErrorContains(t, err, tc.wantError)
			}
		})
	}
}
