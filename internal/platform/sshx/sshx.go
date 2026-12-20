// Package sshx is Proxier's SSH/SFTP client with one sealed ed25519 identity and pinned host keys.
package sshx

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/pkg/sftp"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/tailnet"
	"github.com/tikhonp/proxier/internal/platform/vault"
	"golang.org/x/crypto/ssh"
)

type (
	Network      int
	FirstContact int
	Dialer       func(ctx context.Context, network, addr string) (net.Conn, error)
)

const (
	Direct Network = iota
	Tailnet
)

const (
	PinOnFirstContact FirstContact = iota
	ConfirmFirstContact
)

const (
	identityAAD            = "ssh:identity"
	PersonalKeysField      = "ssh.personal_keys"
	OutputCap              = 1 << 20
	DefaultCommandTimeout  = 5 * time.Minute
	DefaultTransferTimeout = 5 * time.Minute
	keepAliveMisses        = 3
	knownHostCols          = `id, address, subject, key_type, fingerprint, first_seen_at, accepted_at, last_used_at, COALESCE(pending_fingerprint, '') AS pending_fingerprint, pending_seen_at`
	hostRowCols            = knownHostCols + `, public_key, COALESCE(pending_key_type, '') AS pending_key_type, pending_public_key`
	selKnown               = `SELECT ` + knownHostCols + ` FROM known_hosts `
	selHost                = `SELECT ` + hostRowCols + ` FROM known_hosts `
)

type Hop struct{ Address, User, Password, Subject string }
type Target struct {
	Hop
	Jump                           *Hop
	Network                        Network
	FirstContact, JumpFirstContact FirstContact
	SameKeyAs                      string
	NoGlobalRequests               bool
}
type HostKeyChangedError struct {
	Address, Old, New string
	TypeChanged       bool
}
type OtherHostError struct{ Address, Want, Got, Of string }
type UnknownHostError struct {
	Address, Fingerprint string
	Key                  ssh.PublicKey
}
type HopError struct {
	Jump    bool
	Address string
	Err     error
}

func (e *HostKeyChangedError) Error() string {
	what := "host key changed"
	if e.TypeChanged {
		what = "host key type changed"
	}
	return fmt.Sprintf("sshx: %s for %s (pinned %s, now %s): accept the new key in Settings → SSH", what, e.Address, e.Old, e.New)
}
func (e *OtherHostError) Error() string {
	return fmt.Sprintf("sshx: %s answers with host key %s, not %s, which %s has: it is another machine", e.Address, e.Got, e.Want, e.Of)
}
func (e *UnknownHostError) Error() string {
	return fmt.Sprintf("sshx: first contact with %s (%s): confirm the fingerprint to trust it", e.Address, e.Fingerprint)
}
func (e *HopError) Error() string { return e.Err.Error() }
func (e *HopError) Unwrap() error { return e.Err }

var (
	ErrTimeout    = errors.New("sshx: command timed out")
	ErrClosed     = errors.New("sshx: the connection is closed")
	ErrAuth       = errors.New("sshx: the host refused Proxier's key")
	ErrNoIdentity = errors.New("sshx: no SSH identity yet")
	ErrNotFound   = errors.New("sshx: no such known host")
	ErrNoPending  = errors.New("sshx: the host has no new key to accept")
	ErrHostKnown  = errors.New("sshx: the address is already pinned to another key")

	identitySubject = events.Subject{Type: "ssh", ID: "identity"}
	SubjectTypes    = []string{"ssh", "ssh_host"}
	Section         = settings.Section{
		Name: "ssh", Module: "platform",
		Fields: []settings.Field{{Key: PersonalKeysField, Kind: settings.String, MaxLen: 16000, Validate: ValidatePersonalKeys}},
	}
	Events = []events.Type{
		{Name: "ssh.key_generated", Module: "platform", Notify: true, Emoji: "🔐",
			Description: "Proxier's SSH key was regenerated: every server, jump host and router needs the new one.",
			NotifyIf:    func(p map[string]any) bool { b, _ := p["regenerated"].(bool); return b }},
		{Name: "ssh.host_key_pinned", Module: "platform", Description: "An SSH host key was pinned on first contact."},
		{Name: "ssh.host_key_changed", Module: "platform", Notify: true, Emoji: "🔐", Description: "A pinned SSH host key changed; work with that host stops."},
		{Name: "ssh.host_key_accepted", Module: "platform", Description: "A new SSH host key was accepted."},
		{Name: "ssh.host_forgotten", Module: "platform", Description: "A pinned SSH host key was forgotten."},
	}
	firstContactAlgorithms = []string{
		ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521, ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256,
	}
)

