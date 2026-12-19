package sshx

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strings"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"golang.org/x/crypto/ssh"
)

// KnownHost is a pinned host key, optionally with a pending changed key.
type KnownHost struct {
	ID                 int64   `db:"id"`
	Address            string  `db:"address"`
	Subject            string  `db:"subject"`
	KeyType            string  `db:"key_type"`
	Fingerprint        string  `db:"fingerprint"`
	FirstSeenAt        db.Time `db:"first_seen_at"`
	AcceptedAt         db.Time `db:"accepted_at"`
	LastUsedAt         db.Time `db:"last_used_at"`
	PendingFingerprint string  `db:"pending_fingerprint"`
	PendingSeenAt      db.Time `db:"pending_seen_at"`
}

type hostRow struct {
	KnownHost
	PublicKey        []byte `db:"public_key"`
	PendingKeyType   string `db:"pending_key_type"`
	PendingPublicKey []byte `db:"pending_public_key"`
}

const (
	knownHostCols = `id, address, subject, key_type, fingerprint, first_seen_at, accepted_at, last_used_at, COALESCE(pending_fingerprint, '') AS pending_fingerprint, pending_seen_at`
	hostRowCols   = knownHostCols + `, public_key, COALESCE(pending_key_type, '') AS pending_key_type, pending_public_key`
)

// NormalizeAddress returns lower-case "host:port" (port defaulting to 22).
func NormalizeAddress(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		host, port = strings.Trim(addr, "[]"), "22"
	}
	return net.JoinHostPort(strings.ToLower(host), port)
}

func (s *SSH) recordHostEvent(ctx context.Context, tx *sqlx.Tx, typ, address, actor string, payload map[string]any) error {
	_, err := s.ev.Record(ctx, tx, events.Event{Type: typ, Subject: hostSubject(address), Actor: actor, Payload: payload})
	return err
}

func mapNotFound(err error) error {
	if errors.Is(err, db.ErrNotFound) {
		return ErrNotFound
	}
	return err
}

func hostByID(ctx context.Context, q sqlx.QueryerContext, id int64) (hostRow, error) {
	r, err := db.Get[hostRow](ctx, q, `SELECT `+hostRowCols+` FROM known_hosts WHERE id = ?`, id)
	return r, mapNotFound(err)
}

// KnownHosts lists pinned hosts, pending changes first.
func (s *SSH) KnownHosts(ctx context.Context) ([]KnownHost, error) {
	return db.Select[KnownHost](ctx, s.d.R, `SELECT `+knownHostCols+` FROM known_hosts ORDER BY pending_fingerprint IS NULL, address`)
}

func (s *SSH) known(ctx context.Context, address string) (*hostRow, error) {
	r, ok, err := db.GetOpt[hostRow](ctx, s.d.R, `SELECT `+hostRowCols+` FROM known_hosts WHERE address = ?`, address)
	if err != nil || !ok {
		return nil, err
	}
	return &r, nil
}

// KnownHost returns the pin for address or ErrNotFound.
func (s *SSH) KnownHost(ctx context.Context, address string) (KnownHost, error) {
	h, err := db.Get[KnownHost](ctx, s.d.R, `SELECT `+knownHostCols+` FROM known_hosts WHERE address = ?`, NormalizeAddress(address))
	return h, mapNotFound(err)
}

