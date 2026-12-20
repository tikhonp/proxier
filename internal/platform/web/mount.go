package web

import (
	"io/fs"
	"slices"

	"github.com/labstack/echo/v5"
)

// Mount creates the route groups on e, serves the static files and installs
// the error handler. Modules add their routes to the returned groups.
//
// Echo's automatic per-group 404 routes are off (see httpx.New): one explicit
// catch-all sends an unknown path through the member chain, so a signed-out
// visitor learns nothing about which paths exist, except under /s/, /r/, /f/,
// which never touch cookies.
//
// The member chain runs before every area's grant check: a signed-out
// visitor is sent to sign in, never told a page is forbidden.
func Mount(e *echo.Echo, d Deps, static fs.FS, staticHash string) Routes {
	https := d.BaseURL != nil && d.BaseURL.Scheme == "https"
	e.HTTPErrorHandler = ErrorHandler(d.Log, d.I18n)

	e.GET("/static/:hash/*", Static(static, staticHash), SecureHeaders(https))
	e.GET("/favicon.ico", RootIcon(static, "icons/favicon.ico"), SecureHeaders(https))
	for _, p := range []string{"/apple-touch-icon.png", "/apple-touch-icon-precomposed.png"} {
		e.GET(p, RootIcon(static, "icons/apple-touch-icon.png"), SecureHeaders(https))
	}

	memberChain := []echo.MiddlewareFunc{
		SecureHeaders(https), LimitBody(MaxBody), CrossOrigin(d.BaseURL), Session(d.Auth, https), CSRF(d.Auth), Localize(d.I18n, d.Settings),
	}
	openChain := []echo.MiddlewareFunc{
		SecureHeaders(https), LimitBody(MaxBody), CrossOrigin(d.BaseURL), OptionalSession(d.Auth, https), Localize(d.I18n, d.Settings),
	}
	publicChain := []echo.MiddlewareFunc{PublicHeaders()}
	if d.PublicLimit != nil {
		// Unknown paths under /s/ count too: guessing tokens costs the same.
		publicChain = append(publicChain, d.PublicLimit.Middleware())
	}

	notFound := func(*echo.Context) error { return echo.ErrNotFound }
	e.RouteNotFound("/*", func(c *echo.Context) error {
		chain := memberChain
		if isPublicPath(c.Request().URL.Path) {
			chain = publicChain
		}
		h := echo.HandlerFunc(notFound)
		for i := len(chain) - 1; i >= 0; i-- {
			h = chain[i](h)
		}
		return h(c)
	})

	return Routes{
		Member: e.Group("", memberChain...),
		Public: e.Group("", publicChain...),
		Open:   e.Group("", openChain...),
		group: func(m ...echo.MiddlewareFunc) *echo.Group {
			return e.Group("", append(slices.Clip(memberChain), m...)...)
		},
	}
}
