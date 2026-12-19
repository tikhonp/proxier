package auth

import (
	"testing"
	"time"
)

func CodeAt(secretBase32 string, at time.Time) string {
	raw, err := b32.DecodeString(secretBase32)
	if err != nil {
		panic(err)
	}
	return hotp(raw, uint64(totpStep(at)), totpDigits)
}

func TestHOTPDriftAndEphemeral(t *testing.T) {
	secret := []byte("12345678901234567890")
	for unix, want := range map[int64]string{
		59: "94287082", 1111111109: "07081804", 1111111111: "14050471",
		1234567890: "89005924", 2000000000: "69279037", 20000000000: "65353130",
	} {
		if got := hotp(secret, uint64(totpStep(time.Unix(unix, 0))), 8); got != want {
			t.Errorf("T=%d: %s, want %s", unix, got, want)
		}
	}

	now := time.Unix(1_800_000_000, 0)
	cur := totpStep(now)
	code := func(step int64) string { return hotp(secret, uint64(step), totpDigits) }
	for _, tc := range []struct {
		code string
		last int64
		want int64
		ok   bool
	}{
		{code(cur - 1), 0, cur - 1, true}, {code(cur), 0, cur, true}, {code(cur + 1), 0, cur + 1, true},
		{code(cur - 2), 0, 0, false}, {code(cur + 2), 0, 0, false}, {code(cur), cur, 0, false}, {code(cur - 1), cur, 0, false},
		{code(cur)[:3] + " " + code(cur)[3:], 0, cur, true}, {"", 0, 0, false},
	} {
		if step, ok := matchTOTP(secret, tc.code, now, tc.last); ok != tc.ok || step != tc.want {
			t.Errorf("match(%q, last=%d) = %d,%v want %d,%v", tc.code, tc.last, step, ok, tc.want, tc.ok)
		}
	}

	e := &ephemeral[int]{ttl: time.Minute, max: 3, items: map[string]ephemeralItem[int]{}}
	a := e.put(time.Unix(0, 0), 1)
	v, _, ok1 := e.take(a, time.Unix(0, 0))
	_, _, ok2 := e.take(a, time.Unix(0, 0))
	b := e.put(time.Unix(0, 0), 2)
	_, _, ok3 := e.take(b, time.Unix(60, 0))
	first := e.put(time.Unix(0, 0), 1)
	for i := range 3 {
		e.put(time.Unix(int64(i+1), 0), i)
	}
	_, _, ok4 := e.take(first, time.Unix(0, 0))
	if !ok1 || v != 1 || ok2 || ok3 || len(e.items) != 3 || ok4 {
		t.Fatalf("ephemeral: %v %v %v %v %d %v", ok1, v, ok2, ok3, len(e.items), ok4)
	}
}
