package pages

import (
	"net/http"
	"strconv"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/platform/backup"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/web"
)

type backupsView struct {
	Section settings.Section
	Values  []settings.Value
	Errs    settings.FieldErrors
	List    []backup.Backup
	Saved   bool
}

func (h *handler) backupsPage(c *echo.Context) error {
	return h.renderBackups(c, http.StatusOK, nil, nil, c.QueryParam("saved") == "1")
}

func (h *handler) renderBackups(c *echo.Context, status int, submitted map[string]string, errs settings.FieldErrors, saved bool) error {
	ctx := c.Request().Context()
	vals, sec, err := h.sectionValues(ctx, "backups", submitted)
	if err != nil {
		return err
	}
	list, err := h.Backup.List()
	if err != nil {
		return err
	}
	s := h.shell(c, i18n.T(ctx, "settings.backups"), "/settings")
	return web.Render(c, status, backupsPage(s, h.SettingsPages, backupsView{Section: sec, Values: vals, Errs: errs, List: list, Saved: saved}))
}

func (h *handler) backupsSave(c *echo.Context) error {
	return h.saveSection(c, "backups", "/settings/backups?saved=1", func(v map[string]string, fe settings.FieldErrors) error {
		return h.renderBackups(c, http.StatusUnprocessableEntity, v, fe, false)
	})
}

func (h *handler) backupsRun(c *echo.Context) error {
	req := h.Backup.Request()
	req.CreatedBy = web.ActorOf(c)
	e, err := h.Jobs.EnqueueNow(c.Request().Context(), req)
	if err != nil {
		return err
	}
	return web.Redirect(c, jobHref(e.ID))
}

func (h *handler) backupsLatest(c *echo.Context) error {
	b, rc, err := h.Backup.Latest()
	if err != nil {
		return web.NotFound(err, backup.ErrNone)
	}
	defer func() { _ = rc.Close() }()
	hd := c.Response().Header()
	hd.Set("Content-Disposition", `attachment; filename="`+b.Name+`"`)
	hd.Set("Content-Length", strconv.FormatInt(b.Size, 10))
	web.NoStore(c)
	return c.Stream(http.StatusOK, "application/vnd.sqlite3", rc)
}

func backupSize(n int64) string {
	const mb = 1 << 20
	if n < mb {
		return strconv.FormatInt((n+1023)/1024, 10) + " KB"
	}
	return strconv.FormatFloat(float64(n)/mb, 'f', 1, 64) + " MB"
}