type SSH struct {
	Now                                                  func() time.Time
	DialTimeout, HandshakeTimeout, KeepAlive, CloseGrace time.Duration
	Dial                                                 Dialer
	d                                                    *db.DB
	v                                                    *vault.Vault
	ev                                                   *events.Catalog
	st                                                   *settings.Store
	tailnet                                              Dialer
	log                                                  *slog.Logger
}

func New(d *db.DB, v *vault.Vault, ev *events.Catalog, st *settings.Store, tailnet Dialer, log *slog.Logger) *SSH {
	return &SSH{
		Now: time.Now, DialTimeout: 15 * time.Second, HandshakeTimeout: 15 * time.Second, KeepAlive: 30 * time.Second,
		CloseGrace: 5 * time.Second, d: d, v: v, ev: ev, st: st, tailnet: tailnet, log: log,
	}
}

func (s *SSH) now() db.Time { return db.At(s.Now()) }

type txRun struct {
	s   *SSH
	ctx context.Context
	tx  *sqlx.Tx
	err error
}

func (s *SSH) write(ctx context.Context, fn func(*txRun)) error {
	return s.d.Write(ctx, func(tx *sqlx.Tx) error { x := txRun{s: s, ctx: ctx, tx: tx}; fn(&x); return x.err })
}
func (x *txRun) exec(q string, args ...any) {
	if x.err == nil {
		x.err = db.Exec(x.ctx, x.tx, q, args...)
	}
}
func (x *txRun) hostEvent(typ, address, actor string, payload map[string]any) {
	if x.err == nil {
		_, x.err = x.s.ev.Record(x.ctx, x.tx, events.Event{Type: typ, Subject: events.Subject{Type: "ssh_host", ID: address}, Actor: actor, Payload: payload})
	}
}
func (x *txRun) forget(h KnownHost, actor string) {
	x.exec(`DELETE FROM known_hosts WHERE id = ?`, h.ID)
	x.hostEvent("ssh.host_forgotten", h.Address, actor, map[string]any{"address": h.Address, "fingerprint": h.Fingerprint})
}
func txGet[T any](x *txRun, notFound error, q string, args ...any) (v T) {
	if x.err != nil {
		return v
	}
	v, err := db.Get[T](x.ctx, x.tx, q, args...)
	if notFound != nil && errors.Is(err, db.ErrNotFound) {
		err = notFound
	}
	x.err = err
	return v
}

func ValidatePersonalKeys(text string) error { _, err := parseKeys(text); return err }
func parseKeys(text string) ([]string, error) {
	var out []string
	sc := bufio.NewScanner(strings.NewReader(text))
	sc.Buffer(make([]byte, 0, 64<<10), 64<<10)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if _, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line)); err != nil {
			return nil, fmt.Errorf("line %d is not a public key", n)
		}
		out = append(out, line)
	}
	return out, sc.Err()
}
func (s *SSH) PersonalKeys(ctx context.Context) ([]string, error) {
	text, err := s.st.Get(ctx, PersonalKeysField)
	if err != nil {
		return nil, err
	}
	return parseKeys(text)
}

