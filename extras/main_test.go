package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

var secret = []byte("s3cret")

func sign(body, ts string) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(body + ts))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil)) + ", t=" + ts
}

func TestValidSignature(t *testing.T) {
	body := `{"event":"site.changed"}`
	cases := map[string]bool{
		sign(body, "1700000000000"): true,
		strings.Replace(sign(body, "1700000000000"), "t=1700000000000", "t=1", 1): false,
		sign(body+" ", "1700000000000"):                                           false,
		"":                                                                        false,
		"sha256=, t=":                                                             false,
		"garbage":                                                                 false,
	}
	for header, want := range cases {
		if got := validSignature(secret, []byte(body), header); got != want {
			t.Errorf("validSignature(%q) = %v, want %v", header, got, want)
		}
	}
}

func TestGhostWebhook(t *testing.T) {
	var events []string
	handler := ghostWebhook(secret, func(event string) { events = append(events, event) })
	post := func(body, signature string) int {
		req := httptest.NewRequest(http.MethodPost, "/hooks/site-changed", strings.NewReader(body))
		if signature != "" {
			req.Header.Set("X-Ghost-Signature", signature)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}

	body := `{"event":"site.changed"}`
	if code := post(body, ""); code != http.StatusUnauthorized {
		t.Errorf("unsigned: got %d, want 401", code)
	}
	if code := post(body, sign(body, "1")); code != http.StatusAccepted {
		t.Errorf("signed: got %d, want 202", code)
	}
	if code := post("{}", sign("{}", "1")); code != http.StatusAccepted {
		t.Errorf("no event name: got %d, want 202", code)
	}
	big := strings.Repeat("x", maxBody+1)
	if code := post(big, sign(big, "1")); code != http.StatusBadRequest {
		t.Errorf("oversized: got %d, want 400", code)
	}
	if want := []string{"site.changed", "unknown event"}; strings.Join(events, ",") != strings.Join(want, ",") {
		t.Errorf("events = %q, want %q", events, want)
	}
}
