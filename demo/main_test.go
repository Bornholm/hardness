package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSameSite(t *testing.T) {
	handler := sameSite([]string{" Tunnel.example "})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	cases := []struct {
		name    string
		host    string
		headers map[string]string
		status  int
	}{
		{"the page of the demo", "127.0.0.1:8787", map[string]string{"Origin": "http://127.0.0.1:8787"}, 200},
		{"localhost", "localhost:8787", map[string]string{"Origin": "http://localhost:8787"}, 200},
		{"an allowed host", "tunnel.example", map[string]string{"Origin": "https://tunnel.example"}, 200},
		{"a command line client", "127.0.0.1:8787", nil, 200},
		{"another site", "127.0.0.1:8787", map[string]string{"Origin": "https://evil.example"}, 403},
		{"another port of this machine", "127.0.0.1:8787", map[string]string{"Origin": "http://127.0.0.1:3000"}, 403},
		{"a form of another site", "127.0.0.1:8787", map[string]string{"Sec-Fetch-Site": "cross-site"}, 403},
		{"a domain pointed at this machine", "evil.example:8787", map[string]string{"Origin": "http://evil.example:8787"}, 403},
		{"an address that is not this machine", "192.168.1.10:8787", nil, 403},
	}
	for _, c := range cases {
		req := httptest.NewRequest("POST", "/api/chat", nil)
		req.Host = c.host
		for name, value := range c.headers {
			req.Header.Set(name, value)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != c.status {
			t.Errorf("%s: status %d, want %d", c.name, rec.Code, c.status)
		}
	}
}
