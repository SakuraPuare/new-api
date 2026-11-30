package middleware

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/andybalholm/brotli"
	"github.com/gin-contrib/static"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type countingFrontendFS struct {
	static.ServeFileSystem
	opens atomic.Int32
}

func (f *countingFrontendFS) Open(name string) (http.File, error) {
	f.opens.Add(1)
	return f.ServeFileSystem.Open(name)
}

func performFrontendRequest(router http.Handler, method, target, acceptEncoding string) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(method, target, nil)
	if acceptEncoding != "" {
		request.Header.Set("Accept-Encoding", acceptEncoding)
	}
	router.ServeHTTP(recorder, request)
	return recorder
}

func brotliEncode(t *testing.T, raw []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer := brotli.NewWriterLevel(&buf, 5)
	_, err := writer.Write(raw)
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	return buf.Bytes()
}

func TestServeFrontendFilesPrefersBrotliAndFallsBackToGzip(t *testing.T) {
	gin.SetMode(gin.TestMode)
	frontendDir := t.TempDir()
	script := []byte(strings.Repeat("export const answer = 42;\n", 400))
	plainScript := []byte(strings.Repeat("export const plain = 1;\n", 400))
	image := []byte("\x89PNG\r\n\x1a\nnot-really-an-image")
	require.NoError(t, os.MkdirAll(filepath.Join(frontendDir, "static", "js"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(frontendDir, "static", "js", "app.js"), script, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(frontendDir, "static", "js", "app.js.br"), brotliEncode(t, script), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(frontendDir, "static", "js", "plain.js"), plainScript, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(frontendDir, "logo.png"), image, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(frontendDir, "index.html"), []byte("<html></html>"), 0o644))
	frontendFS := &countingFrontendFS{ServeFileSystem: static.LocalFile(frontendDir, false)}

	router := gin.New()
	router.NoRoute(ServeFrontendFiles(frontendFS), func(c *gin.Context) {
		c.String(http.StatusTeapot, "fallback")
	})

	// A client without an Accept-Encoding gets the raw file.
	raw := performFrontendRequest(router, http.MethodGet, "/static/js/app.js", "")
	require.Equal(t, http.StatusOK, raw.Code)
	assert.Empty(t, raw.Header().Get("Content-Encoding"))
	assert.Equal(t, script, raw.Body.Bytes())

	// The brotli sibling is an implementation detail and must not be served.
	hidden := performFrontendRequest(router, http.MethodGet, "/static/js/app.js.br", "gzip, br")
	assert.Equal(t, http.StatusTeapot, hidden.Code)

	// Brotli wins when advertised: the file's brotli sibling is served verbatim
	// and the gzip writer never runs.
	frontendFS.opens.Store(0)
	responses := make([]*httptest.ResponseRecorder, 8)
	var wg sync.WaitGroup
	for i := range responses {
		wg.Go(func() {
			responses[i] = performFrontendRequest(router, http.MethodGet, "/static/js/app.js", "gzip, deflate, br")
		})
	}
	wg.Wait()
	for _, response := range responses {
		require.Equal(t, http.StatusOK, response.Code)
		assert.Equal(t, "br", response.Header().Get("Content-Encoding"))
		assert.Equal(t, "Accept-Encoding", response.Header().Get("Vary"))
		assert.Equal(t, "text/javascript; charset=utf-8", response.Header().Get("Content-Type"))
		assert.Equal(t, strconv.Itoa(response.Body.Len()), response.Header().Get("Content-Length"))
		assert.Equal(t, responses[0].Body.Bytes(), response.Body.Bytes())
	}
	decoded, err := io.ReadAll(brotli.NewReader(bytes.NewReader(responses[0].Body.Bytes())))
	require.NoError(t, err)
	assert.Equal(t, script, decoded)
	assert.Equal(t, int32(1), frontendFS.opens.Load(), "the brotli sibling must be read once")

	// Without a brotli sibling the same file falls back to gzip.
	frontendFS.opens.Store(0)
	gzipped := performFrontendRequest(router, http.MethodGet, "/static/js/plain.js", "gzip, deflate, br")
	require.Equal(t, http.StatusOK, gzipped.Code)
	assert.Equal(t, "gzip", gzipped.Header().Get("Content-Encoding"))
	reader, err := gzip.NewReader(bytes.NewReader(gzipped.Body.Bytes()))
	require.NoError(t, err)
	decoded, err = io.ReadAll(reader)
	require.NoError(t, err)
	assert.Equal(t, plainScript, decoded)
	assert.Equal(t, int32(2), frontendFS.opens.Load(), "one probe for a missing .br and one read of the raw file")

	// A client that only speaks gzip gets gzip from the brotli-backed file too.
	onlyGzip := performFrontendRequest(router, http.MethodGet, "/static/js/app.js", "gzip")
	require.Equal(t, http.StatusOK, onlyGzip.Code)
	assert.Equal(t, "gzip", onlyGzip.Header().Get("Content-Encoding"))
	reader, err = gzip.NewReader(bytes.NewReader(onlyGzip.Body.Bytes()))
	require.NoError(t, err)
	decoded, err = io.ReadAll(reader)
	require.NoError(t, err)
	assert.Equal(t, script, decoded)

	head := performFrontendRequest(router, http.MethodHead, "/static/js/app.js", "br")
	assert.Equal(t, http.StatusOK, head.Code)
	assert.Equal(t, "br", head.Header().Get("Content-Encoding"))
	assert.Empty(t, head.Body.Bytes())

	// Images stay uncompressed, and index.html keeps its redirect.
	png := performFrontendRequest(router, http.MethodGet, "/logo.png", "gzip, br")
	assert.Equal(t, http.StatusOK, png.Code)
	assert.Empty(t, png.Header().Get("Content-Encoding"))
	assert.Equal(t, image, png.Body.Bytes())

	index := performFrontendRequest(router, http.MethodGet, "/index.html", "gzip, br")
	assert.Equal(t, http.StatusMovedPermanently, index.Code)
	assert.Equal(t, "./", index.Header().Get("Location"))

	missing := performFrontendRequest(router, http.MethodGet, "/static/js/missing.js", "gzip")
	assert.Equal(t, http.StatusTeapot, missing.Code)
	assert.Equal(t, "fallback", missing.Body.String())
}
