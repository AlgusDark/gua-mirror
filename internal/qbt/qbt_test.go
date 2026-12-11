package qbt

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// fakeQBT mimics the qBittorrent WebUI endpoints the client uses. login
// writes the response to a login attempt with valid or invalid
// credentials, so each test can model the login contract of a given
// qBittorrent release.
type fakeQBT struct {
	login       func(w http.ResponseWriter, valid bool)
	reannounces int
}

func (f *fakeQBT) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/api/v2/auth/login":
		_ = r.ParseForm()
		valid := r.PostForm.Get("username") == "admin" && r.PostForm.Get("password") == "secret"
		if valid {
			http.SetCookie(w, &http.Cookie{Name: "SID", Value: "s1", Path: "/"})
		}
		f.login(w, valid)
	case "/api/v2/torrents/reannounce":
		if c, err := r.Cookie("SID"); err != nil || c.Value != "s1" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		f.reannounces++
		w.WriteHeader(http.StatusOK)
	default:
		http.NotFound(w, r)
	}
}

// qBittorrent up to 5.1 answers login with 200 and a body of "Ok." or
// "Fails.".
func loginV51(w http.ResponseWriter, valid bool) {
	if valid {
		_, _ = io.WriteString(w, "Ok.")
		return
	}
	_, _ = io.WriteString(w, "Fails.")
}

// qBittorrent 5.2 and later answer a successful login with 204 No
// Content and invalid credentials with 401.
func loginV52(w http.ResponseWriter, valid bool) {
	if valid {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.WriteHeader(http.StatusUnauthorized)
}

func newTestClient(t *testing.T, f *fakeQBT, user, pass string) *Client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	log := slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
	c, err := New(srv.URL, user, pass, log)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func TestReannounceAllLogsIn(t *testing.T) {
	for _, tc := range []struct {
		name  string
		login func(http.ResponseWriter, bool)
	}{
		{"qBittorrent 5.1", loginV51},
		{"qBittorrent 5.2+", loginV52},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeQBT{login: tc.login}
			c := newTestClient(t, f, "admin", "secret")
			if err := c.ReannounceAll(context.Background()); err != nil {
				t.Fatalf("ReannounceAll: %v", err)
			}
			if f.reannounces != 1 {
				t.Fatalf("reannounces = %d, want 1", f.reannounces)
			}
		})
	}
}

func TestReannounceAllRejectsBadCredentials(t *testing.T) {
	for _, tc := range []struct {
		name  string
		login func(http.ResponseWriter, bool)
	}{
		{"qBittorrent 5.1", loginV51},
		{"qBittorrent 5.2+", loginV52},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeQBT{login: tc.login}
			c := newTestClient(t, f, "admin", "wrong")
			err := c.ReannounceAll(context.Background())
			if err == nil || !strings.Contains(err.Error(), "login failed") {
				t.Fatalf("ReannounceAll err = %v, want login failure", err)
			}
			if f.reannounces != 0 {
				t.Fatalf("reannounces = %d, want 0", f.reannounces)
			}
		})
	}
}
