package serverstest

import (
	"context"
	"testing"

	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/jobs/jobstest"
	"github.com/tikhonp/proxier/internal/platform/sshx"
	"golang.org/x/crypto/ssh"
)

// SSHEnv is an SSH client with an identity on a migrated database, for tests
// of package remote that need a connection but not the whole module.
type SSHEnv struct {
	T       testing.TB
	SSH     *sshx.SSH
	Jobs    *jobstest.Harness
	Key     ssh.PublicKey
	KeyLine string
}

// NewSSHEnv builds the client.
func NewSSHEnv(t testing.TB) *SSHEnv {
	t.Helper()
	h := jobstest.New(t)
	if err := h.Events.Declare(sshx.Events...); err != nil {
		t.Fatal(err)
	}
	if err := h.Settings.Register(sshx.Section); err != nil {
		t.Fatal(err)
	}
	s := sshx.New(h.DB, h.Vault, h.Events, h.Settings, nil, dbtest.Discard)
	if err := s.EnsureIdentity(context.Background(), "Proxier"); err != nil {
		t.Fatal(err)
	}
	line, _, err := s.PublicKey(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil {
		t.Fatal(err)
	}
	return &SSHEnv{T: t, SSH: s, Jobs: h, Key: pub, KeyLine: line}
}

// Access installs the deploy user with Proxier's key and sudo, and connects.
func (e *SSHEnv) Access(v *VPS) *sshx.Client {
	e.T.Helper()
	v.AddUser("proxier", e.KeyLine)
	v.SetSudoers("proxier ALL=(ALL) NOPASSWD:ALL\n")
	v.AuthorizeKey("proxier", e.Key)
	c, err := e.SSH.Connect(context.Background(), sshx.Target{Hop: sshx.Hop{Address: v.Addr, User: "proxier", Subject: "server:1"}}, nil)
	if err != nil {
		e.T.Fatalf("connect as proxier: %v", err)
	}
	e.T.Cleanup(func() { _ = c.Close() })
	return c
}
