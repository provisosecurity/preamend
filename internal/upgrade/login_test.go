package upgrade

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrivateRegistry(t *testing.T) {
	var srv *httptest.Server
	basic, anonymous := "", 0
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if r.URL.Path == "/token" {
			_ = r.ParseForm()
			switch {
			case auth == login{user: "me", password: "pw"}.basic(), r.PostForm.Get("refresh_token") == "refresh":
				fmt.Fprint(w, `{"token":"mine"}`)
			case auth == "":
				anonymous++
				fmt.Fprint(w, `{"token":"anon"}`)
			default:
				w.WriteHeader(http.StatusForbidden)
			}
			return
		}
		if auth == "Bearer mine" || basic != "" && auth == basic {
			fmt.Fprint(w, `{"tags":["1.0.0"]}`)
			return
		}
		challenge := `Bearer realm="` + srv.URL + `/token",service="s"`
		if basic != "" {
			challenge = `Basic realm="x"`
		}
		w.Header().Set("WWW-Authenticate", challenge)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "https://")
	dir := t.TempDir()
	config := func(body string) Logins {
		p := filepath.Join(dir, "config.json")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return Logins{Registries: []string{filepath.Join(dir, "missing.json"), p}}
	}
	helper := filepath.Join(dir, "docker-credential-fake")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\nread h\n[ \"$h\" = "+host+" ] && echo '{\"Username\":\"me\",\"Secret\":\"pw\"}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	me := base64.StdEncoding.EncodeToString([]byte("me:pw"))

	tags := func(l Logins) error {
		c := &Client{HTTP: srv.Client(), Logins: l}
		idx, err := c.FetchIndex(context.Background(), "oci://"+host+"/charts", "c")
		if err == nil && len(idx.Entries["c"]) != 1 {
			t.Errorf("tags %v", idx.Entries)
		}
		return err
	}
	for name, body := range map[string]string{
		"password": `{"auths":{"` + host + `":{"auth":"` + me + `"}}}`,
		"token":    `{"auths":{"https://` + host + `/v1/":{"identitytoken":"refresh"}}}`,
		"helper":   `{"credHelpers":{"` + host + `":"fake"}}`,
		"store":    `{"auths":{"` + host + `":{}},"credsStore":"fake"}`,
	} {
		if err := tags(config(body)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if anonymous != 4 {
		t.Errorf("%d anonymous tries, want one before each login", anonymous)
	}
	// Another host's login is no use, and isn't sent.
	for _, body := range []string{`{"auths":{"other.example":{"auth":"` + me + `"}}}`, `{"credHelpers":{"` + host + `":"../fake"}}`, `not json`} {
		if err := tags(config(body)); err == nil || !strings.Contains(err.Error(), "helm registry login "+host) {
			t.Errorf("with %s: %v", body, err)
		}
	}
	basic = login{user: "me", password: "pw"}.basic()
	if err := tags(config(`{"auths":{"` + host + `":{"auth":"` + me + `"}}}`)); err != nil {
		t.Errorf("basic: %v", err)
	}
}

func TestPrivateRepository(t *testing.T) {
	sent := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			sent += r.URL.Path + " "
		}
		if strings.HasPrefix(r.URL.Path, "/private") && r.Header.Get("Authorization") != (login{user: "me", password: "pw"}).basic() {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fmt.Fprint(w, "entries: {}\n")
	}))
	defer srv.Close()
	p := filepath.Join(t.TempDir(), "repositories.yaml")
	if err := os.WriteFile(p, []byte("repositories:\n- {url: "+srv.URL+"/private/, username: me, password: pw}\n- {url: "+srv.URL+"/public, username: me, password: pw}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Client{HTTP: srv.Client(), Logins: Logins{Repos: p}}
	for path, ok := range map[string]bool{"/private": true, "/public": true, "/private-too": false} {
		if _, err := c.FetchIndex(context.Background(), srv.URL+path, "c"); (err == nil) != ok {
			t.Errorf("%s: %v", path, err)
		}
	}
	if sent != "/private/index.yaml " {
		t.Errorf("sent the login to %q, want only where it was asked for", sent)
	}
}
