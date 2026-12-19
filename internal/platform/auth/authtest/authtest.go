// Package authtest is a software passkey for tests.
package authtest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/url"
	"testing"

	"github.com/fxamacker/cbor/v2"
)

const (
	FlagUP = 0x01
	FlagUV = 0x04
	flagAT = 0x40
)

var b64 = base64.RawURLEncoding

type Authenticator struct {
	t            *testing.T
	key          *ecdsa.PrivateKey
	id, User     []byte
	Count        uint32
	Flags        byte
	Origin, RPID string
}

func New(t *testing.T, origin string) *Authenticator {
	t.Helper()
	u, err := url.Parse(origin)
	key, err2 := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil || err2 != nil {
		t.Fatal(err, err2)
	}
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	return &Authenticator{t: t, key: key, id: id, Flags: FlagUP | FlagUV, Origin: origin, RPID: u.Hostname()}
}

func (a *Authenticator) parseOpts(options []byte) (challenge, userID string) {
	a.t.Helper()
	var o struct {
		PublicKey struct {
			Challenge string `json:"challenge"`
			User      struct {
				ID string `json:"id"`
			} `json:"user"`
		} `json:"publicKey"`
	}
	if err := json.Unmarshal(options, &o); err != nil {
		a.t.Fatal(err)
	}
	return o.PublicKey.Challenge, o.PublicKey.User.ID
}
func (a *Authenticator) clientData(typ, challenge string) []byte {
	b, _ := json.Marshal(map[string]any{"type": typ, "challenge": challenge, "origin": a.Origin, "crossOrigin": false})
	return b
}
func (a *Authenticator) authData(extra []byte, flags byte) []byte {
	h := sha256.Sum256([]byte(a.RPID))
	return append(binary.BigEndian.AppendUint32(append(h[:], flags), a.Count), extra...)
}
func (a *Authenticator) wrap(resp map[string]any) []byte {
	id := b64.EncodeToString(a.id)
	body, _ := json.Marshal(map[string]any{"id": id, "rawId": id, "type": "public-key", "response": resp})
	return body
}

func (a *Authenticator) Create(options []byte) []byte {
	a.t.Helper()
	ch, uid := a.parseOpts(options)
	var err error
	if a.User, err = b64.DecodeString(uid); err != nil {
		a.t.Fatal(err)
	}
	x, y := make([]byte, 32), make([]byte, 32)
	a.key.X.FillBytes(x)
	a.key.Y.FillBytes(y)
	cose, err := cbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: x, -3: y})
	cred := append(append(binary.BigEndian.AppendUint16(make([]byte, 16), uint16(len(a.id))), a.id...), cose...)
	att, err2 := cbor.Marshal(map[string]any{"fmt": "none", "attStmt": map[string]any{}, "authData": a.authData(cred, a.Flags|flagAT)})
	if err != nil || err2 != nil {
		a.t.Fatal(err, err2)
	}
	return a.wrap(map[string]any{"clientDataJSON": b64.EncodeToString(a.clientData("webauthn.create", ch)), "attestationObject": b64.EncodeToString(att)})
}

func (a *Authenticator) Get(options []byte) []byte {
	a.t.Helper()
	ch, _ := a.parseOpts(options)
	cd, ad := a.clientData("webauthn.get", ch), a.authData(nil, a.Flags)
	h := sha256.Sum256(cd)
	sum := sha256.Sum256(append(append([]byte{}, ad...), h[:]...))
	sig, err := ecdsa.SignASN1(rand.Reader, a.key, sum[:])
	if err != nil {
		a.t.Fatal(err)
	}
	return a.wrap(map[string]any{
		"clientDataJSON": b64.EncodeToString(cd), "authenticatorData": b64.EncodeToString(ad),
		"signature": b64.EncodeToString(sig), "userHandle": b64.EncodeToString(a.User),
	})
}
