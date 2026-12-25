package push

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"sync"
	"time"
)

type Subscription struct {
	Endpoint string    `json:"endpoint"`
	P256dh   string    `json:"p256dh"`
	Auth     string    `json:"auth"`
	Added    time.Time `json:"added"`
}

type storeData struct {
	Subscriptions []Subscription `json:"subscriptions"`
	Sent          []string       `json:"sent"`
}

const keepSent = 500

var errFull = errors.New("the subscription limit is reached")

// Every change rewrites the whole file and renames it into place, so a crash never leaves half a file.
type store struct {
	path string
	max  int
	mu   sync.Mutex
	data storeData
}

func openStore(path string, max int) (*store, error) {
	s := &store{path: path, max: max}
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &s.data); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

func (s *store) add(sub Subscription, replaces string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	subs := slices.Clone(s.data.Subscriptions)
	if replaces != "" && replaces != sub.Endpoint {
		subs = slices.DeleteFunc(subs, func(x Subscription) bool { return x.Endpoint == replaces })
	}
	i := slices.IndexFunc(subs, func(x Subscription) bool { return x.Endpoint == sub.Endpoint })
	if i >= 0 {
		if subs[i].P256dh == sub.P256dh && subs[i].Auth == sub.Auth && len(subs) == len(s.data.Subscriptions) {
			return false, nil
		}
		sub.Added = subs[i].Added
		subs[i] = sub
	} else {
		if len(subs) >= s.max {
			return false, errFull
		}
		subs = append(subs, sub)
	}
	return i < 0, s.save(storeData{Subscriptions: subs, Sent: s.data.Sent})
}

func (s *store) remove(endpoints ...string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	subs := slices.DeleteFunc(slices.Clone(s.data.Subscriptions), func(x Subscription) bool {
		return slices.Contains(endpoints, x.Endpoint)
	})
	if len(subs) == len(s.data.Subscriptions) {
		return nil
	}
	return s.save(storeData{Subscriptions: subs, Sent: s.data.Sent})
}

func (s *store) markSent(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if slices.Contains(s.data.Sent, id) {
		return false, nil
	}
	sent := append(slices.Clone(s.data.Sent), id)
	if len(sent) > keepSent {
		sent = sent[len(sent)-keepSent:]
	}
	return true, s.save(storeData{Subscriptions: s.data.Subscriptions, Sent: sent})
}

func (s *store) all() []Subscription {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.data.Subscriptions)
}

func (s *store) save(data storeData) error {
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, s.path)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	s.data = data
	return nil
}
