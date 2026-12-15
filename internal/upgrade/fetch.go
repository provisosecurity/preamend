package upgrade

import "sync"

// perHost is how many requests one server gets at a time. More than a few
// makes public registries answer "too many requests".
const perHost = 4

// memo runs a function once per key and keeps its result, errors included.
type memo[V any] struct {
	mu sync.Mutex
	m  map[string]func() (V, error)
}

func (c *memo[V]) do(key string, f func() (V, error)) (V, error) {
	c.mu.Lock()
	if c.m == nil {
		c.m = map[string]func() (V, error){}
	}
	once, ok := c.m[key]
	if !ok {
		once = sync.OnceValues(f)
		c.m[key] = once
	}
	c.mu.Unlock()
	return once()
}

// gate limits the requests to each host. The zero value works.
type gate struct {
	mu    sync.Mutex
	hosts map[string]chan struct{}
}

// enter waits for a place and returns the function that gives it back.
func (g *gate) enter(host string) func() {
	g.mu.Lock()
	if g.hosts == nil {
		g.hosts = map[string]chan struct{}{}
	}
	ch := g.hosts[host]
	if ch == nil {
		ch = make(chan struct{}, perHost)
		g.hosts[host] = ch
	}
	g.mu.Unlock()
	ch <- struct{}{}
	return func() { <-ch }
}
