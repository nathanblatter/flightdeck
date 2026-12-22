package embed

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// EmbedTimed must tell a cold call (new connection) from a warm one (pooled
// connection), since that split is what the search log uses to attribute a
// slow first search; and the client must keep its connection between calls.
func TestEmbedTimedAttributesConnectionSetup(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,0]}]}`))
	}))
	defer srv.Close()
	t.Setenv("OPENAI_API_KEY", "test-key-not-real")
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	c := NewFromEnv()

	if c.IdleFor() < time.Hour {
		t.Fatalf("a client that never completed a call must report as long idle, got %s", c.IdleFor())
	}
	_, cold, err := c.EmbedTimed(context.Background(), []string{"a"})
	if err != nil {
		t.Fatalf("first embed: %v", err)
	}
	if cold.Reused {
		t.Fatalf("first call cannot be on a reused connection: %s", cold)
	}
	if cold.Total <= 0 {
		t.Fatalf("timing not recorded: %s", cold)
	}
	if c.IdleFor() > time.Minute {
		t.Fatalf("IdleFor after a successful call = %s, want about zero", c.IdleFor())
	}
	_, warm, err := c.EmbedTimed(context.Background(), []string{"b"})
	if err != nil {
		t.Fatalf("second embed: %v", err)
	}
	if !warm.Reused || warm.Connect != 0 || warm.DNS != 0 || warm.TLS != 0 {
		t.Fatalf("second call should reuse the pooled connection and dial nothing: %s", warm)
	}
	for _, part := range []string{"total=", "reused=true", "dns=", "connect=", "tls=", "first_byte="} {
		if !strings.Contains(warm.String(), part) {
			t.Fatalf("log form %q lacks %q", warm.String(), part)
		}
	}
}

// The embeddings transport is private and keeps idle connections far longer
// than net/http's 90 s default, with HTTP/2 health-check pings on.
func TestTransportKeepsConnectionsWarm(t *testing.T) {
	tr := newTransport()
	if tr.IdleConnTimeout < 10*time.Minute {
		t.Fatalf("IdleConnTimeout = %s, want at least 10m", tr.IdleConnTimeout)
	}
	if tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout <= 0 {
		t.Fatal("HTTP/2 keep-alive pings are not configured")
	}
	if http.DefaultTransport.(*http.Transport).IdleConnTimeout == tr.IdleConnTimeout {
		t.Fatal("the process-wide default transport must not be modified")
	}
}

func TestFailedCallDoesNotCountAsWarm(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"boom"}}`))
	}))
	defer srv.Close()
	t.Setenv("OPENAI_API_KEY", "test-key-not-real")
	t.Setenv("OPENAI_BASE_URL", srv.URL)
	c := NewFromEnv()
	if _, _, err := c.EmbedTimed(context.Background(), []string{"a"}); err == nil {
		t.Fatal("want an error from a 500")
	}
	if c.IdleFor() < time.Hour {
		t.Fatalf("a failed call must not mark the client warm, IdleFor = %s", c.IdleFor())
	}
}
