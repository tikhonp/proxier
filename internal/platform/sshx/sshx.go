// Package sshx is Proxier's SSH/SFTP client with one sealed ed25519 identity and pinned host keys.
package sshx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"time"

	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/vault"
	"golang.org/x/crypto/ssh"
)

// Network selects how the first hop is dialled.
type Network int

const (
	Direct Network = iota
	Tailnet
)

// FirstContact governs an address with no pinned host key yet.
type FirstContact int

const (
	PinOnFirstContact FirstContact = iota
	ConfirmFirstContact
)

// Hop is one SSH endpoint.
type Hop struct {
	Address  string // "host:port"; port defaults to 22
	User     string
	Password string // optional first-contact password; never logged or stored
	Subject  string // owner subject, e.g. "server:12"
}

// Target is an SSH destination, optionally reached through Jump.
type Target struct {
	Hop
	Jump             *Hop
	Network          Network
	FirstContact     FirstContact
	JumpFirstContact FirstContact
	SameKeyAs        string // pinned address whose key Hop must match on first contact
	NoGlobalRequests bool   // true for targets (e.g. RouterOS) that break on SSH global requests
}

// HostKeyChangedError reports that a pinned address presented a different key.
type HostKeyChangedError struct {
	Address, Old, New string
	TypeChanged       bool
}

func (e *HostKeyChangedError) Error() string {
	what := "host key changed"
	if e.TypeChanged {
		what = "host key type changed"
	}
	return fmt.Sprintf("sshx: %s for %s (pinned %s, now %s): accept the new key in Settings → SSH", what, e.Address, e.Old, e.New)
}

// OtherHostError reports that an unpinned address presented a key other than Target.SameKeyAs.
type OtherHostError struct{ Address, Want, Got, Of string }

func (e *OtherHostError) Error() string {
	return fmt.Sprintf("sshx: %s answers with host key %s, not %s, which %s has: it is another machine", e.Address, e.Got, e.Want, e.Of)
}

// UnknownHostError is returned under ConfirmFirstContact for an unpinned address.
type UnknownHostError struct {
	Address, Fingerprint string
	Key                  ssh.PublicKey
}

func (e *UnknownHostError) Error() string {
	return fmt.Sprintf("sshx: first contact with %s (%s): confirm the fingerprint to trust it", e.Address, e.Fingerprint)
}

var (
	ErrTimeout    = errors.New("sshx: command timed out")
	ErrClosed     = errors.New("sshx: the connection is closed")
	ErrAuth       = errors.New("sshx: the host refused Proxier's key")
	ErrNoIdentity = errors.New("sshx: no SSH identity yet")
	ErrNotFound   = errors.New("sshx: no such known host")
	ErrNoPending  = errors.New("sshx: the host has no new key to accept")
	ErrHostKnown  = errors.New("sshx: the address is already pinned to another key")
)

// Dialer opens a network connection like net.Dialer.DialContext.
type Dialer func(ctx context.Context, network, addr string) (net.Conn, error)

// SSH is the platform's SSH client service.
type SSH struct {
	Now                           func() time.Time
	DialTimeout, HandshakeTimeout time.Duration
	KeepAlive                     time.Duration
	CloseGrace                    time.Duration
	Dial                          Dialer // test override for direct TCP dial

	d       *db.DB
	v       *vault.Vault
	ev      *events.Catalog
	st      *settings.Store
	tailnet Dialer
	log     *slog.Logger
}

// New builds an SSH service; tailnet may be nil.
func New(d *db.DB, v *vault.Vault, ev *events.Catalog, st *settings.Store, tailnet Dialer, log *slog.Logger) *SSH {
	return &SSH{
		Now: time.Now, DialTimeout: 15 * time.Second, HandshakeTimeout: 15 * time.Second, KeepAlive: 30 * time.Second,
		CloseGrace: 5 * time.Second, d: d, v: v, ev: ev, st: st, tailnet: tailnet, log: log,
	}
}

func (s *SSH) now() db.Time { return db.At(s.Now()) }

// Events are the event types recorded by sshx.
var Events = []events.Type{
	{Name: "ssh.key_generated", Module: "platform", Notify: true, Emoji: "🔐",
		Description: "Proxier's SSH key was regenerated: every server, jump host and router needs the new one.",
		NotifyIf:    func(p map[string]any) bool { b, _ := p["regenerated"].(bool); return b }},
	{Name: "ssh.host_key_pinned", Module: "platform", Description: "An SSH host key was pinned on first contact."},
	{Name: "ssh.host_key_changed", Module: "platform", Notify: true, Emoji: "🔐",
		Description: "A pinned SSH host key changed; work with that host stops."},
	{Name: "ssh.host_key_accepted", Module: "platform", Description: "A new SSH host key was accepted."},
	{Name: "ssh.host_forgotten", Module: "platform", Description: "A pinned SSH host key was forgotten."},
}

var (
	identitySubject = events.Subject{Type: "ssh", ID: "identity"}
	SubjectTypes    = []string{"ssh", "ssh_host"}
)

func hostSubject(address string) events.Subject { return events.Subject{Type: "ssh_host", ID: address} }

type capWriter struct {
	buf []byte
	max int
}

func (w *capWriter) Write(p []byte) (int, error) {
	if room := w.max - len(w.buf); room > 0 {
		w.buf = append(w.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

var _ io.Writer = (*capWriter)(nil)
