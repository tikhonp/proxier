// Package ui holds Proxier's templ components and static assets. It depends
// on i18n and the settings types only and takes plain view structs, so every
// module can use it.
package ui

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/settings"
)

//go:embed static
var embedded embed.FS

// StaticFS is the embedded static directory, rooted at its contents.
var StaticFS fs.FS

// StaticHash names the asset URLs: the first 12 hex digits of a SHA-256 over
// every embedded file's path and content. A deploy that changes a file
// changes every URL, so they can be cached for good.
var StaticHash string

func init() {
	sub, err := fs.Sub(embedded, "static")
	if err != nil {
		panic(err)
	}
	StaticFS = sub
	var names []string
	_ = fs.WalkDir(sub, ".", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			names = append(names, p)
		}
		return nil
	})
	sort.Strings(names)
	h := sha256.New()
	for _, n := range names {
		b, _ := fs.ReadFile(sub, n)
		h.Write([]byte(n + "\x00"))
		h.Write(b)
		h.Write([]byte{0})
	}
	StaticHash = hex.EncodeToString(h.Sum(nil))[:12]
}

// Asset is the URL of a static file.
func Asset(path string) string { return "/static/" + StaticHash + "/" + path }

// Shell is what the layout needs on every signed-in page.
type Shell struct {
	Title    string // already translated
	Path     string // current path, for the sidebar's current row
	CSRF     string
	Member   string       // username, for the header
	Grant    access.Grant // what the member sees: Settings lists only those pages
	Lang     i18n.Lang
	Nav      []NavGroup
	Keys     Keymap
	Warning  *HeaderWarning  // optional warning cell (Telegram)
	JobsCell templ.Component // the header cell, polled from /jobs/cell
	PageKeys string          // key line hint when nothing is under the cursor (i18n key)
	// Scripts are extra ES modules of this page, as static paths
	// ("js/editor.bundle.js"); the layout loads them after proxier.js.
	Scripts []string
}

// HeaderWarning is the optional cell next to the jobs cell.
type HeaderWarning struct {
	Text string // translated
	Href string
}

type NavItem struct {
	Group string       // "overview" | "servers" | "subscriptions" | "routing" | "routerscripts" | "system"
	Area  access.Area  // shown to members who see it; EveryMember for all
	Level access.Level // the level its page needs when higher than the area's lowest
	Label string       // i18n key
	Href  string
	GoKey string // letter after g, its own across the whole nav (cmd/proxier tests it)
	Order int
}

// NavGroup's Label is an i18n key.
type NavGroup struct {
	Label string
	Items []NavItem
}

type SettingsPage struct {
	Slug  string      // "/settings/<slug>"
	Area  access.Area // shown to members who see it; EveryMember for a member's own
	Title string      // i18n key
	Order int         // General 10, Security 20, SSH 30, Integrations 40, Notifications 50, … About 900
}

// IntegrationRow is one line of Settings → Integrations.
type IntegrationRow struct {
	Name, Href, State string // State is already translated
	On                bool
	// SetUp marks a row the admin sets up on its page (a token to paste): while
	// off it says "Set up", as the dashboard's band does, not only "not configured"
	SetUp bool
}

// DashboardArea is a module's block on the dashboard. Areas are sorted by
// Order after the platform's own.
type DashboardArea struct {
	Area        access.Area  // shown to members who see it
	Level       access.Level // the level it needs when higher than the area's lowest
	Order       int
	Title       string          // already translated
	Note        string          // optional subtitle in the title band
	ActionHref  string          // optional link on the right of the title band
	ActionLabel string          // already translated
	Body        templ.Component // rendered inside the area
}

// SubjectRef names a subject of an event or job and links to it.
type SubjectRef struct {
	Label string
	Href  string
}

type SearchHit struct {
	Label, Meta, Href string
	Area              access.Area // shown to members who see it
}

type ActionKind int

const (
	Ordinary ActionKind = iota
	Primary
	Danger
	Ghost
)

