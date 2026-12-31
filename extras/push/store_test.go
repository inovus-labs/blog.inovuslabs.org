package push

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-sql-driver/mysql"
	"github.com/knadh/goyesql/v2"
)

// memStore stands in for MySQL; the tests below hold both to the same behaviour.
type memStore struct {
	mu   sync.Mutex
	max  int
	subs []Subscription
	sent map[string]string
	err  error
}

func (m *memStore) prepare(string) error { return m.err }

func (m *memStore) add(_ context.Context, sub Subscription, replaces string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return false, m.err
	}
	subs := slices.Clone(m.subs)
	if replaces != sub.Endpoint {
		subs = slices.DeleteFunc(subs, func(x Subscription) bool { return x.Endpoint == replaces })
	}
	i := slices.IndexFunc(subs, func(x Subscription) bool { return x.Endpoint == sub.Endpoint })
	if i >= 0 {
		subs[i] = sub
	} else if len(subs) >= m.max {
		return false, errFull
	} else {
		subs = append(subs, sub)
	}
	m.subs = subs
	return i < 0, nil
}

func (m *memStore) remove(_ context.Context, endpoints ...string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	m.subs = slices.DeleteFunc(slices.Clone(m.subs), func(x Subscription) bool { return slices.Contains(endpoints, x.Endpoint) })
	return nil
}

func (m *memStore) markSent(_ context.Context, id string, claim []byte) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return false, m.err
	}
	if m.sent == nil {
		m.sent = map[string]string{}
	}
	if _, ok := m.sent[id]; !ok {
		m.sent[id] = string(claim)
	}
	return m.sent[id] == string(claim), nil
}

func (m *memStore) all(context.Context) ([]Subscription, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.subs), m.err
}

func (m *memStore) fail(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.err = err
}

