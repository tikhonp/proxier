package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRunUsage(t *testing.T) {
	for args, want := range map[string]int{"": 2, "nope": 2, "help": 0, "version": 0} {
		var out, errOut bytes.Buffer
		if got := run(strings.Fields(args), &out, &errOut); got != want {
			t.Errorf("run(%q) = %d, want %d", args, got, want)
		}
	}
}

func TestHealthcheckCommand(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	listen := srv.Listener.Addr().String()
	check := func(v string) int {
		return healthcheck(func(k string) string {
			if k == "PROXIER_LISTEN" {
				return v
			}
			return ""
		}, &bytes.Buffer{})
	}
	for _, tc := range []struct {
		name, listen string
		status       int
		closeSrv     bool
		want         int
	}{
		{"healthy", listen, http.StatusOK, false, 0},
		{":port form", ":" + listen[strings.LastIndex(listen, ":")+1:], http.StatusOK, false, 0},
		{"unhealthy", listen, http.StatusServiceUnavailable, false, 1},
		{"bad addr", "not an address", http.StatusOK, false, 1},
		{"closed", listen, http.StatusOK, true, 1},
	} {
		status = tc.status
		if tc.closeSrv {
			srv.Close()
		}
		if got := check(tc.listen); got != tc.want {
			t.Errorf("%s: exit %d, want %d", tc.name, got, tc.want)
		}
	}
}
