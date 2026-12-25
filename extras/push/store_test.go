package push

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func endpoints(subs []Subscription) []string {
	var out []string
	for _, s := range subs {
		out = append(out, s.Endpoint)
	}
	return out
}

func TestStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "push.json")
	s, err := openStore(path, 2)
	if err != nil {
		t.Fatal(err)
	}
	a := Subscription{Endpoint: "https://fcm.googleapis.com/a", P256dh: "k1", Auth: "s1"}
	b := Subscription{Endpoint: "https://fcm.googleapis.com/b", P256dh: "k2", Auth: "s2"}
	c := Subscription{Endpoint: "https://fcm.googleapis.com/c", P256dh: "k3", Auth: "s3"}

	if added, err := s.add(a, ""); !added || err != nil {
		t.Fatalf("add a: %v %v", added, err)
	}
	if added, err := s.add(a, ""); added || err != nil {
		t.Fatalf("add a again: %v %v", added, err)
	}
	if added, err := s.add(b, ""); !added || err != nil {
		t.Fatalf("add b: %v %v", added, err)
	}
	if _, err := s.add(c, ""); !errors.Is(err, errFull) {
		t.Fatalf("add c past the limit: %v", err)
	}
	if added, err := s.add(c, a.Endpoint); !added || err != nil {
		t.Fatalf("add c replacing a: %v %v", added, err)
	}
	b.P256dh = "k2-new"
	if added, err := s.add(b, ""); added || err != nil {
		t.Fatalf("update b: %v %v", added, err)
	}
	if err := s.remove("https://fcm.googleapis.com/unknown"); err != nil {
		t.Fatal(err)
	}

	reopened, err := openStore(path, 2)
	if err != nil {
		t.Fatal(err)
	}
	got := reopened.all()
	if fmt.Sprint(endpoints(got)) != fmt.Sprint([]string{b.Endpoint, c.Endpoint}) || got[0].P256dh != "k2-new" {
		t.Fatalf("after reopening: %+v", got)
	}
	if err := reopened.remove(b.Endpoint, c.Endpoint); err != nil || len(reopened.all()) != 0 {
		t.Fatalf("remove: %v, left %v", err, reopened.all())
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("temporary file left behind: %v", err)
	}
}

func TestMarkSent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "push.json")
	s, _ := openStore(path, 10)
	if first, err := s.markSent("p1"); !first || err != nil {
		t.Fatalf("first: %v %v", first, err)
	}
	if first, err := s.markSent("p1"); first || err != nil {
		t.Fatalf("second: %v %v", first, err)
	}
	for i := range keepSent - 1 {
		s.data.Sent = append(s.data.Sent, fmt.Sprint("x", i))
	}
	s.markSent("x499")
	reopened, _ := openStore(path, 10)
	if len(reopened.data.Sent) != keepSent {
		t.Errorf("kept %d sent IDs, want %d", len(reopened.data.Sent), keepSent)
	}
	if first, _ := reopened.markSent("x499"); first {
		t.Error("a recent post was sent again")
	}
	if first, _ := reopened.markSent("p1"); !first {
		t.Error("the oldest ID was not forgotten")
	}
}

func TestCorruptStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "push.json")
	os.WriteFile(path, []byte("{not json"), 0o600)
	if _, err := openStore(path, 10); err == nil {
		t.Fatal("a corrupt file was accepted, and would have been overwritten")
	}
}
