package upgrade

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Helm charts in an OCI registry: the repository oci://host/path holds the
// chart at host/path/<chart>, one tag per version. Tags can't hold "+", so
// Helm writes it as "_". Only anonymous pulls are supported: public
// registries, or ones that hand out anonymous tokens.
const (
	ociManifestType = "application/vnd.oci.image.manifest.v1+json"
	helmChartLayer  = "application/vnd.cncf.helm.chart.content.v1.tar+gzip"
	maxManifest     = 4 << 20
	maxTagPages     = 20
)

// retryStep is the first wait after a registry says "too many requests".
var retryStep = time.Second

var (
	authParam = regexp.MustCompile(`(\w+)="([^"]*)"`)
	nextLink  = regexp.MustCompile(`<([^>]+)>\s*;\s*rel="?next"?`)
)

// ociRepo is one chart's repository in a registry, with its pull token.
type ociRepo struct {
	c     *Client
	base  string // https://host
	name  string // path/chart
	mu    sync.Mutex
	token string
	manif memo[ociManifest]
	metas memo[ChartVersion]
}

type ociManifest struct {
	Config struct {
		Digest string `json:"digest"`
	} `json:"config"`
	Layers []struct {
		MediaType string `json:"mediaType"`
		Digest    string `json:"digest"`
	} `json:"layers"`
}

func newOCIRepo(c *Client, repository, chart string) (*ociRepo, error) {
	u, err := url.Parse(repository)
	if err != nil || u.Scheme != "oci" || u.Host == "" {
		return nil, fmt.Errorf("%s is not an oci://host/path repository", repository)
	}
	name := strings.Trim(u.Path, "/")
	if name != "" {
		name += "/"
	}
	host := u.Host
	if dockerHub[host] {
		host = "registry-1.docker.io" // docker.io itself serves the website
	}
	return &ociRepo{c: c, base: "https://" + host, name: name + chart}, nil
}

// dockerHub are the names Docker Hub goes by in oci:// references. Its
// registry API answers only at registry-1.docker.io.
var dockerHub = map[string]bool{"docker.io": true, "index.docker.io": true, "registry.hub.docker.com": true}

// get fetches a registry path or absolute URL, getting an anonymous token
// once if the registry asks for one.
func (r *ociRepo) get(ctx context.Context, ref, accept string, limit int64) ([]byte, http.Header, error) {
	u := ref
	if strings.HasPrefix(ref, "/") {
		u = r.base + ref
	}
	loggedIn, waits := false, 0
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, nil, err
		}
		if accept != "" {
			req.Header.Set("Accept", accept)
		}
		r.mu.Lock()
		if r.token != "" {
			req.Header.Set("Authorization", "Bearer "+r.token)
		}
		r.mu.Unlock()
		leave := sync.OnceFunc(r.c.gate.enter(req.URL.Host))
		resp, err := r.c.HTTP.Do(req)
		if err != nil {
			leave()
			return nil, nil, err
		}
		if resp.StatusCode == http.StatusUnauthorized && !loggedIn {
			loggedIn = true
			challenge := resp.Header.Get("WWW-Authenticate")
			resp.Body.Close()
			leave()
			if err := r.login(ctx, challenge); err != nil {
				return nil, nil, err
			}
			continue
		}
		if resp.StatusCode == http.StatusTooManyRequests && waits < 5 {
			resp.Body.Close()
			// Waiting keeps its place, so the whole host gets fewer requests.
			select { // 1, 2, 4, 8, then 16 steps
			case <-ctx.Done():
				leave()
				return nil, nil, ctx.Err()
			case <-time.After(retryStep << waits):
			}
			leave()
			waits++
			continue
		}
		defer leave()
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, nil, fmt.Errorf("GET %s: %s", u, resp.Status)
		}
		if ct := resp.Header.Get("Content-Type"); strings.HasPrefix(ct, "text/html") {
			return nil, nil, fmt.Errorf("GET %s: got a web page, not a registry API response", u)
		}
		b, err := readBody(resp, limit)
		return b, resp.Header, err
	}
}

