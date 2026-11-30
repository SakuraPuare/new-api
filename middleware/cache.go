package middleware

import (
	"strings"

	"github.com/gin-gonic/gin"
)

func Cache() func(c *gin.Context) {
	return func(c *gin.Context) {
		switch {
		case c.Request.RequestURI == "/":
			c.Header("Cache-Control", "no-cache")
		case strings.HasPrefix(c.Request.URL.Path, "/static/"):
			// Every name under /static/ carries a content hash, so a cached
			// copy can never go stale; skip the revalidation a max-age alone
			// still permits.
			c.Header("Cache-Control", "max-age=31536000, immutable")
		default:
			c.Header("Cache-Control", "max-age=604800") // one week
		}
		c.Header("Cache-Version", "b688f2fb5be447c25e5aa3bd063087a83db32a288bf6a4f35f2d8db310e40b14")
		c.Next()
	}
}
