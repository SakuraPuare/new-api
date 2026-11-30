package middleware

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"

	ginGzip "github.com/gin-contrib/gzip"
	"github.com/gin-contrib/static"
	"github.com/gin-gonic/gin"
)

// frontendFile is one build artifact, encoded at most once per encoding.
type frontendFile struct {
	contentType string
	// contentType is derived from the uncompressed name, so it is prepared
	// under the same guard as the bodies.
	contentOnce sync.Once

	gzipOnce sync.Once
	gzipBody []byte
	gzipErr  error

	brOnce sync.Once
	brBody []byte
	brOK   bool
}

// ServeFrontendFiles serves files from the embedded frontend build. The build
// never changes while the process runs, so each file is encoded at most once
// and the bytes are reused, instead of recompressing multi-megabyte chunks on
// every request.
//
// Brotli wins when the build ships a `<file>.br` sibling (scripts/precompress.mjs
// writes them): quality 11 over the entry chunk is 0.83 MB against gzip's
// 1.53 MB, and the Go process must never pay that CPU per request. Clients
// without brotli, the image types the gzip middleware skips, directories, and
// the index.html redirect keep using http.FileServer.
func ServeFrontendFiles(frontendFS static.ServeFileSystem) gin.HandlerFunc {
	fileServer := http.FileServer(frontendFS)
	var cache sync.Map // URL path -> *frontendFile
	return func(c *gin.Context) {
		urlPath := c.Request.URL.Path
		// The brotli siblings are an implementation detail of this handler;
		// never serve them as ordinary files.
		if strings.HasSuffix(urlPath, ".br") || !frontendFS.Exists("/", urlPath) {
			return
		}
		c.Abort()

		acceptEncoding := c.GetHeader("Accept-Encoding")
		skipped := ginGzip.DefaultExcludedExtentions.Contains(path.Ext(urlPath)) ||
			strings.HasSuffix(urlPath, "/index.html")
		if skipped {
			fileServer.ServeHTTP(c.Writer, c.Request)
			return
		}

		value, ok := cache.Load(urlPath)
		if !ok {
			value, _ = cache.LoadOrStore(urlPath, &frontendFile{})
		}
		file := value.(*frontendFile)
		file.contentOnce.Do(func() {
			file.contentType = mime.TypeByExtension(path.Ext(urlPath))
		})

		if strings.Contains(acceptEncoding, "br") {
			file.brOnce.Do(func() {
				body, err := readFrontendFile(frontendFS, urlPath+".br")
				if err != nil {
					return
				}
				if file.contentType == "" {
					file.contentType = http.DetectContentType(body)
				}
				file.brBody = body
				file.brOK = true
			})
			if file.brOK {
				writeEncoded(c, file.brBody, file.contentType, "br")
				return
			}
		}

		if !strings.Contains(acceptEncoding, "gzip") {
			fileServer.ServeHTTP(c.Writer, c.Request)
			return
		}

		file.gzipOnce.Do(func() {
			raw, err := readFrontendFile(frontendFS, urlPath)
			if err != nil {
				file.gzipErr = err
				return
			}
			if file.contentType == "" {
				file.contentType = http.DetectContentType(raw)
			}
			var compressed bytes.Buffer
			writer := gzip.NewWriter(&compressed)
			if _, err := writer.Write(raw); err != nil {
				file.gzipErr = err
				return
			}
			if err := writer.Close(); err != nil {
				file.gzipErr = err
				return
			}
			file.gzipBody = bytes.Clone(compressed.Bytes())
		})
		if file.gzipErr != nil {
			fileServer.ServeHTTP(c.Writer, c.Request)
			return
		}
		writeEncoded(c, file.gzipBody, file.contentType, "gzip")
	}
}

func readFrontendFile(frontendFS static.ServeFileSystem, name string) ([]byte, error) {
	f, err := frontendFS.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, errors.New("directory")
	}
	return io.ReadAll(f)
}

func writeEncoded(c *gin.Context, body []byte, contentType, encoding string) {
	// Range requests get the whole body; a server may ignore Range.
	header := c.Writer.Header()
	header.Set("Content-Encoding", encoding)
	header.Set("Vary", "Accept-Encoding")
	header.Set("Content-Type", contentType)
	header.Set("Content-Length", strconv.Itoa(len(body)))
	c.Writer.WriteHeader(http.StatusOK)
	if c.Request.Method != http.MethodHead {
		_, _ = c.Writer.Write(body)
	}
}