type identityRow struct {
	PrivateKey  []byte `db:"private_key"`
	PublicKey   string `db:"public_key"`
	Fingerprint string `db:"fingerprint"`
}

func (s *SSH) EnsureIdentity(ctx context.Context, instanceName string) error {
	if exists, err := db.Exists(ctx, s.d.R, `SELECT COUNT(*) FROM ssh_identity`); err != nil || exists {
		return err
	}
	return s.replaceIdentity(ctx, instanceName, events.ActorSystem, false)
}
func (s *SSH) Regenerate(ctx context.Context, actor string) error {
	name, err := s.st.Get(ctx, "general.instance_name")
	if err != nil {
		return err
	}
	return s.replaceIdentity(ctx, name, actor, true)
}
func (s *SSH) replaceIdentity(ctx context.Context, instanceName, actor string, regenerated bool) error {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	comment := "proxier@" + strings.Join(strings.Fields(instanceName), "-")
	block, err := ssh.MarshalPrivateKey(priv, comment)
	sshPub, err2 := ssh.NewPublicKey(pub)
	if err := cmp.Or(err, err2); err != nil {
		return err
	}
	line, fp, onConflict := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))+" "+comment, ssh.FingerprintSHA256(sshPub), `DO NOTHING`
	if regenerated {
		onConflict = `DO UPDATE SET private_key = excluded.private_key, public_key = excluded.public_key, fingerprint = excluded.fingerprint, created_at = excluded.created_at`
	}
	return s.write(ctx, func(x *txRun) {
		ok, err := db.ExecChanged(ctx, x.tx, `INSERT INTO ssh_identity (id, private_key, public_key, fingerprint, created_at) VALUES (1, ?, ?, ?, ?) ON CONFLICT (id) `+onConflict,
			s.v.Seal(pem.EncodeToMemory(block), identityAAD), line, fp, s.now())
		if x.err = err; x.err == nil && ok {
			_, x.err = s.ev.Record(ctx, x.tx, events.Event{Type: "ssh.key_generated", Subject: identitySubject, Actor: actor, Payload: map[string]any{"fingerprint": fp, "regenerated": regenerated}})
		}
	})
}
func (s *SSH) identity(ctx context.Context) (identityRow, error) {
	r, err := db.Get[identityRow](ctx, s.d.R, `SELECT private_key, public_key, fingerprint FROM ssh_identity WHERE id = 1`)
	if errors.Is(err, db.ErrNotFound) {
		return r, ErrNoIdentity
	}
	return r, err
}
func (s *SSH) PublicKey(ctx context.Context) (string, string, error) {
	r, err := s.identity(ctx)
	return r.PublicKey, r.Fingerprint, err
}
func (s *SSH) signer(ctx context.Context) (ssh.Signer, error) {
	r, err := s.identity(ctx)
	if err != nil {
		return nil, err
	}
	pemBytes, err := s.v.Open(r.PrivateKey, identityAAD)
	if err != nil {
		return nil, fmt.Errorf("sshx: open the SSH key: %w", err)
	}
	return ssh.ParsePrivateKey(pemBytes)
}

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

func NormalizeAddress(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		host, port = strings.Trim(addr, "[]"), "22"
	}
	return net.JoinHostPort(strings.ToLower(host), port)
}
func (s *SSH) KnownHosts(ctx context.Context) ([]KnownHost, error) {
	return db.Select[KnownHost](ctx, s.d.R, selKnown+`ORDER BY pending_fingerprint IS NULL, address`)
}
func (s *SSH) known(ctx context.Context, address string) (*hostRow, error) {
	r, ok, err := db.GetOpt[hostRow](ctx, s.d.R, selHost+`WHERE address = ?`, address)
	if err != nil || !ok {
		return nil, err
	}
	return &r, nil
}
func (s *SSH) KnownHost(ctx context.Context, address string) (KnownHost, error) {
	h, err := db.Get[KnownHost](ctx, s.d.R, selKnown+`WHERE address = ?`, NormalizeAddress(address))
	if errors.Is(err, db.ErrNotFound) {
		return h, ErrNotFound
	}
	return h, err
}