func stored(t testing.TB, s store) []Subscription {
	t.Helper()
	subs, err := s.all(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return subs
}

func endpoints(subs []Subscription) []string {
	var out []string
	for _, s := range subs {
		out = append(out, s.Endpoint)
	}
	slices.Sort(out)
	return out
}

// testDatabase needs EXTRAS_TEST_MYSQL, such as root:password@tcp(127.0.0.1:3306)/extras_test. It empties the push tables.
func testDatabase(t testing.TB) *sql.DB {
	t.Helper()
	dsn := os.Getenv("EXTRAS_TEST_MYSQL")
	if dsn == "" {
		t.Skip("EXTRAS_TEST_MYSQL is not set")
	}
	cfg, err := mysql.ParseDSN(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(cfg.DBName, "_test") {
		t.Fatalf("refusing to empty %q: the test database's name must end in _test", cfg.DBName)
	}
	cfg.InterpolateParams = true
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(3)
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec("DROP TABLE IF EXISTS push_subscriptions, push_sent"); err != nil {
		t.Fatal(err)
	}
	return db
}

func testStore(t testing.TB, db *sql.DB, max int) *mysqlStore {
	t.Helper()
	s, err := newStore(db, max)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestQueries(t *testing.T) {
	parsed, err := goyesql.ParseBytes(queryFile)
	if err != nil {
		t.Fatal(err)
	}
	q := reflect.ValueOf(testStore(t, nil, 1).q)
	if len(parsed) != q.NumField() {
		t.Errorf("queries.sql has %d queries, the struct has %d", len(parsed), q.NumField())
	}
	for i := range q.NumField() {
		name, text := q.Type().Field(i).Name, q.Field(i).String()
		if text == "" {
			t.Errorf("%s is empty", name)
		}
		if strings.Contains(text, "--") {
			t.Errorf("%s has a comment inside, which cuts off the rest of the query", name)
		}
	}
}

func eachStore(t *testing.T, max int, test func(t *testing.T, s store)) {
	t.Run("memory", func(t *testing.T) { test(t, &memStore{max: max}) })
	t.Run("mysql", func(t *testing.T) {
		s := testStore(t, testDatabase(t), max)
		if err := s.prepare(filepath.Join(t.TempDir(), "push.json")); err != nil {
			t.Fatal(err)
		}
		test(t, s)
	})
}

func testSub(name string) Subscription {
	return Subscription{Endpoint: "https://fcm.googleapis.com/" + name, P256dh: "k-" + name, Auth: "s-" + name, Added: time.Now()}
}

func TestStore(t *testing.T) {
	eachStore(t, 2, func(t *testing.T, s store) {
		a, b, c := testSub("a"), testSub("b"), testSub("c")
		steps := []struct {
			name     string
			sub      Subscription
			replaces string
			added    bool
			err      error
		}{
			{"a", a, "", true, nil},
			{"a again", a, "", false, nil},
			{"b", b, "", true, nil},
			{"c past the limit", c, "", false, errFull},
			{"c past the limit, replacing an unknown one", c, "https://fcm.googleapis.com/x", false, errFull},
			{"c replacing a", c, a.Endpoint, true, nil},
			{"c replacing itself", c, c.Endpoint, false, nil},
		}
		for _, step := range steps {
			if added, err := s.add(t.Context(), step.sub, step.replaces); added != step.added || !errors.Is(err, step.err) {
				t.Fatalf("add %s: %v %v", step.name, added, err)
			}
		}
		b.P256dh = "k2-new"
		if added, err := s.add(t.Context(), b, ""); added || err != nil {
			t.Fatalf("update b: %v %v", added, err)
		}
		if err := s.remove(t.Context(), "https://fcm.googleapis.com/unknown"); err != nil {
			t.Fatal(err)
		}
		got := stored(t, s)
		if fmt.Sprint(endpoints(got)) != fmt.Sprint([]string{b.Endpoint, c.Endpoint}) {
			t.Fatalf("stored %v", endpoints(got))
		}
		for _, sub := range got {
			if sub.Endpoint == b.Endpoint && (sub.P256dh != "k2-new" || sub.Auth != b.Auth) {
				t.Errorf("b was not updated: %+v", sub)
			}
		}
		if err := s.remove(t.Context(), b.Endpoint, c.Endpoint); err != nil || len(stored(t, s)) != 0 {
			t.Fatalf("remove: %v", err)
		}
		if err := s.remove(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

// MySQL's usual comparison would take these for one browser.
func TestStoreKeepsCase(t *testing.T) {
	eachStore(t, 10, func(t *testing.T, s store) {
		s.add(t.Context(), testSub("abc"), "")
		if added, err := s.add(t.Context(), testSub("ABC"), ""); !added || err != nil {
			t.Fatalf("an endpoint that differs only in case: %v %v", added, err)
		}
		s.remove(t.Context(), testSub("ABC").Endpoint)
		if got := stored(t, s); len(got) != 1 || got[0].Endpoint != testSub("abc").Endpoint || got[0].P256dh != "k-abc" {
			t.Errorf("left %+v", got)
		}
	})
}

func TestMarkSent(t *testing.T) {
	eachStore(t, 10, func(t *testing.T, s store) {
		steps := []struct {
			name, post, claim string
			first             bool
		}{
			{"new post", "6b2e13c1bc85e900011e713d", "claim-1-16-bytes", true},
			{"the same claim again", "6b2e13c1bc85e900011e713d", "claim-1-16-bytes", true},
			{"another claim", "6b2e13c1bc85e900011e713d", "claim-2-16-bytes", false},
			{"another post", "6b2e13c1bc85e900011e713e", "claim-2-16-bytes", true},
		}
		for _, step := range steps {
			if first, err := s.markSent(t.Context(), step.post, []byte(step.claim)); first != step.first || err != nil {
				t.Errorf("%s: %v %v", step.name, first, err)
			}
		}
	})
}

// A MySQL that accepts connections and never answers must not hold requests, or enough of them fill the memory.
func TestDatabaseHangs(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	cfg := mysql.NewConfig()
	cfg.Net, cfg.Addr = "tcp", l.Addr().String()
	connector, err := mysql.NewConnector(cfg)
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(connector)
	defer db.Close()
	db.SetMaxOpenConns(3)
	s := testStore(t, db, 10)
	s.timeout = 100 * time.Millisecond
	s.ready.Store(true)

	start := time.Now()
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Go(func() {
			_, err1 := s.add(t.Context(), testSub(fmt.Sprint(i)), "")
			_, err2 := s.markSent(t.Context(), "post", make([]byte, claimSize))
			_, err3 := s.all(t.Context())
			if err1 == nil || err2 == nil || err3 == nil || s.remove(t.Context(), "x") == nil {
				t.Error("a database that never answers gave no error")
			}
		})
	}
	wg.Wait()
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("50 requests of 4 calls took %s, want about 400ms", took)
	}

	s.timeout = time.Minute
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start = time.Now()
	if _, err := s.add(ctx, testSub("gone"), ""); err == nil || time.Since(start) > time.Second {
		t.Errorf("a request whose browser left: %v after %s", err, time.Since(start))
	}
}

func TestStoreConcurrentUse(t *testing.T) {
	eachStore(t, 1000, func(t *testing.T, s store) {
		var wg sync.WaitGroup
		var mu sync.Mutex
		firsts := 0
		for i := range 40 {
			wg.Go(func() {
				sub := testSub(fmt.Sprint(i))
				if added, err := s.add(t.Context(), sub, testSub(fmt.Sprint("old", i)).Endpoint); !added || err != nil {
					t.Errorf("add %d: %v %v", i, added, err)
				}
				first, err := s.markSent(t.Context(), fmt.Sprint("post", i%5), fmt.Appendf(nil, "claim-%010d", i))
				if err != nil {
					t.Errorf("markSent: %v", err)
				}
				if first {
					mu.Lock()
					firsts++
					mu.Unlock()
				}
				if i%2 == 0 {
					if err := s.remove(t.Context(), sub.Endpoint); err != nil {
						t.Errorf("remove %d: %v", i, err)
					}
				}
				if _, err := s.all(t.Context()); err != nil {
					t.Errorf("all: %v", err)
				}
			})
		}
		wg.Wait()
		if n := len(stored(t, s)); n != 20 || firsts != 5 {
			t.Errorf("%d subscriptions and %d first sends, want 20 and 5", n, firsts)
		}
	})
}

const oldFile = `{"subscriptions":[
	{"endpoint":"https://fcm.googleapis.com/a","p256dh":"ka","auth":"sa","added":"2026-12-26T21:19:03.123456Z"},
	{"endpoint":"https://fcm.googleapis.com/b","p256dh":"kb","auth":"sb","added":"2026-12-27T06:53:10Z"}],
	"sent":["6b2e13c1bc85e900011e713d","6b2e13c1bc85e900011e713e"]}`

func TestImportFile(t *testing.T) {
	db := testDatabase(t)
	path := filepath.Join(t.TempDir(), "push.json")
	os.WriteFile(path, []byte(oldFile), 0o600)
	s := testStore(t, db, 10)
	if _, err := s.all(t.Context()); !errors.Is(err, errNotReady) {
		t.Fatalf("used before the import: %v", err)
	}
	if err := s.prepare(path); err != nil {
		t.Fatal(err)
	}
	if got := endpoints(stored(t, s)); len(got) != 2 {
		t.Fatalf("imported %v", got)
	}
	var added string
	db.QueryRow("SELECT DATE_FORMAT(added, '%Y-%m-%d %H:%i:%s') FROM push_subscriptions WHERE auth = 'sa'").Scan(&added)
	if added != "2026-12-26 21:19:03" {
		t.Errorf("added = %q", added)
	}
	if first, err := s.markSent(t.Context(), "6b2e13c1bc85e900011e713e", []byte("claim-of-16bytes")); first || err != nil {
		t.Errorf("a post sent before the import would be sent again: %v %v", first, err)
	}

	s.remove(t.Context(), "https://fcm.googleapis.com/a")
	restarted := testStore(t, db, 10)
	if err := restarted.prepare(path); err != nil {
		t.Fatal(err)
	}
	if got := endpoints(stored(t, restarted)); len(got) != 1 {
		t.Errorf("a restart brought back someone who unsubscribed: %v", got)
	}
	if b, _ := os.ReadFile(path + ".imported"); string(b) != oldFile {
		t.Error("the old file was not kept")
	}
}

func TestImportedBrowsersStillGetPosts(t *testing.T) {
	db := testDatabase(t)
	s, fake := newTestService(t, 10)
	a := newBrowser(t, "https://fcm.googleapis.com/fcm/send/a")
	b := newBrowser(t, "https://fcm.googleapis.com/fcm/send/b")
	old, _ := json.Marshal(map[string]any{"subscriptions": []Subscription{a.subscription(), b.subscription()}, "sent": []string{"earlier"}})
	path := filepath.Join(t.TempDir(), "push.json")
	os.WriteFile(path, []byte(strings.ReplaceAll(string(old), "0001-01-01", "2026-12-27")), 0o600)
	s.store = testStore(t, db, 10)
	s.Prepare(path)

	s.Published(webhook(t, withoutNoPush))
	s.Published(webhook(t, withoutNoPush))
	for name, br := range map[string]browser{"/fcm/send/a": a, "/fcm/send/b": b} {
		got := fake.to(name)
		if len(got) != 1 {
			t.Fatalf("%s got %d messages, want 1", name, len(got))
		}
		if m := br.read(t, got[0]); m.Tag != "6b2e13c1bc85e900011e713d" {
			t.Errorf("%s got %+v", name, m)
		}
	}
}

func TestImportBadFile(t *testing.T) {
	db := testDatabase(t)
	path := filepath.Join(t.TempDir(), "push.json")
	s := testStore(t, db, 10)
	tooLong := strings.Replace(oldFile, `"kb"`, `"`+strings.Repeat("k", 88)+`"`, 1)
	for name, content := range map[string]string{"half a file": "{not json", "empty": "", "a row that doesn't fit": tooLong} {
		os.WriteFile(path, []byte(content), 0o600)
		if err := s.prepare(path); err == nil || s.ready.Load() {
			t.Errorf("%s: accepted", name)
		}
		if b, _ := os.ReadFile(path); string(b) != content {
			t.Errorf("%s: the file was touched", name)
		}
		var n int
		if db.QueryRow("SELECT COUNT(*) FROM push_subscriptions").Scan(&n); n != 0 {
			t.Errorf("%s: imported %d rows of a file that failed", name, n)
		}
	}
	os.WriteFile(path, []byte(`{"subscriptions":null,"sent":null}`), 0o600)
	if err := s.prepare(path); err != nil || len(stored(t, s)) != 0 {
		t.Errorf("a file without subscriptions: %v", err)
	}
}
