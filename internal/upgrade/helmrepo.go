package upgrade

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	"go.yaml.in/yaml/v3"

	"github.com/provisosecurity/preamend/internal/versions"
)

const (
	maxIndexBytes = 64 << 20 // some public indexes are tens of MB
	maxChartBytes = 32 << 20
)

// ChartVersion is one entry of a Helm repository's index.yaml.
type ChartVersion struct {
	Version     string            `yaml:"version"`
	AppVersion  string            `yaml:"appVersion"`
	Description string            `yaml:"description"`
	URLs        []string          `yaml:"urls"`
	Annotations map[string]string `yaml:"annotations"`
	Deprecated  bool              `yaml:"deprecated"`
	Home        string            `yaml:"home"`
	Sources     []string          `yaml:"sources"`
	Digest      string            `yaml:"digest"`
}

// Index is a Helm repository's index.yaml.
type Index struct {
	Repository string                    `yaml:"-"`
	Entries    map[string][]ChartVersion `yaml:"entries"`
	oci        *ociRepo                  // set for an oci:// repository
}

// Client fetches from Helm repositories over HTTP. It fetches each index and
// chart once, and several goroutines may use it.
type Client struct {
	HTTP *http.Client
	// GitHubToken raises GitHub's limit for reading release notes. Optional.
	GitHubToken string
	// CacheDir keeps downloads between runs. Empty keeps nothing.
	CacheDir string
	// Logins are for private repositories and registries. Optional.
	Logins Logins

	github  string // another API address, for tests
	notes   memo[[]githubRelease]
	indexes memo[Index]
	charts  memo[*chart]
	gate    gate
}

// get fetches u, or uses the kept answer if the server says it's unchanged.
func (c *Client) get(ctx context.Context, u string, limit int64) ([]byte, error) {
	file := c.cacheFile(u)
	asked, kept, _ := load(file)
	b, h, err := c.request(ctx, u, limit, asked)
	var status *statusError
	if errors.As(err, &status) && status.code == http.StatusNotModified && asked != "" {
		return kept, nil
	}
	if err != nil {
		return nil, err
	}
	if v := validator(h); v != "" {
		save(file, v, b)
	}
	return b, nil
}

func (c *Client) request(ctx context.Context, u string, limit int64, onlyIf string) ([]byte, http.Header, error) {
	return c.requestAs(ctx, u, limit, onlyIf, "")
}

func (c *Client) requestAs(ctx context.Context, u string, limit int64, onlyIf, auth string) ([]byte, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, nil, err
	}
	if c.GitHubToken != "" && strings.HasPrefix(u, c.githubAPI()+"/") {
		req.Header.Set("Authorization", "Bearer "+c.GitHubToken)
	}
	if k, v, ok := strings.Cut(onlyIf, ": "); ok {
		req.Header.Set(k, v)
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	leave := sync.OnceFunc(c.gate.enter(req.URL.Host))
	defer leave()
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode == http.StatusUnauthorized && req.Header.Get("Authorization") == "" {
			if l, ok := c.Logins.repo(u); ok {
				leave()
				return c.requestAs(ctx, u, limit, onlyIf, l.basic())
			}
		}
		return nil, nil, &statusError{u, resp.Status, resp.StatusCode}
	}
	b, err := readBody(resp, limit)
	return b, resp.Header, err
}

type statusError struct {
	url, status string
	code        int
}

func (e *statusError) Error() string {
	s := "GET " + e.url + ": " + e.status
	if e.code == http.StatusUnauthorized {
		s += " (if it's private, log in with helm repo add --username)"
	}
	return s
}

// readBody reads a response of at most limit bytes.
func readBody(resp *http.Response, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("GET %s: larger than %d MB", resp.Request.URL, limit>>20)
	}
	return b, err
}

// FetchIndex reads <repository>/index.yaml. An oci:// registry has no
// index, so its index is built from chart's tags.
func (c *Client) FetchIndex(ctx context.Context, repository, chart string) (Index, error) {
	key := strings.TrimSuffix(repository, "/")
	if strings.HasPrefix(key, "oci://") {
		key += "/" + chart // an OCI index covers one chart
	}
	return c.indexes.do(key, func() (Index, error) { return c.fetchIndex(ctx, repository, chart) })
}

