package upgrade

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// cacheFor is how long a file nothing has used stays on disk.
const cacheFor = 30 * 24 * time.Hour

// cacheFile is where the answer for key is kept, "" without a CacheDir.
func (c *Client) cacheFile(key string) string {
	if c.CacheDir == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(key))
	return filepath.Join(c.CacheDir, hex.EncodeToString(sum[:]))
}

// load returns a kept answer and the validator it came with: the header to
// ask with whether it changed, on the file's first line.
func load(file string) (validator string, body []byte, ok bool) {
	b, err := os.ReadFile(file)
	if err != nil {
		return "", nil, false
	}
	first, body, ok := bytes.Cut(b, []byte("\n"))
	now := time.Now()
	_ = os.Chtimes(file, now, now)
	return string(first), body, ok
}

// save keeps an answer. Failing to only costs a download next time.
func save(file, validator string, body []byte) {
	if file == "" || os.MkdirAll(filepath.Dir(file), 0o700) != nil {
		return
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), "tmp-")
	if err != nil {
		return
	}
	_, err = tmp.Write(append([]byte(validator+"\n"), body...))
	if tmp.Close() != nil || err != nil || os.Rename(tmp.Name(), file) != nil {
		_ = os.Remove(tmp.Name())
	}
}

// once returns the kept answer for key, or fetches and keeps it. It's for
// what never changes: a chart version, or a blob named by its digest.
func (c *Client) once(key string, fetch func() ([]byte, error)) ([]byte, error) {
	file := c.cacheFile(key)
	if _, b, ok := load(file); ok {
		return b, nil
	}
	b, err := fetch()
	if err == nil {
		save(file, "", b)
	}
	return b, err
}

// validator is the request header that asks "only if it changed".
func validator(h http.Header) string {
	if t := h.Get("ETag"); t != "" {
		return "If-None-Match: " + t
	}
	if t := h.Get("Last-Modified"); t != "" {
		return "If-Modified-Since: " + t
	}
	return ""
}

// CleanCache removes what hasn't been used for a month.
func (c *Client) CleanCache() {
	files, _ := os.ReadDir(c.CacheDir)
	for _, f := range files {
		if in, err := f.Info(); err == nil && time.Since(in.ModTime()) > cacheFor {
			_ = os.Remove(filepath.Join(c.CacheDir, f.Name()))
		}
	}
}
