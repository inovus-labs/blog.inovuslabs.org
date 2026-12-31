package push

import (
	"fmt"
	"net/url"
	"path/filepath"
	"testing"
	"time"
)

func fill(b testing.TB, s store, n int) {
	for i := range n {
		sub := newBrowser(b, fmt.Sprintf("https://fcm.googleapis.com/fcm/send/%0152d", i)).subscription()
		sub.Added = time.Now()
		if _, err := s.add(b.Context(), sub, ""); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSendCrypto(b *testing.B) {
	private, _, _ := NewKey()
	v, _ := newVAPID(private, "https://blog.example.org")
	br := newBrowser(b, "https://fcm.googleapis.com/fcm/send/x")
	ua, _ := decode(br.subscription().P256dh)
	payload := make([]byte, 600)
	u, _ := url.Parse(br.endpoint)
	for b.Loop() {
		if _, err := encrypt(payload, ua, br.auth); err != nil {
			b.Fatal(err)
		}
		if _, err := v.authorization(u, time.Now()); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkMySQLAt5000(b *testing.B) {
	s := testStore(b, testDatabase(b), maxSubscriptions)
	if err := s.prepare(filepath.Join(b.TempDir(), "push.json")); err != nil {
		b.Fatal(err)
	}
	fill(b, s, maxSubscriptions-1)
	extra := newBrowser(b, "https://fcm.googleapis.com/fcm/send/extra").subscription()
	extra.Added = time.Now()
	b.Run("add and remove", func(b *testing.B) {
		for b.Loop() {
			if _, err := s.add(b.Context(), extra, ""); err != nil {
				b.Fatal(err)
			}
			s.remove(b.Context(), extra.Endpoint)
		}
	})
	b.Run("read all", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			stored(b, s)
		}
	})
}

func BenchmarkBroadcast5000(b *testing.B) {
	s, fake := newTestService(b, maxSubscriptions)
	fill(b, s.store, maxSubscriptions)
	for b.Loop() {
		s.broadcast("p1", message{Title: "A title", Body: "An excerpt", URL: site, Tag: "p1"}, stored(b, s.store))
	}
	b.ReportMetric(float64(fake.count())/float64(b.N), "messages/op")
}