func (c *Client) fetchIndex(ctx context.Context, repository, chart string) (Index, error) {
	if strings.HasPrefix(repository, "oci://") {
		return c.fetchOCIIndex(ctx, repository, chart)
	}
	b, err := c.get(ctx, strings.TrimSuffix(repository, "/")+"/index.yaml", maxIndexBytes)
	if err != nil {
		return Index{}, err
	}
	var idx Index
	if err := yaml.Unmarshal(b, &idx); err != nil {
		return Index{}, fmt.Errorf("%s/index.yaml: %w", repository, err)
	}
	idx.Repository = repository
	return idx, nil
}

// as returns e with its version written the way like writes it: charts such
// as cert-manager publish v1.21.3, while Terraform often says 1.21.3, and
// Helm takes either. An OCI tag must match exactly, so it stays as it is.
func (idx Index) as(e ChartVersion, like string) ChartVersion {
	if idx.oci != nil || like == "" || e.Version == "" {
		return e
	}
	bare := strings.TrimPrefix(e.Version, "v")
	if strings.HasPrefix(like, "v") {
		bare = "v" + bare
	}
	e.Version = bare
	return e
}

// Newest is the highest version of chart that is an upgrade from current
// within jump, skipping deprecated entries and other shapes (pre-releases of
// a release, say). ok is false when nothing newer fits.
func (idx Index) Newest(chart, current, jump string) (ChartVersion, bool) {
	var best ChartVersion
	var bestV versions.Version
	found := false
	for _, e := range idx.Entries[chart] {
		e = idx.as(e, current)
		if e.Deprecated || !versions.IsUpgrade(current, e.Version, jump) {
			continue
		}
		v, _ := versions.Parse(e.Version)
		if !found || versions.Compare(v, bestV) > 0 {
			best, bestV, found = e, v, true
		}
	}
	return best, found
}

// Between lists the entries after from, up to and including to, oldest
// first: the releases an upgrade would take in.
func (idx Index) Between(chart, from, to string) []ChartVersion {
	a, err1 := versions.Parse(from)
	b, err2 := versions.Parse(to)
	if err1 != nil || err2 != nil {
		return nil
	}
	var out []ChartVersion
	for _, e := range idx.Entries[chart] {
		e = idx.as(e, from)
		v, err := versions.Parse(e.Version)
		if err != nil || !versions.SameShape(v, a) {
			continue
		}
		if versions.Compare(v, a) > 0 && versions.Compare(v, b) <= 0 {
			out = append(out, e)
		}
	}
	slices.SortStableFunc(out, func(x, y ChartVersion) int {
		a, _ := versions.Parse(x.Version)
		b, _ := versions.Parse(y.Version)
		return versions.Compare(a, b)
	})
	return out
}

// Find returns the index entry for one exact version.
func (idx Index) Find(chart, version string) (ChartVersion, bool) {
	for _, e := range idx.Entries[chart] {
		if e = idx.as(e, version); e.Version == version {
			return e, true
		}
	}
	return ChartVersion{}, false
}

// fetchChart downloads and reads one chart version.
func (c *Client) fetchChart(ctx context.Context, idx Index, name string, cv ChartVersion) (*chart, error) {
	return c.charts.do(idx.Repository+" "+name+" "+cv.Version, func() (*chart, error) { return c.downloadChart(ctx, idx, name, cv) })
}

func (c *Client) downloadChart(ctx context.Context, idx Index, name string, cv ChartVersion) (*chart, error) {
	if idx.oci != nil {
		return idx.oci.chart(ctx, cv.Version)
	}
	if len(cv.URLs) == 0 {
		return nil, fmt.Errorf("%s %s has no download URL", name, cv.Version)
	}
	u, err := resolve(idx.Repository, cv.URLs[0])
	if err != nil {
		return nil, err
	}
	b, err := c.once("chart "+u+" "+cv.Digest, func() ([]byte, error) {
		b, _, err := c.request(ctx, u, maxChartBytes, "")
		return b, err
	})
	if err != nil {
		return nil, err
	}
	return readChart(b)
}

func resolve(repository, ref string) (string, error) {
	base, err := url.Parse(strings.TrimSuffix(repository, "/") + "/")
	if err != nil {
		return "", err
	}
	r, err := url.Parse(ref)
	if err != nil {
		return "", err
	}
	return base.ResolveReference(r).String(), nil
}
