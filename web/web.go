// Package web embeds the browser UI served on the SSO-gated listener.
package web

import (
	"embed"
	"io/fs"
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"
)

//go:embed static
var static embed.FS

// Register serves the UI at / (with index.html for unknown paths, so the
// hash-routed app loads from any URL).
func Register(e *echo.Echo) {
	sub, _ := fs.Sub(static, "static")
	files := http.FileServer(http.FS(sub))
	e.GET("/*", func(c echo.Context) error {
		p := strings.TrimPrefix(c.Request().URL.Path, "/")
		if p == "" {
			p = "index.html"
		}
		if _, err := fs.Stat(sub, p); err != nil {
			c.Request().URL.Path = "/"
		}
		h := c.Response().Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' blob:; style-src 'self'; script-src 'self'; frame-ancestors 'none'")
		files.ServeHTTP(c.Response(), c.Request())
		return nil
	})
}
