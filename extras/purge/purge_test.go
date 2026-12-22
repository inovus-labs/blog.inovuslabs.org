package purge

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// cloudflare answers purge requests with the given status codes in turn, then with reply.
type cloudflare struct {
	mu       sync.Mutex
	statuses []int
	reply    string
	calls    []time.Time
	t        *testing.T
}

func (c *cloudflare) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	if string(body) != `{"hosts":["blog.example.org"]}` || r.Header.Get("Authorization") != "Bearer token" {
		c.t.Errorf("unexpected request: %s %q", body, r.Header.Get("Authorization"))
	}
	c.calls = append(c.calls, time.Now())
	if len(c.statuses) > 0 {
		w.WriteHeader(c.statuses[0])
		c.statuses = c.statuses[1:]
		return
	}
	io.WriteString(w, c.reply)
}

func (c *cloudflare) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.calls)
}

func newTestPurger(t *testing.T, reply string, statuses ...int) (*Purger, *cloudflare) {
	cf := &cloudflare{statuses: statuses, reply: reply, t: t}
	server := httptest.NewServer(cf)
	t.Cleanup(server.Close)
	p := New("zone", "token", "blog.example.org")
	p.url = server.URL
	p.settle, p.minGap = 50*time.Millisecond, 300*time.Millisecond
	p.retryDelays = []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}
	return p, cf
}

func TestRetries(t *testing.T) {
	const ok = `{"success":true}`
	cases := []struct {
		name      string
		reply     string
		statuses  []int
		wantCalls int
	}{
		{"success", ok, nil, 1},
		{"rate limited, then server error, then success", ok, []int{429, 503}, 3},
		{"bad token is not retried", ok, []int{403}, 1},
		{"gives up after three retries", ok, []int{500, 500, 500, 500, 500}, 4},
		{"no success reported is not retried", `{"success":false}`, nil, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, cf := newTestPurger(t, c.reply, c.statuses...)
			p.purge()
			if got := cf.count(); got != c.wantCalls {
				t.Errorf("got %d calls, want %d", got, c.wantCalls)
			}
		})
	}
}

func TestRunGroupsAndSpacesPurges(t *testing.T) {
	p, cf := newTestPurger(t, `{"success":true}`)
	go p.Run()

	for range 5 {
		p.Queue()
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(150 * time.Millisecond)
	if got := cf.count(); got != 1 {
		t.Fatalf("a burst of events gave %d purges, want 1", got)
	}

	p.Queue()
	time.Sleep(100 * time.Millisecond)
	if got := cf.count(); got != 1 {
		t.Fatalf("second purge came sooner than the minimum gap")
	}
	time.Sleep(400 * time.Millisecond)
	if got := cf.count(); got != 2 {
		t.Fatalf("got %d purges, want 2", got)
	}
	cf.mu.Lock()
	defer cf.mu.Unlock()
	if gap := cf.calls[1].Sub(cf.calls[0]); gap < p.minGap {
		t.Errorf("purges were %v apart, want at least %v", gap, p.minGap)
	}
}
