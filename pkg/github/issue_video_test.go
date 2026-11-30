package github

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/github/github-mcp-server/v2/pkg/http/transport"
	gogithub "github.com/google/go-github/v92/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
