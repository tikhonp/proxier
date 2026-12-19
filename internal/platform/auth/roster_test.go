package auth_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/auth"
)

func (e *env) owner() auth.Session { e.t.Helper(); return e.signIn("10.0.0.1").Session }
func (e *env) invite(by auth.Session, u string, g access.Grant) (int64, string) {
	e.t.Helper()
	id, tok, err := e.s.AddMember(e.ctx, by, goodPassword, u, g)
	e.must(err)
	return id, tok
}
func (e *env) join(by auth.Session, u string, g access.Grant) (int64, auth.Session) {
	e.t.Helper()
	id, tok := e.invite(by, u, g)
	res, err := e.s.CompleteSetup(e.ctx, tok, "their own long password", "ru", "10.0.0.2", "ua")
	e.must(err)
	return id, res.Session
}
func (e *env) grant(id int64) access.Grant {
	e.t.Helper()
	g, err := e.s.Grant(e.ctx, id)
	e.must(err)
	return g
}

func TestRosterInvitesAndSetupLinks(t *testing.T) {
	t.Run("first member, AddMember, Roster, CompleteSetup", func(t *testing.T) {
		e := newEnv(t)
		if e.grant(1) != access.PresetOwner.Grant() ||
			e.count(`SELECT COUNT(*) FROM events WHERE type = 'member.added' AND actor = 'cli' AND json_extract(payload, '$.access') = 'owner'`) != 1 {
			t.Fatal("first member not owner")
		}
		me := e.owner()
		_, _, err := e.s.AddMember(e.ctx, me, "wrong password!!", "anna", access.PresetViewer.Grant())
		e.wantErr(err, auth.ErrWrongCredentials)
		id, token := e.invite(me, "anna", access.PresetViewer.Grant())
		if e.grant(id) != access.PresetViewer.Grant() || e.events("member.added") != 2 || e.events("member.setup_link_created") != 1 {
			t.Fatal("member add state mismatch")
		}
		_, err = e.s.SignIn(e.ctx, "anna", "", "10.0.0.3", "")
		e.wantErr(err, auth.ErrWrongCredentials)
		if e.count(`SELECT COUNT(*) FROM member_setup_links WHERE token_lookup = ? OR token = ?`, token, token) != 0 {
			t.Fatal("token stored in plain text")
		}
		inv, err := e.s.SetupLink(e.ctx, token)
		shown, _, ok, err2 := e.s.SetupLinkToken(e.ctx, id)
		if err != nil || err2 != nil || !ok || inv.MemberID != id || inv.Username != "anna" || shown != token {
			t.Fatalf("setup link lookup: %+v %v %v %v", inv, ok, err, err2)
		}
		roster, err := e.s.Roster(e.ctx)
		if err != nil || len(roster) != 2 || roster[0].Grant != access.PresetOwner.Grant() || roster[1].Grant != access.PresetViewer.Grant() || roster[1].SetupExpires.IsZero() {
			t.Fatalf("roster: %+v %v", roster, err)
		}
		_, err = e.s.CompleteSetup(e.ctx, token, "short", "ru", "10.0.0.2", "ua")
		e.wantErr(err, auth.ErrPasswordTooShort)
		res, err := e.s.CompleteSetup(e.ctx, token, "their own long password", "ru", "10.0.0.2", "ua")
		if err != nil || res.Session.MemberID != id {
			t.Fatalf("complete setup: %+v %v", res.Session, err)
		}
		if m, _ := e.s.Member(e.ctx, id); !m.SetUp() || m.Language != "ru" || e.events("member.setup_completed") != 1 || e.count(`SELECT COUNT(*) FROM member_setup_links WHERE token IS NOT NULL`) != 0 {
			t.Fatalf("after setup: %+v", m)
		}
		_, err = e.s.CompleteSetup(e.ctx, token, "another long password", "en", "10.0.0.2", "ua")
		e.wantErr(err, auth.ErrSetupLink)
		_, err = e.s.SignIn(e.ctx, "Anna", "their own long password", "10.0.0.2", "")
		e.must(err)
	})

	t.Run("setup link expires and can be replaced", func(t *testing.T) {
		e := newEnv(t)
		me := e.owner()
		id, token := e.invite(me, "anna", access.PresetViewer.Grant())
		e.advance(auth.SetupLinkTTL)
		_, err := e.s.SetupLink(e.ctx, token)
		e.wantErr(err, auth.ErrSetupLink)
		if _, _, ok, _ := e.s.SetupLinkToken(e.ctx, id); ok {
			t.Fatal("expired link offered")
		}
		_, err = e.s.NewSetupLink(e.ctx, me, "wrong password!!", id)
		e.wantErr(err, auth.ErrWrongCredentials)
		fresh, err := e.s.NewSetupLink(e.ctx, me, goodPassword, id)
		e.must(err)
		e.advance(-auth.SetupLinkTTL)
		_, err = e.s.SetupLink(e.ctx, token)
		e.wantErr(err, auth.ErrSetupLink)
		e.advance(auth.SetupLinkTTL)
		_, err = e.s.CompleteSetup(e.ctx, fresh, "their own long password", "en", "1.2.3.4", "")
		e.must(err)
		_, err = e.s.NewSetupLink(e.ctx, me, goodPassword, id)
		e.wantErr(err, auth.ErrAlreadySetUp)
	})
}