// Action is anything a button or link does. Rendered by ActionButton with
// data-action, so the search pop-up lists it with the same words.
type Action struct {
	ID      string // "auth.sign_out_everywhere"
	Label   string // i18n key
	Method  string // "GET" link or "POST" form
	Href    string
	Key     string // optional page key, e.g. "r"
	RowOnly bool   // the key acts on the row under the cursor, never from the page
	Kind    ActionKind
	Small   bool
	Confirm *Confirm          // nil: no dialog
	Fields  map[string]string // hidden inputs for POST
	// Hidden keeps the action in the page for the search pop-up and its key
	// without drawing it (the global actions).
	Hidden bool
}

// Confirm describes the dialog before a destructive action.
type Confirm struct {
	Strength     int    // 1 simple, 2 consequences, 3 type the name
	Title, Body  string // translated
	Consequences []string
	Name         string // strength 3: the text to type
}

type Keymap []KeyGroup // rendered into the ? sheet

type KeyGroup struct {
	Where string // i18n key
	Keys  []Key
}

type Key struct{ Keys, What string } // "g d", i18n key

// CodeKeys is the keys sheet's group on a page with a code editor (a
// template's draft, a router script's draft, a Shadowrocket base config).
// The editor's own esc leaves the code, so leaving full screen takes a second.
var CodeKeys = KeyGroup{Where: "keys.code", Keys: []Key{
	{Keys: "⌘S", What: "keys.code.save"}, {Keys: "tab", What: "keys.code.indent"}, {Keys: "⌘F", What: "keys.code.find"},
	{Keys: "⌘Z", What: "keys.code.undo"}, {Keys: "esc", What: "keys.code.leave"}, {Keys: "esc esc", What: "keys.code.full"},
}}

// SignInView is what the sign-in page shows.
type SignInView struct {
	Username  string
	Next      string // already safe
	Error     string // "" | "wrong" | "locked" | "code_expired"; the code step: "" | "code"
	LockedMin int
	Ended     string // "" | "idle" | "absolute"
	Passkeys  bool   // a passkey exists: offer it
	Pending   string // the code step: the sign-in waiting for its code
}

// SetupView is what a new member's setup link shows.
type SetupView struct {
	Token    string // the link's, for the form to post back
	Username string // whom the link sets up
	SignedIn string // set when this browser is signed in as someone: refused
	Err      string // i18n key
}

type csrfKey struct{}

// WithCSRF stores the session's CSRF token for the forms ActionButton draws.
func WithCSRF(ctx context.Context, token string) context.Context {
	return context.WithValue(ctx, csrfKey{}, token)
}

// CSRF returns the token set by WithCSRF.
func CSRF(ctx context.Context) string {
	t, _ := ctx.Value(csrfKey{}).(string)
	return t
}

func csrfHeaders(token string) string {
	b, _ := json.Marshal(map[string]string{"X-CSRF-Token": token})
	return string(b)
}

const htmxConfig = `{"includeIndicatorStyles":false,"allowEval":false,"allowScriptTags":false,"selfRequestsOnly":true,"historyCacheSize":0,"refreshOnHistoryMiss":true}`

// Chip is a filter shown as a pressed or released link.
type Chip struct {
	Label string // already translated
	Href  string
	On    bool
}

// SettingsGroup is a titled group of a settings section's fields.
type SettingsGroup struct {
	Title, Note string // translated
	Keys        []string
}

// FilterForm is the part of a filter bar that needs a choice: selects sent
// with a GET.
type FilterForm struct {
	Action  string
	Search  *FilterInput
	Selects []FilterSelect
	Hidden  map[string]string // filters to keep
	Apply   string            // already translated
}

type FilterInput struct {
	Name, Value, Placeholder, Class string
}

type FilterSelect struct {
	Name, Label string // Label already translated
	Value       string
	Options     []FilterOption
}

type FilterOption struct{ Value, Label string }

// Crumb is one breadcrumb item; Href == "" renders the current page span.
type Crumb struct {
	Label string
	Href  string
}

// PageHeadView feeds PageHead.
type PageHeadView struct {
	Crumbs []Crumb
	Title  string
	Note   string
}

// EventLine is one compact activity row on an entity page.
type EventLine struct {
	Time string
	Text string
}

// SecretURLView feeds SecretURL (.urlfield with masked/revealed toggle and copy).
type SecretURLView struct {
	ID           string
	Target       string // defaults to "#" + ID when empty
	Full         string
	Masked       string
	RevealHref   string
	HideHref     string
	RevealAction string
	RevealLabel  string
	HideLabel    string
	CopyLabel    string
	Revealed     bool
}

