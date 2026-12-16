package upgrade

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Logins says where Helm and Docker keep the logins of this machine. They
// are read only when a server asks for one, and sent only to that server.
type Logins struct {
	Registries []string // files in Docker's config.json format, first match wins
	Repos      string   // Helm's repositories.yaml
}

// LocalLogins are the files helm registry login, docker login and helm repo
// add write.
func LocalLogins() Logins {
	home, _ := os.UserHomeDir()
	helm := os.Getenv("HELM_CONFIG_HOME")
	switch {
	case helm != "":
	case os.Getenv("XDG_CONFIG_HOME") != "":
		helm = filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "helm")
	case runtime.GOOS == "darwin":
		helm = filepath.Join(home, "Library", "Preferences", "helm")
	case runtime.GOOS == "windows":
		helm = filepath.Join(os.Getenv("APPDATA"), "helm")
	default:
		helm = filepath.Join(home, ".config", "helm")
	}
	or := func(env, file string) string {
		if v := os.Getenv(env); v != "" {
			return v
		}
		return file
	}
	return Logins{
		Registries: []string{
			or("HELM_REGISTRY_CONFIG", filepath.Join(helm, "registry", "config.json")),
			filepath.Join(or("DOCKER_CONFIG", filepath.Join(home, ".docker")), "config.json"),
		},
		Repos: or("HELM_REPOSITORY_CONFIG", filepath.Join(helm, "repositories.yaml")),
	}
}

// login is a user and password, or a token that gets others.
type login struct{ user, password, refresh string }

func (l login) basic() string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(l.user+":"+l.password))
}

var helperName = regexp.MustCompile(`^[\w.-]+$`)

// registry finds the login for a registry host.
func (l Logins) registry(ctx context.Context, host string) (login, bool) {
	same := func(key string) bool {
		key = strings.TrimPrefix(strings.TrimPrefix(key, "https://"), "http://")
		key, _, _ = strings.Cut(key, "/")
		return key == host || host == "registry-1.docker.io" && dockerHub[key]
	}
	for _, file := range l.Registries {
		b, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		var conf struct {
			Auths map[string]struct {
				Auth, Username, Password, IdentityToken string
			}
			CredHelpers map[string]string
			CredsStore  string
		}
		if json.Unmarshal(b, &conf) != nil {
			continue
		}
		for key, name := range conf.CredHelpers {
			if same(key) {
				if found, ok := helper(ctx, name, key); ok {
					return found, true
				}
			}
		}
		for key, a := range conf.Auths {
			if !same(key) {
				continue
			}
			found := login{a.Username, a.Password, a.IdentityToken}
			if raw, err := base64.StdEncoding.DecodeString(a.Auth); err == nil && a.Auth != "" {
				found.user, found.password, _ = strings.Cut(string(raw), ":")
			}
			if found.password != "" || found.refresh != "" {
				return found, true
			}
			// The file only names the host: the secret is in the store.
			if conf.CredsStore != "" {
				if found, ok := helper(ctx, conf.CredsStore, key); ok {
					return found, true
				}
			}
		}
	}
	return login{}, false
}

// helper asks one of Docker's credential helpers, which keep logins in the
// system's keychain or get them from a cloud.
func helper(ctx context.Context, name, server string) (login, bool) {
	if !helperName.MatchString(name) {
		return login{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, "docker-credential-"+name, "get")
	c.Stdin = strings.NewReader(server)
	var out bytes.Buffer
	c.Stdout = &out
	var got struct{ Username, Secret string }
	if c.Run() != nil || json.Unmarshal(out.Bytes(), &got) != nil || got.Secret == "" {
		return login{}, false
	}
	if got.Username == "<token>" {
		return login{refresh: got.Secret}, true
	}
	return login{user: got.Username, password: got.Secret}, true
}

// repo finds the login for a URL in a repository added with helm repo add.
func (l Logins) repo(u string) (login, bool) {
	b, err := os.ReadFile(l.Repos)
	if err != nil {
		return login{}, false
	}
	var conf struct {
		Repositories []struct{ URL, Username, Password string }
	}
	if yaml.Unmarshal(b, &conf) != nil {
		return login{}, false
	}
	for _, r := range conf.Repositories {
		if r.URL != "" && r.Username != "" && strings.HasPrefix(u, strings.TrimSuffix(r.URL, "/")+"/") {
			return login{user: r.Username, password: r.Password}, true
		}
	}
	return login{}, false
}
