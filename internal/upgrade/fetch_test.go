package upgrade

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestClientFetchesOnceAndLimitsPerHost(t *testing.T) {
	var total, now, most atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		total.Add(1)
		n := now.Add(1)
		defer now.Add(-1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		time.Sleep(5 * time.Millisecond)
		_, _ = w.Write([]byte("entries: {}"))
	}))
	defer srv.Close()
	c := &Client{HTTP: http.DefaultClient}
	var wg sync.WaitGroup
	for i := range 60 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = c.FetchIndex(context.Background(), srv.URL+"/"+string(rune('a'+i%20)), "x")
		}()
	}
	wg.Wait()
	if total.Load() != 20 || most.Load() > perHost {
		t.Errorf("%d requests, want 20; %d at once, want at most %d", total.Load(), most.Load(), perHost)
	}
}