// Pin trusts key for address; idempotent for the same key, ErrHostKnown for another.
func (s *SSH) Pin(ctx context.Context, address, subject string, key ssh.PublicKey, actor string) error {
	address = NormalizeAddress(address)
	return s.d.Write(ctx, func(tx *sqlx.Tx) error {
		cur, ok, err := db.GetOpt[hostRow](ctx, tx, `SELECT `+hostRowCols+` FROM known_hosts WHERE address = ?`, address)
		if err != nil {
			return err
		}
		if ok {
			if bytes.Equal(cur.PublicKey, key.Marshal()) {
				return nil
			}
			return ErrHostKnown
		}
		now, fp := s.now(), ssh.FingerprintSHA256(key)
		if err := db.Exec(ctx, tx, `INSERT INTO known_hosts
			(address, subject, key_type, public_key, fingerprint, first_seen_at, accepted_at, last_used_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, address, subject, key.Type(), key.Marshal(), fp, now, now, now); err != nil {
			return err
		}
		return s.recordHostEvent(ctx, tx, "ssh.host_key_pinned", address, actor, map[string]any{"address": address, "fingerprint": fp})
	})
}

// Accept promotes a host's pending key to its active pinned key.
func (s *SSH) Accept(ctx context.Context, id int64, actor string) error {
	return s.d.Write(ctx, func(tx *sqlx.Tx) error {
		r, err := hostByID(ctx, tx, id)
		if err != nil {
			return err
		}
		if r.PendingFingerprint == "" {
			return ErrNoPending
		}
		if err := db.Exec(ctx, tx, `UPDATE known_hosts SET key_type = pending_key_type, public_key = pending_public_key,
			fingerprint = pending_fingerprint, accepted_at = ?, pending_key_type = NULL, pending_public_key = NULL,
			pending_fingerprint = NULL, pending_seen_at = NULL WHERE id = ?`, s.now(), id); err != nil {
			return err
		}
		return s.recordHostEvent(ctx, tx, "ssh.host_key_accepted", r.Address, actor,
			map[string]any{"address": r.Address, "old": r.Fingerprint, "new": r.PendingFingerprint})
	})
}

// Forget removes a pinned host by ID.
func (s *SSH) Forget(ctx context.Context, id int64, actor string) error {
	return s.d.Write(ctx, func(tx *sqlx.Tx) error {
		r, err := hostByID(ctx, tx, id)
		if err != nil {
			return err
		}
		return s.forgetTx(ctx, tx, r.KnownHost, actor)
	})
}

func (s *SSH) forgetTx(ctx context.Context, tx *sqlx.Tx, h KnownHost, actor string) error {
	if err := db.Exec(ctx, tx, `DELETE FROM known_hosts WHERE id = ?`, h.ID); err != nil {
		return err
	}
	return s.recordHostEvent(ctx, tx, "ssh.host_forgotten", h.Address, actor, map[string]any{"address": h.Address, "fingerprint": h.Fingerprint})
}

// ForgetSubject removes every pinned host belonging to subject.
func (s *SSH) ForgetSubject(ctx context.Context, subject, actor string) error {
	if subject == "" {
		return nil
	}
	return s.d.Write(ctx, func(tx *sqlx.Tx) error {
		rows, err := db.Select[KnownHost](ctx, tx, `SELECT `+knownHostCols+` FROM known_hosts WHERE subject = ? ORDER BY id`, subject)
		if err != nil {
			return err
		}
		for _, h := range rows {
			if err := s.forgetTx(ctx, tx, h, actor); err != nil {
				return err
			}
		}
		return nil
	})
}

// SetSubject updates the owner subject of a pinned address.
func (s *SSH) SetSubject(ctx context.Context, address, subject string) error {
	return s.d.Write(ctx, func(tx *sqlx.Tx) error {
		ok, err := db.ExecChanged(ctx, tx, `UPDATE known_hosts SET subject = ? WHERE address = ?`, subject, NormalizeAddress(address))
		if err == nil && !ok {
			return ErrNotFound
		}
		return err
	})
}

func (s *SSH) touch(ctx context.Context, address string) {
	if err := s.d.Write(ctx, func(tx *sqlx.Tx) error {
		return db.Exec(ctx, tx, `UPDATE known_hosts SET last_used_at = ? WHERE address = ?`, s.now(), address)
	}); err != nil {
		s.log.Warn("sshx: known host last use", "address", address, "error", err)
	}
}

func (s *SSH) recordChange(ctx context.Context, address string, key ssh.PublicKey) (old string, err error) {
	fp := ssh.FingerprintSHA256(key)
	err = s.d.Write(ctx, func(tx *sqlx.Tx) error {
		r, err := db.Get[hostRow](ctx, tx, `SELECT `+hostRowCols+` FROM known_hosts WHERE address = ?`, address)
		if err != nil {
			return err
		}
		old = r.Fingerprint
		if r.PendingFingerprint == fp || r.Fingerprint == fp {
			return nil
		}
		if err := db.Exec(ctx, tx, `UPDATE known_hosts SET pending_key_type = ?, pending_public_key = ?,
			pending_fingerprint = ?, pending_seen_at = ? WHERE id = ?`, key.Type(), key.Marshal(), fp, s.now(), r.ID); err != nil {
			return err
		}
		return s.recordHostEvent(ctx, tx, "ssh.host_key_changed", address, events.ActorSystem,
			map[string]any{"address": address, "old": r.Fingerprint, "new": fp})
	})
	return old, err
}

func hostKeyAlgorithms(keyType string) []string {
	if keyType == ssh.KeyAlgoRSA {
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}
	}
	return []string{keyType}
}

var firstContactAlgorithms = []string{
	ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256,
}

type hostCheck struct {
	address  string
	known    *hostRow
	mode     FirstContact
	expect   *hostRow
	expectOf string
	key      ssh.PublicKey
	changed  bool
	unknown  *UnknownHostError
	other    *OtherHostError
}

func (h *hostCheck) callback(_ string, _ net.Addr, key ssh.PublicKey) error {
	h.key = key
	if h.known == nil {
		if h.expect != nil {
			if bytes.Equal(key.Marshal(), h.expect.PublicKey) {
				return nil
			}
			h.other = &OtherHostError{Address: h.address, Want: h.expect.Fingerprint, Got: ssh.FingerprintSHA256(key), Of: h.expectOf}
			return h.other
		}
		if h.mode == ConfirmFirstContact {
			h.unknown = &UnknownHostError{Address: h.address, Fingerprint: ssh.FingerprintSHA256(key), Key: key}
			return h.unknown
		}
		return nil
	}
	if bytes.Equal(key.Marshal(), h.known.PublicKey) {
		return nil
	}
	h.changed = true
	return &HostKeyChangedError{Address: h.address, Old: h.known.Fingerprint, New: ssh.FingerprintSHA256(key)}
}
