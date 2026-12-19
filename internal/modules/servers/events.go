package servers

import "github.com/tikhonp/proxier/internal/platform/events"

const modName = "servers"

func payloadTo(p map[string]any) string { to, _ := p["to"].(string); return to }

func healthNotifies(p map[string]any) bool {
	to, from := payloadTo(p), ""
	from, _ = p["from"].(string)
	return to == "blocked" || to == "down" || (to == "healthy" && (from == "blocked" || from == "down"))
}

func previousNotifies(p map[string]any) bool {
	from, _ := p["from"].(string)
	return payloadTo(p) == "works" && from == "fails"
}

// Events is the module's event catalog.
var Events = events.ForModule(modName,
	events.Type{Name: "server.ai_check_completed", Description: "An endpoint's AI service check completed."},
	events.Type{Name: "server.ai_history_pruned", Description: "Expired AI check history and reputation cache were removed."},
	events.Type{Name: "template.created", Description: "A template was created."},
	events.Type{Name: "template.version_published", Description: "A template version was published (version, warnings)."},
	events.Type{Name: "template.default_version_changed", Description: "The default version of a template changed."},
	events.Type{Name: "template.archived", Description: "A template was archived."},
	events.Type{Name: "template.unarchived", Description: "A template was brought back from the archive."},
	events.Type{Name: "template.deleted", Description: "A template that never built a server was deleted."},
	events.Type{Name: "template.agent_session_opened", Notify: true, Emoji: "🤖", Description: "A draft was handed to an agent: anyone holding the prompt can edit it until the session ends."},
	events.Type{Name: "template.draft_saved", Description: "A template draft was saved."},
	events.Type{Name: "template.draft_discarded", Description: "A template draft was discarded."},
	events.Type{Name: "template.changed", Description: "A template's name, slug or description changed."},
	events.Type{Name: "template.draft_validated", Description: "A template draft was validated."},
	events.Type{Name: "template.agent_session_closed", Description: "An agent session ended (expired, revoked, published, discarded, replaced)."},
	events.Type{Name: "server.created", Description: "A server was added and provisioning queued."},
	events.Type{Name: "server.provisioning_failed", Notify: true, NotifyIf: events.NotCancelled, Emoji: "🔴", Description: "Provisioning stopped at a step."},
	events.Type{Name: "server.activated", Notify: true, Emoji: "🟢", Description: "A server passed its smoke test and is active."},
	events.Type{Name: "server.redeployed", Description: "A server was redeployed, upgraded, restored or restarted."},
	events.Type{Name: "server.redeploy_failed", Notify: true, NotifyIf: events.NotCancelled, Emoji: "🔴", Description: "A redeploy, upgrade or rotation failed."},
	events.Type{Name: "server.credentials_rotated", Notify: true, Emoji: "🔑", Description: "A server's credentials were rotated."},
	events.Type{Name: "server.health_changed", Notify: true, NotifyIf: healthNotifies, Emoji: "🔴", Group: payloadTo, GroupHref: "/servers", Description: "A server's health changed: blocked, down, or back to healthy."},
	events.Type{Name: "server.still_unhealthy", Notify: true, Emoji: "🔴", Description: "Reminder every 24 h while a server is blocked or down."},
	events.Type{Name: "server.cert_expiring", Notify: true, Emoji: "🟡", Description: "A server's certificate has fewer than 14 days left (once per crossing, not daily)."},
	events.Type{Name: "server.disk_low", Notify: true, Emoji: "🟡", Description: "A server has less than 10 % disk free (once per crossing)."},
	events.Type{Name: "server.checks_paused", Description: "Checks of a server were paused."},
	events.Type{Name: "server.checks_resumed", Description: "Checks of a server were resumed."},
	events.Type{Name: "server.address_added", Description: "An additional address was added to a server."},
	events.Type{Name: "server.address_removed", Description: "An additional address was removed from a server."},
	events.Type{Name: "server.retired", Description: "A server was retired."},
	events.Type{Name: "server.retire_failed", Notify: true, NotifyIf: events.NotCancelled, Emoji: "🔴", Description: "Retirement stopped at a step; the server stays out of service until retried."},
	events.Type{Name: "server.notes_changed", Description: "The notes of a server changed."},
	events.Type{Name: "server.ip_changed", Description: "A server moved to another IP of its VPS; DNS points there."},
	events.Type{Name: "server.ip_change_failed", Notify: true, NotifyIf: events.NotCancelled, Emoji: "🔴", Description: "Moving a server to another IP stopped at a step."},
	events.Type{Name: "server.previous_ip_changed", Notify: true, NotifyIf: previousNotifies, Emoji: "🟢", Variant: payloadTo, Description: "A previous IP of a server started or stopped working from home; notifies when one that failed works again."},
	events.Type{Name: "server.previous_ip_forgotten", Description: "A previous IP of a server is no longer tested."},
	events.Type{Name: "server.rollout_started", Description: "A rolling upgrade started."},
	events.Type{Name: "server.rollout_finished", Description: "A rolling upgrade finished, stopped or was cancelled."},
	events.Type{Name: "health.home_offline", Description: "Home has no internet: server verdicts are on hold."},
	events.Type{Name: "health.foreign_unreachable", Notify: true, Emoji: "🟡", Description: "Foreign internet is unreachable from home: server verdicts are on hold."},
	events.Type{Name: "health.home_recovered", Notify: true, Emoji: "🟢", Description: "Home's connectivity is back."},
)