func TestAccessControlAndRemoval(t *testing.T) {
	t.Run("permissions, overreach, own access, idempotence", func(t *testing.T) {
		e := newEnv(t)
		me := e.owner()
		e.wantErr(e.s.SetAccess(e.ctx, 1, 1, access.PresetViewer.Grant()), auth.ErrOwnAccess)
		viewerID, viewer := e.join(me, "viewer", access.PresetViewer.Grant())
		if err := e.s.SetAccess(e.ctx, 1, viewerID, access.PresetViewer.Grant()); err != nil || e.events("member.access_changed") != 0 {
			t.Fatalf("same levels: %v", err)
		}
		_, _, err := e.s.AddMember(e.ctx, viewer, "their own long password", "x", access.Grant{})
		e.wantErr(err, auth.ErrNotAllowed)
		_, err = e.s.RemoveMember(e.ctx, viewerID, 1)
		e.wantErr(err, auth.ErrNotAllowed)
		e.wantErr(e.s.SetAccess(e.ctx, viewerID, 1, access.Grant{}), auth.ErrNotAllowed)

		_, lim := e.join(me, "lim", access.Grant{}.With(access.Settings, access.LevelManage).With(access.Servers, access.LevelView))
		var over *auth.OverreachError
		if _, _, err := e.s.AddMember(e.ctx, lim, "their own long password", "x", access.PresetOperator.Grant()); !errors.As(err, &over) || !slices.Contains(over.Areas, access.Servers) {
			t.Fatalf("add overreach: %v", err)
		}
		high, _ := e.join(me, "high", access.PresetOperator.Grant())
		lower := access.PresetOperator.Grant().With(access.Routing, access.LevelOwn)
		e.must(e.s.SetAccess(e.ctx, lim.MemberID, high, lower))
		if err := e.s.SetAccess(e.ctx, lim.MemberID, high, lower.With(access.Routing, access.LevelViewAll)); !errors.As(err, &over) || e.events("member.access_changed") != 1 {
			t.Fatalf("raise overreach: %v", err)
		}
	})

	t.Run("removal, username reuse, last settings manager", func(t *testing.T) {
		e := newEnv(t)
		me := e.owner()
		_, err := e.s.RemoveMember(e.ctx, 1, 1)
		e.wantErr(err, auth.ErrLastSettingsManager)
		pending, ptok := e.invite(me, "pending", access.PresetOwner.Grant())
		_, err = e.s.RemoveMember(e.ctx, 1, 1)
		e.wantErr(err, auth.ErrLastSettingsManager)
		_, err = e.s.RemoveMember(e.ctx, 1, pending)
		e.must(err)
		if _, err := e.s.SetupLink(e.ctx, ptok); !errors.Is(err, auth.ErrSetupLink) ||
			e.count(`SELECT COUNT(*) FROM member_setup_links WHERE end_reason = 'removed' AND token IS NULL`) != 1 {
			t.Fatal("removed pending link active")
		}

		id, sess := e.join(me, "anna", access.PresetOperator.Grant())
		_, _, err = e.s.AddMember(e.ctx, me, goodPassword, " ANNA ", access.Grant{})
		e.wantErr(err, auth.ErrUsernameTaken)
		_, _, err = e.s.AddMember(e.ctx, me, goodPassword, "", access.Grant{})
		e.wantErr(err, auth.ErrUsernameLength)
		_, _ = e.db.W.ExecContext(e.ctx, `INSERT INTO totp (member_id, secret, created_at) VALUES (?, x'01', '2026-10-01T00:00:00.000Z')`, id)
		_, _ = e.db.W.ExecContext(e.ctx, `INSERT INTO passkeys (member_id, credential_id, name, credential, created_at) VALUES (?, x'c1', 'Phone', '{}', '2026-10-01T00:00:00.000Z')`, id)

		r, err := e.s.RemoveMember(e.ctx, 1, id)
		if err != nil || r.Heir != 1 || r.Sessions != 1 {
			t.Fatalf("remove: %+v %v", r, err)
		}
		_, err = e.s.Authenticate(e.ctx, sess.Token, "10.0.0.2")
		e.wantErr(err, auth.ErrNoSession)
		_, err = e.s.SignIn(e.ctx, "anna", "their own long password", "10.0.0.2", "")
		e.wantErr(err, auth.ErrWrongCredentials)
		_, err = e.s.RemoveMember(e.ctx, 1, id)
		e.wantErr(err, auth.ErrNoMember)
		e.wantErr(e.s.SetAccess(e.ctx, 1, id, access.Grant{}), auth.ErrNoMember)
		for q, want := range map[string]int{
			`SELECT COUNT(*) FROM sessions WHERE member_id = ? AND end_reason = 'member_removed'`: 1,
			`SELECT COUNT(*) FROM totp WHERE member_id = ?`:                                       0,
			`SELECT COUNT(*) FROM passkeys WHERE member_id = ?`:                                   0,
			`SELECT COUNT(*) FROM member_access WHERE member_id = ?`:                              0,
			`SELECT COUNT(*) FROM members WHERE id = ? AND removed_by = 'member:1'`:               1,
		} {
			if n := e.count(q, id); n != want {
				t.Errorf("%s = %d, want %d", q, n, want)
			}
		}
		again, _ := e.invite(me, "anna", access.PresetViewer.Grant())
		names, _ := e.s.Usernames(e.ctx)
		if again == id || names[id] != "anna" || names[again] != "anna" {
			t.Fatalf("names=%v id=%d again=%d", names, id, again)
		}
		other, _ := e.join(me, "other", access.PresetOwner.Grant())
		if self, err := e.s.RemoveMember(e.ctx, 1, 1); err != nil || self.Heir != other {
			t.Fatalf("self-remove: %+v %v (want heir %d)", self, err, other)
		}
	})
}
