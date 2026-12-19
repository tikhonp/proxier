package routerscripts

import "github.com/tikhonp/proxier/internal/platform/events"

// Events is the module's event catalog (docs/events.md#router-scripts).
var Events = events.ForModule(modName,
	events.Type{Name: "routerscript.created", Description: "A router script was created."},
	events.Type{Name: "routerscript.changed", Description: "A router script's name, slug or description changed."},
	events.Type{Name: "routerscript.draft_saved", Description: "A router script's draft was saved."},
	events.Type{Name: "routerscript.draft_discarded", Description: "A router script's draft was discarded."},
	events.Type{Name: "routerscript.version_published", Description: "A router script's draft was published as its next version."},
	events.Type{Name: "routerscript.current_changed", Description: "Another version of a router script was made current."},
	events.Type{Name: "routerscript.archived", Description: "A router script was archived or unarchived."},
	events.Type{Name: "routerscript.deleted", Description: "A router script with no generations was deleted."},
	events.Type{Name: "routerscript.generated", Description: "A version was filled in for a new router."},
	events.Type{Name: "routerscript.fetch_url_created", Description: "A generation got a single-use fetch URL."},
	events.Type{Name: "routerscript.fetched", Notify: true, Emoji: "📥", Description: "A router fetched its generated script.",
		Variant: func(p map[string]any) string {
			if ua, _ := p["user_agent"].(string); ua == "" {
				return "no_agent"
			}
			return ""
		}},
	events.Type{Name: "routerscript.fetch_url_expired", Description: "A fetch URL ended unused."},
	events.Type{Name: "routerscript.handed_over", Description: "A removed member's generations went to their heir (subject: the removed member)."},
	events.Type{Name: "routerscript.agent_session_opened", Notify: true, Emoji: "🤖", Description: "A script's draft was handed to an agent: anyone holding the prompt can edit it until the session ends."},
	events.Type{Name: "routerscript.agent_session_closed", Description: "An agent session ended (expired, revoked, published, discarded, replaced)."},
)
