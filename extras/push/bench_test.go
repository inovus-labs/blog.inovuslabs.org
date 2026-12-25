package push

import (
	"fmt"
	"net/url"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func fill(b testing.TB, s *store, n int) {
	for i := range n {
		br := newBrowser(b, fmt.Sprintf("https://fcm.googleapis.com/fcm/send/%0152d", i))
		s.data.Subscriptions = append(s.data.Subscriptions, br.subscription())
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

func BenchmarkStoreSaveAt5000(b *testing.B) {
	s, _ := openStore(filepath.Join(b.TempDir(), "push.json"), maxSubscriptions)
	fill(b, s, maxSubscriptions-1)
	extra := newBrowser(b, "https://fcm.googleapis.com/fcm/send/extra").subscription()
	for b.Loop() {
		s.add(extra, "")
		s.remove(extra.Endpoint)
	}
	b.ReportMetric(float64(b.Elapsed().Microseconds())/float64(b.N)/2, "µs/save")
}

func BenchmarkStoreMemoryAt5000(b *testing.B) {
	for b.Loop() {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		s, _ := openStore(filepath.Join(b.TempDir(), "push.json"), maxSubscriptions)
		fill(b, s, maxSubscriptions)
		runtime.GC()
		runtime.ReadMemStats(&after)
		b.ReportMetric(float64(after.HeapAlloc-before.HeapAlloc)/(1<<20), "MiB")
		runtime.KeepAlive(s)
	}
}

func BenchmarkBroadcast5000(b *testing.B) {
	s, fake := newTestService(b, maxSubscriptions)
	fill(b, s.store, maxSubscriptions)
	for b.Loop() {
		s.broadcast("p1", message{Title: "A title", Body: "An excerpt", URL: site, Tag: "p1"})
	}
	b.ReportMetric(float64(fake.count())/float64(b.N), "messages/op")
}
