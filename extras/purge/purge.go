// Package purge clears a hostname from Cloudflare's cache.
package purge

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"time"
)

type Purger struct {
	url, token, host string
	body             []byte
	client           *http.Client
	pending          chan struct{}
	settle           time.Duration
	minGap           time.Duration
	retryDelays      []time.Duration
}

func New(zoneID, token, host string) *Purger {
	body, _ := json.Marshal(map[string][]string{"hosts": {host}})
	return &Purger{
		url:     "https://api.cloudflare.com/client/v4/zones/" + zoneID + "/purge_cache",
		token:   token,
		host:    host,
		body:    body,
		client:  &http.Client{Timeout: 20 * time.Second},
		pending: make(chan struct{}, 1),
		// One edit can fire several events; waiting a moment turns them into one purge.
		settle: 3 * time.Second,
		// Free plans allow 5 hostname purges a minute, shared by every zone in the account.
		minGap: 15 * time.Second,
		// Pages are cached for 5 minutes, so a purge that is still failing after that is no longer needed.
		retryDelays: []time.Duration{10 * time.Second, 30 * time.Second, time.Minute},
	}
}

// Queue asks for a purge without waiting for it. Requests made before it starts share it.
func (p *Purger) Queue() {
	select {
	case p.pending <- struct{}{}:
	default:
	}
}

// Run purges whenever Queue asks, and never returns.
func (p *Purger) Run() {
	var last time.Time
	for range p.pending {
		time.Sleep(max(p.settle, time.Until(last.Add(p.minGap))))
		// Drained before purging, so a change made during the purge gets one of its own.
		select {
		case <-p.pending:
		default:
		}
		p.purge()
		last = time.Now()
	}
}

func (p *Purger) purge() {
	for attempt := 0; ; attempt++ {
		retry, err := p.try()
		if err == nil {
			log.Printf("purged %s", p.host)
			return
		}
		log.Printf("purge failed: %v", err)
		if !retry {
			return
		}
		if attempt == len(p.retryDelays) {
			log.Print("giving up; the cache expires by itself within 5 minutes")
			return
		}
		time.Sleep(p.retryDelays[attempt])
	}
}

// try purges once, and says whether a failure is worth retrying.
func (p *Purger) try() (retry bool, err error) {
	req, err := http.NewRequest(http.MethodPost, p.url, bytes.NewReader(p.body))
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return true, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return true, fmt.Errorf("HTTP %d %s", resp.StatusCode, raw)
	}
	var result struct {
		Success bool `json:"success"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &result) != nil || !result.Success {
		return false, fmt.Errorf("HTTP %d %s", resp.StatusCode, raw)
	}
	return false, nil
}