// login gets an anonymous pull token from the realm the registry named.
func (r *ociRepo) login(ctx context.Context, challenge string) error {
	if !strings.HasPrefix(strings.ToLower(challenge), "bearer ") {
		return errors.New("the registry wants credentials; only anonymous pulls are supported")
	}
	p := map[string]string{}
	for _, m := range authParam.FindAllStringSubmatch(challenge, -1) {
		p[strings.ToLower(m[1])] = m[2]
	}
	realm, err := url.Parse(p["realm"])
	if err != nil || realm.Scheme != "https" {
		return fmt.Errorf("the registry's token realm %q is not https", p["realm"])
	}
	q := realm.Query()
	if p["service"] != "" {
		q.Set("service", p["service"])
	}
	scope := p["scope"]
	if scope == "" {
		scope = "repository:" + r.name + ":pull"
	}
	q.Set("scope", scope)
	realm.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return err
	}
	resp, err := r.c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("anonymous token for %s: %s (a private registry needs credentials, which aren't supported yet)", r.name, resp.Status)
	}
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&t); err != nil {
		return fmt.Errorf("anonymous token for %s: %w", r.name, err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.token = t.Token
	if r.token == "" {
		r.token = t.AccessToken
	}
	if r.token == "" {
		return fmt.Errorf("anonymous token for %s: empty", r.name)
	}
	return nil
}

// tags lists every tag, following the registry's pages.
func (r *ociRepo) tags(ctx context.Context) ([]string, error) {
	var out []string
	next := "/v2/" + r.name + "/tags/list?n=1000"
	for page := 0; next != "" && page < maxTagPages; page++ {
		b, h, err := r.get(ctx, next, "application/json", maxManifest)
		if err != nil {
			return nil, err
		}
		var l struct {
			Tags []string `json:"tags"`
		}
		if err := json.Unmarshal(b, &l); err != nil {
			return nil, fmt.Errorf("tag list of %s: %w", r.name, err)
		}
		out = append(out, l.Tags...)
		next = ""
		if m := nextLink.FindStringSubmatch(h.Get("Link")); m != nil {
			next = m[1]
		}
	}
	return out, nil
}

func (r *ociRepo) manifest(ctx context.Context, version string) (ociManifest, error) {
	return r.manif.do(version, func() (m ociManifest, err error) {
		tag := strings.ReplaceAll(version, "+", "_")
		b, _, err := r.get(ctx, "/v2/"+r.name+"/manifests/"+url.PathEscape(tag), ociManifestType, maxManifest)
		if err != nil {
			return m, err
		}
		if err := json.Unmarshal(b, &m); err != nil {
			return m, fmt.Errorf("manifest of %s:%s: %w", r.name, tag, err)
		}
		return m, nil
	})
}

// blob fetches a blob and checks it against its digest.
func (r *ociRepo) blob(ctx context.Context, digest string, limit int64) ([]byte, error) {
	want, ok := strings.CutPrefix(digest, "sha256:")
	if !ok {
		return nil, fmt.Errorf("blob %s: only sha256 digests are supported", digest)
	}
	return r.c.once("blob "+digest, func() ([]byte, error) {
		b, _, err := r.get(ctx, "/v2/"+r.name+"/blobs/"+digest, "", limit)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(b)
		if hex.EncodeToString(sum[:]) != want {
			return nil, fmt.Errorf("blob %s: content doesn't match its digest", digest)
		}
		return b, nil
	})
}

// describe fills a version's app version, description, annotations and
// deprecation from the chart metadata stored as the manifest's config.
func (r *ociRepo) describe(ctx context.Context, cv *ChartVersion) error {
	meta, err := r.metas.do(cv.Version, func() (meta ChartVersion, err error) {
		m, err := r.manifest(ctx, cv.Version)
		if err != nil {
			return meta, err
		}
		b, err := r.blob(ctx, m.Config.Digest, maxManifest)
		if err != nil {
			return meta, err
		}
		if err := json.Unmarshal(b, &meta); err != nil {
			return meta, fmt.Errorf("chart metadata of %s %s: %w", r.name, cv.Version, err)
		}
		return meta, nil
	})
	if err != nil {
		return err
	}
	meta.Version = cv.Version
	*cv = meta
	return nil
}

// chart downloads and reads one version.
func (r *ociRepo) chart(ctx context.Context, version string) (*chart, error) {
	m, err := r.manifest(ctx, version)
	if err != nil {
		return nil, err
	}
	for _, l := range m.Layers {
		if l.MediaType == helmChartLayer {
			b, err := r.blob(ctx, l.Digest, maxChartBytes)
			if err != nil {
				return nil, err
			}
			return readChart(b)
		}
	}
	return nil, fmt.Errorf("%s:%s holds no Helm chart", r.name, version)
}

// fetchOCIIndex builds an index from the chart's tags. Entries carry only
// versions; describe fills in the rest for the few versions that matter.
func (c *Client) fetchOCIIndex(ctx context.Context, repository, chart string) (Index, error) {
	r, err := newOCIRepo(c, repository, chart)
	if err != nil {
		return Index{}, err
	}
	tags, err := r.tags(ctx)
	if err != nil {
		return Index{}, err
	}
	idx := Index{Repository: repository, Entries: map[string][]ChartVersion{}, oci: r}
	for _, t := range tags {
		idx.Entries[chart] = append(idx.Entries[chart], ChartVersion{Version: strings.ReplaceAll(t, "_", "+")})
	}
	return idx, nil
}