func (s *SSH) Pin(ctx context.Context, address, subject string, key ssh.PublicKey, actor string) error {
	address = NormalizeAddress(address)
	return s.write(ctx, func(x *txRun) {
		cur, ok, err := db.GetOpt[hostRow](ctx, x.tx, selHost+`WHERE address = ?`, address)
		if x.err = err; x.err != nil || ok {
			if x.err == nil && !bytes.Equal(cur.PublicKey, key.Marshal()) {
				x.err = ErrHostKnown
			}
			return
		}
		now, fp := s.now(), ssh.FingerprintSHA256(key)
		x.exec(`INSERT INTO known_hosts (address, subject, key_type, public_key, fingerprint, first_seen_at, accepted_at, last_used_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			address, subject, key.Type(), key.Marshal(), fp, now, now, now)
		x.hostEvent("ssh.host_key_pinned", address, actor, map[string]any{"address": address, "fingerprint": fp})
	})
}
func (s *SSH) Accept(ctx context.Context, id int64, actor string) error {
	return s.write(ctx, func(x *txRun) {
		r := txGet[hostRow](x, ErrNotFound, selHost+`WHERE id = ?`, id)
		if x.err == nil && r.PendingFingerprint == "" {
			x.err = ErrNoPending
		}
		x.exec(`UPDATE known_hosts SET key_type = pending_key_type, public_key = pending_public_key, fingerprint = pending_fingerprint, accepted_at = ?, pending_key_type = NULL, pending_public_key = NULL, pending_fingerprint = NULL, pending_seen_at = NULL WHERE id = ?`, s.now(), id)
		x.hostEvent("ssh.host_key_accepted", r.Address, actor, map[string]any{"address": r.Address, "old": r.Fingerprint, "new": r.PendingFingerprint})
	})
}
func (s *SSH) Forget(ctx context.Context, id int64, actor string) error {
	return s.write(ctx, func(x *txRun) { x.forget(txGet[KnownHost](x, ErrNotFound, selKnown+`WHERE id = ?`, id), actor) })
}
func (s *SSH) ForgetSubject(ctx context.Context, subject, actor string) error {
	if subject == "" {
		return nil
	}
	return s.write(ctx, func(x *txRun) {
		rows, err := db.Select[KnownHost](ctx, x.tx, selKnown+`WHERE subject = ? ORDER BY id`, subject)
		x.err = err
		for _, h := range rows {
			x.forget(h, actor)
		}
	})
}
func (s *SSH) SetSubject(ctx context.Context, address, subject string) error {
	return s.write(ctx, func(x *txRun) {
		if ok, err := db.ExecChanged(ctx, x.tx, `UPDATE known_hosts SET subject = ? WHERE address = ?`, subject, NormalizeAddress(address)); err != nil || !ok {
			x.err = cmp.Or(err, ErrNotFound)
		}
	})
}
func (s *SSH) touch(ctx context.Context, address string) {
	if err := s.write(ctx, func(x *txRun) { x.exec(`UPDATE known_hosts SET last_used_at = ? WHERE address = ?`, s.now(), address) }); err != nil {
		s.log.Warn("sshx: known host last use", "address", address, "error", err)
	}
}
func (s *SSH) recordChange(ctx context.Context, address string, key ssh.PublicKey) (string, error) {
	fp := ssh.FingerprintSHA256(key)
	var old string
	err := s.write(ctx, func(x *txRun) {
		r := txGet[hostRow](x, nil, selHost+`WHERE address = ?`, address)
		if x.err != nil {
			return
		}
		if old = r.Fingerprint; r.PendingFingerprint == fp || r.Fingerprint == fp {
			return
		}
		x.exec(`UPDATE known_hosts SET pending_key_type = ?, pending_public_key = ?, pending_fingerprint = ?, pending_seen_at = ? WHERE id = ?`, key.Type(), key.Marshal(), fp, s.now(), r.ID)
		x.hostEvent("ssh.host_key_changed", address, events.ActorSystem, map[string]any{"address": address, "old": r.Fingerprint, "new": fp})
	})
	return old, err
}

func hostKeyAlgorithms(keyType string) []string {
	if keyType == ssh.KeyAlgoRSA {
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}
	}
	return []string{keyType}
}

type hostCheck struct {
	address, expectOf string
	known, expect     *hostRow
	mode              FirstContact
	key               ssh.PublicKey
	changed           bool
	unknown           *UnknownHostError
	other             *OtherHostError
}

func (h *hostCheck) callback(_ string, _ net.Addr, key ssh.PublicKey) error {
	h.key = key
	if h.known != nil {
		if bytes.Equal(key.Marshal(), h.known.PublicKey) {
			return nil
		}
		h.changed = true
		return &HostKeyChangedError{Address: h.address, Old: h.known.Fingerprint, New: ssh.FingerprintSHA256(key)}
	}
	if h.expect != nil && !bytes.Equal(key.Marshal(), h.expect.PublicKey) {
		h.other = &OtherHostError{Address: h.address, Want: h.expect.Fingerprint, Got: ssh.FingerprintSHA256(key), Of: h.expectOf}
		return h.other
	}
	if h.expect == nil && h.mode == ConfirmFirstContact {
		h.unknown = &UnknownHostError{Address: h.address, Fingerprint: ssh.FingerprintSHA256(key), Key: key}
		return h.unknown
	}
	return nil
}

type Client struct {
	ssh, jump  *ssh.Client
	log        *jobs.Logger
	closeGrace time.Duration
	opening    func()
	stop       chan struct{}
	stopOnce   sync.Once
	broke      sync.Once
}

func isType[T error](err error) bool { var t T; return errors.As(err, &t) }
func permanentIfFinal(err error) error {
	if isType[*HostKeyChangedError](err) || isType[*UnknownHostError](err) || isType[*OtherHostError](err) ||
		errors.Is(err, ErrAuth) || errors.Is(err, tailnet.ErrOff) || errors.Is(err, ErrNoIdentity) {
		return jobs.Permanent(err)
	}
	return err
}

func (s *SSH) Connect(ctx context.Context, t Target, log *jobs.Logger) (*Client, error) {
	signer, err := s.signer(ctx)
	if err != nil {
		return nil, jobs.Permanent(err)
	}
	var jump *ssh.Client
	if t.Jump != nil {
		if jump, err = s.dialHop(ctx, *t.Jump, t.Network, nil, t.JumpFirstContact, "", signer, log); err != nil {
			return nil, permanentIfFinal(&HopError{Jump: true, Address: NormalizeAddress(t.Jump.Address), Err: err})
		}
	}
	c, err := s.dialHop(ctx, t.Hop, t.Network, jump, t.FirstContact, t.SameKeyAs, signer, log)
	if err != nil {
		if jump != nil {
			_ = jump.Close()
		}
		return nil, permanentIfFinal(&HopError{Address: NormalizeAddress(t.Address), Err: err})
	}
	cl, probe := &Client{ssh: c, jump: jump, log: log, closeGrace: s.CloseGrace, stop: make(chan struct{})}, c
	if t.NoGlobalRequests {
		probe = jump
	}
	if probe != nil {
		go s.keepAlive(cl, probe)
	}
	return cl, nil
}

func (s *SSH) dialHop(ctx context.Context, h Hop, network Network, via *ssh.Client, mode FirstContact, sameKeyAs string, signer ssh.Signer, log *jobs.Logger) (*ssh.Client, error) {
	address := NormalizeAddress(h.Address)
	known, err := s.known(ctx, address)
	if err != nil {
		return nil, err
	}
	if known != nil && known.PendingFingerprint != "" {
		return nil, &HostKeyChangedError{Address: address, Old: known.Fingerprint, New: known.PendingFingerprint, TypeChanged: known.PendingKeyType != known.KeyType}
	}
	check, algos := &hostCheck{address: address, known: known, mode: mode}, firstContactAlgorithms
	if known != nil {
		algos = hostKeyAlgorithms(known.KeyType)
	} else if sameKeyAs != "" {
		of := NormalizeAddress(sameKeyAs)
		ref, err := s.known(ctx, of)
		if err != nil || ref == nil {
			return nil, cmp.Or(err, fmt.Errorf("sshx: %s has no pinned key to compare %s with", of, address))
		}
		check.expect, check.expectOf, algos = ref, of, hostKeyAlgorithms(ref.KeyType)
	}
	cfg := &ssh.ClientConfig{User: h.User, Auth: authMethods(h, signer), HostKeyCallback: check.callback, HostKeyAlgorithms: algos}
	dial := func() (net.Conn, error) { return s.dial(ctx, address, network, via) }
	conn, err := dial()
	if err != nil {
		return nil, err
	}
	client, err := s.handshake(ctx, conn, address, cfg)
	if err != nil {
		return nil, s.explain(ctx, err, check, dial, signer, h.User)
	}
	if known != nil {
		s.touch(ctx, address)
		return client, nil
	}
	if err := s.Pin(ctx, address, h.Subject, check.key, events.ActorSystem); err != nil {
		_ = client.Close()
		return nil, err
	}
	if log != nil {
		log.Info("Pinned the host key of %s (%s)", address, ssh.FingerprintSHA256(check.key))
	}
	return client, nil
}

func authMethods(h Hop, signer ssh.Signer) []ssh.AuthMethod {
	if h.Password == "" {
		return []ssh.AuthMethod{ssh.PublicKeys(signer)}
	}
	return []ssh.AuthMethod{
		ssh.Password(h.Password),
		ssh.KeyboardInteractive(func(_, _ string, qs []string, _ []bool) ([]string, error) {
			return slices.Repeat([]string{h.Password}, len(qs)), nil
		}),
	}
}

func (s *SSH) explain(ctx context.Context, err error, check *hostCheck, dial func() (net.Conn, error), signer ssh.Signer, user string) error {
	recordChanged := func(key ssh.PublicKey, typeChanged bool) error {
		old, werr := s.recordChange(ctx, check.address, key)
		if werr != nil {
			return errors.Join(werr, err)
		}
		return &HostKeyChangedError{Address: check.address, Old: old, New: ssh.FingerprintSHA256(key), TypeChanged: typeChanged}
	}
	switch {
	case check.unknown != nil:
		return check.unknown
	case check.other != nil:
		return check.other
	case check.changed:
		return recordChanged(check.key, check.key.Type() != check.known.KeyType)
	}
	var neg *ssh.AlgorithmNegotiationError
	if check.known != nil && check.key == nil && errors.As(err, &neg) && neg.What == "host key" {
		if conn, derr := dial(); derr == nil {
			var got ssh.PublicKey
			cfg := &ssh.ClientConfig{User: user, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
				HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error { got = key; return errors.New("probed") }}
			if c, herr := s.handshake(ctx, conn, "probe", cfg); herr == nil {
				_ = c.Close()
			}
			if got != nil {
				return recordChanged(got, true)
			}
		}
	}
	if strings.Contains(err.Error(), "unable to authenticate") {
		return fmt.Errorf("%w: %v", ErrAuth, err)
	}
	return err
}

func (s *SSH) dial(ctx context.Context, address string, network Network, via *ssh.Client) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, s.DialTimeout)
	defer cancel()
	switch {
	case via != nil:
		type res struct {
			c   net.Conn
			err error
		}
		ch := make(chan res, 1)
		go func() { c, err := via.Dial("tcp", address); ch <- res{c, err} }()
		select {
		case r := <-ch:
			return r.c, r.err
		case <-ctx.Done():
			go func() {
				if r := <-ch; r.c != nil {
					_ = r.c.Close()
				}
			}()
			return nil, ctx.Err()
		}
	case network == Tailnet:
		if s.tailnet == nil {
			return nil, tailnet.ErrOff
		}
		return s.tailnet(ctx, "tcp", address)
	case s.Dial != nil:
		return s.Dial(ctx, "tcp", address)
	default:
		return (&net.Dialer{}).DialContext(ctx, "tcp", address)
	}
}

func (s *SSH) handshake(ctx context.Context, conn net.Conn, address string, cfg *ssh.ClientConfig) (*ssh.Client, error) {
	_ = conn.SetDeadline(time.Now().Add(s.HandshakeTimeout))
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()
	c, chans, reqs, err := ssh.NewClientConn(conn, address, cfg)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return ssh.NewClient(c, chans, reqs), nil
}

func (s *SSH) keepAlive(c *Client, probe *ssh.Client) {
	t := time.NewTicker(s.KeepAlive)
	defer t.Stop()
	for misses := 0; ; {
		select {
		case <-c.stop:
			return
		case <-t.C:
		}
		done := make(chan error, 1)
		go func() { _, _, err := probe.SendRequest("keepalive@openssh.com", true, nil); done <- err }()
		select {
		case err := <-done:
			if err == nil {
				misses = 0
				continue
			}
			c.drop()
			return
		case <-time.After(s.KeepAlive):
			if misses++; misses >= keepAliveMisses {
				_ = c.Close()
				return
			}
		case <-c.stop:
			return
		}
	}
}

type RunOptions struct {
	Timeout time.Duration
	Stdin   io.Reader
	Log     *jobs.Logger
}
type Result struct {
	ExitCode       int
	Stdout, Stderr []byte
}
type TransferOptions struct{ Timeout time.Duration }

func (c *Client) runBounded(ctx context.Context, timeout, defaultTimeout time.Duration, fn func(onOpen func(func())) error) error {
	if c.Closed() {
		return ErrClosed
	}
	abortCh, done := make(chan func(), 1), make(chan error, 1)
	go func() {
		if c.opening != nil {
			c.opening()
		}
		done <- fn(func(abort func()) { abortCh <- abort })
	}()
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	var ending error
	select {
	case err := <-done:
		if err != nil && lost(err) {
			c.drop()
		}
		return err
	case <-timer.C:
		ending = ErrTimeout
	case <-ctx.Done():
		ending = ctx.Err()
	}
	wait := func() bool {
		select {
		case err := <-done:
			_ = err
			return true
		case <-time.After(c.closeGrace):
			return false
		}
	}
	select {
	case abort := <-abortCh:
		go abort()
		if wait() {
			return ending
		}
	default:
	}
	_ = c.Close()
	wait()
	return ending
}

type capGate struct {
	mu     sync.Mutex
	buf    []byte
	log    io.WriteCloser
	closed bool
}

func (g *capGate) Write(p []byte) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return len(p), nil
	}
	if room := OutputCap - len(g.buf); room > 0 {
		g.buf = append(g.buf, p[:min(room, len(p))]...)
	}
	if g.log != nil {
		return g.log.Write(p)
	}
	return len(p), nil
}
func (g *capGate) shut() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
	if g.log != nil {
		_ = g.log.Close()
	}
}

func (c *Client) Run(ctx context.Context, cmd string, o RunOptions) (Result, error) {
	if c.Closed() {
		return Result{ExitCode: -1}, ErrClosed
	}
	gOut, gErr := &capGate{}, &capGate{}
	if o.Log != nil {
		gOut.log, gErr.log = o.Log.Writer("info"), o.Log.Writer("warn")
	}
	err := c.runBounded(ctx, o.Timeout, DefaultCommandTimeout, func(onOpen func(func())) error {
		sess, err := c.ssh.NewSession()
		if err != nil {
			return err
		}
		defer func() { _ = sess.Close() }()
		sess.Stdout, sess.Stderr, sess.Stdin = gOut, gErr, o.Stdin
		onOpen(func() { _ = sess.Signal(ssh.SIGKILL); _ = sess.Close() })
		if err := sess.Start(cmd); err != nil {
			return err
		}
		return sess.Wait()
	})
	gOut.shut()
	gErr.shut()
	res := Result{ExitCode: -1, Stdout: gOut.buf, Stderr: gErr.buf}
	var exit *ssh.ExitError
	switch {
	case err == nil:
		res.ExitCode = 0
	case errors.As(err, &exit):
		res.ExitCode, err = exit.ExitStatus(), nil
	}
	return res, err
}

func lost(err error) bool {
	return isType[*ssh.ExitMissingError](err) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, sftp.ErrSSHFxConnectionLost)
}

func (c *Client) drop() {
	_ = c.Close()
	why := make(chan error, 1)
	go func() {
		err := c.ssh.Wait()
		if lost(err) && c.jump != nil {
			err = c.jump.Wait()
		}
		why <- err
	}()
	select {
	case err := <-why:
		if err != nil && !lost(err) && c.log != nil {
			c.broke.Do(func() { c.log.Warn("The connection broke: %v.", err) })
		}
	case <-time.After(c.closeGrace):
	}
}

func (c *Client) writeSFTP(ctx context.Context, path string, data []byte, mode fs.FileMode, atomic bool, timeout time.Duration) error {
	return c.runBounded(ctx, timeout, DefaultTransferTimeout, func(onOpen func(func())) error {
		sc, err := sftp.NewClient(c.ssh)
		if err != nil {
			return fmt.Errorf("sshx: start SFTP: %w", err)
		}
		defer func() { _ = sc.Close() }()
		onOpen(func() { _ = sc.Close() })
		dst, ok := path, false
		if atomic {
			dst += ".proxier-tmp"
		}
		f, err := sc.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
		if err != nil {
			return fmt.Errorf("sshx: create %s: %w", dst, err)
		}
		if atomic {
			defer func() {
				if !ok {
					_ = sc.Remove(dst)
				}
			}()
		}
		if _, err := f.Write(data); err != nil {
			_ = f.Close()
			return fmt.Errorf("sshx: write %s: %w", dst, err)
		}
		if atomic {
			if err := sc.Chmod(dst, mode); err != nil {
				_ = f.Close()
				return fmt.Errorf("sshx: chmod %s: %w", dst, err)
			}
			_ = f.Sync()
		}
		if err := f.Close(); err != nil {
			return fmt.Errorf("sshx: close %s: %w", dst, err)
		}
		if atomic {
			if err := sc.PosixRename(dst, path); err != nil {
				_ = sc.Remove(path)
				if err := sc.Rename(dst, path); err != nil {
					return fmt.Errorf("sshx: rename %s: %w", dst, err)
				}
			}
		}
		ok = true
		return nil
	})
}

func (c *Client) Upload(ctx context.Context, path string, data []byte, mode fs.FileMode, o TransferOptions) error {
	return c.writeSFTP(ctx, path, data, mode, true, o.Timeout)
}
func (c *Client) Put(ctx context.Context, path string, data []byte, o TransferOptions) error {
	return c.writeSFTP(ctx, path, data, 0, false, o.Timeout)
}
func (c *Client) Closed() bool {
	select {
	case <-c.stop:
		return true
	default:
		return false
	}
}
func (c *Client) Close() (err error) {
	c.stopOnce.Do(func() {
		close(c.stop)
		if c.jump != nil {
			err = c.jump.Close()
			_ = c.ssh.Close()
		} else {
			err = c.ssh.Close()
		}
	})
	return err
}