// QRSlotView feeds QRSlot (.qrslot toggle + SVG QR code).
type QRSlotView struct {
	ID         string
	ShowHref   string
	HideHref   string
	ShowAction string
	ShowLabel  string
	HideLabel  string
	Label      string
	URL        string
	Shown      bool
}

// SettingsSectionView feeds SettingsSectionPage.
type SettingsSectionView struct {
	Slug     string
	TitleKey string
	NoteKey  string
	Action   string
	Section  settings.Section
	Groups   []SettingsGroup
	Values   []settings.Value
	Errors   settings.FieldErrors
	Saved    bool
	Alert    templ.Component
}

// AgentFormView feeds AgentFormPage. Children render inside the Context fieldset.
type AgentFormView struct {
	Crumbs       []Crumb
	Title        string
	Subtitle     string
	Action       string
	FormID       string
	Problem      string
	ProblemHelp  string
	Agent        string
	For          string
	Error        string
	Can          []string
	Cant         []string
	LiveAlert    string
	SubmitAction string
	CancelHref   string
}

// AgentResultLink is one navigation link at the right of AgentResultPage's actions.
type AgentResultLink struct {
	Href   string
	Label  string
	Action string
}

// AgentResultView feeds AgentResultPage.
type AgentResultView struct {
	Crumbs      []Crumb
	Title       string
	AgainHref   string
	AgainAction string
	Masked      string
	Prompt      string
	Size        string
	ExpiresKey  string
	RevokeKey   string
	CopyAction  string
	ExpiresAt   time.Time
	Repeated    bool
	Links       []AgentResultLink
}

// AgentBandView feeds AgentBand.
type AgentBandView struct {
	ID            int64
	Agent         string
	Problem       string
	CountsText    string
	ActivityHref  string
	ChangesAction string
	RevokeAction  string
	RevokeHref    string
	RevokeBody    string
	ExpiresAt     time.Time
	CanRevoke     bool
}

// JobStepKind maps a job step state string to a Status marker kind.
func JobStepKind(state string) string {
	switch state {
	case "succeeded":
		return "ok"
	case "running":
		return "running"
	case "failed":
		return "broken"
	case "skipped", "cancelled":
		return "off"
	default:
		return "unknown"
	}
}

// FieldView describes a standard labeled form input, textarea, or select field.
type FieldView struct {
	ID, Name, Label, Value, Type, Placeholder, Help, Err, Autocomplete, List, Class string
	Required, Autofocus, Disabled, ReadOnly                                         bool
}

// DeletePageView feeds DeletePage for a standard destructive-confirmation page.
type DeletePageView struct {
	Crumbs        []Crumb
	Title, Note   string
	Body          string
	Consequences  []string
	Action        string
	SubmitLabel   string
	SubmitAction  string
	CancelHref    string
	TypeName      string // non-empty requires typing the name
	TypeNameLabel string
	Typed         string
	Err           string
}

// TreeRow is one directory or file line in a sorted file tree.
type TreeRow struct {
	Path  string
	Name  string
	Depth int
	Dir   bool
}

// TreeRows turns sorted relative file paths into indented TreeRows with directory headings.
func TreeRows(paths []string) []TreeRow {
	sorted := append([]string(nil), paths...)
	sort.Strings(sorted)
	var rows []TreeRow
	var prev []string
	for _, p := range sorted {
		dir := path.Dir(p)
		var dirs []string
		if dir != "." {
			dirs = strings.Split(dir, "/")
		}
		common := 0
		for common < len(prev) && common < len(dirs) && prev[common] == dirs[common] {
			common++
		}
		for i := common; i < len(dirs); i++ {
			rows = append(rows, TreeRow{Path: strings.Join(dirs[:i+1], "/"), Name: dirs[i] + "/", Depth: i, Dir: true})
		}
		prev = dirs
		rows = append(rows, TreeRow{Path: p, Name: path.Base(p), Depth: len(dirs)})
	}
	return rows
}

// JobsCellView feeds the header jobs cell.
type JobsCellView struct {
	Running int
	Failed  int // failed since the admin last looked
}

// BoolStr is "true" or "false", for aria-pressed and the like.
func BoolStr(b bool) string {
	if b {
		return "true"
	}
	return "false"
}
