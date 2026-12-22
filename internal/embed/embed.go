// Package embed is a thin client for OpenAI's embeddings API, used to power
// flightdeck's semantic search. It is intentionally optional: with no API key
// configured the client reports Enabled()==false and the rest of the system
// degrades to lexical (FTS + trigram) search.
package embed

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Dims is the embedding dimensionality stored in the items.embedding column.
// It must match the vector(N) size in the migration. text-embedding-3-small is
// natively 1536-dimensional.
const Dims = 1536

const defaultModel = "text-embedding-3-small"

// Client embeds text via OpenAI. The zero/disabled client is safe to call:
// Embed returns an error only when Enabled. The API key is mutable at runtime
// (guarded by mu) so a setup wizard can enable semantic search without a
// restart; the env var, when set, always wins over later SetAPIKey calls.
type Client struct {
	mu     sync.RWMutex
	apiKey string
	envKey bool // key came from OPENAI_API_KEY; SetAPIKey must not override
	model  string
	base   string
	hc     *http.Client
	// lastDone is the unix-nano time the last successful call finished (0 =
	// never). IdleFor derives "is the connection likely cold" from it.
	lastDone atomic.Int64
}

// idleConnTimeout is how long the client keeps an unused connection to the
// embeddings API. net/http's default is 90 s, which meant any search arriving
// more than a minute and a half after the previous embed paid DNS + TCP + TLS
// again before the request was even sent (flightdeck-118).
const idleConnTimeout = 15 * time.Minute

// newTransport is a private transport for the embeddings API, so its
// keep-alive policy is not the process-wide default: connections are kept for
// idleConnTimeout, and an idle HTTP/2 connection is health-checked with a ping
// every 30 s so a connection the far side dropped is replaced in the
// background instead of being discovered by the next search.
func newTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.IdleConnTimeout = idleConnTimeout
	t.HTTP2 = &http.HTTP2Config{
		SendPingTimeout: 30 * time.Second,
		PingTimeout:     10 * time.Second,
	}
	return t
}

// Timing attributes the wall time of one Embed call to its phases, so a slow
// call can be blamed on connection setup (DNS, TCP, TLS) or on the API itself
// (FirstByte: request written to first response byte). Phases that did not
// happen (a reused connection dials nothing) are zero.
type Timing struct {
	Total     time.Duration
	Reused    bool // served on a pooled connection: no DNS/connect/TLS
	DNS       time.Duration
	Connect   time.Duration
	TLS       time.Duration
	FirstByte time.Duration
}

func (t Timing) String() string {
	ms := func(d time.Duration) int64 { return d.Milliseconds() }
	return fmt.Sprintf("total=%dms reused=%t dns=%dms connect=%dms tls=%dms first_byte=%dms",
		ms(t.Total), t.Reused, ms(t.DNS), ms(t.Connect), ms(t.TLS), ms(t.FirstByte))
}

// IdleFor reports how long ago the last successful call finished. A client
// that has never completed a call reports a very long idle time, so callers
// treat a fresh process as cold.
func (c *Client) IdleFor() time.Duration {
	if c == nil {
		return 0
	}
	last := c.lastDone.Load()
	if last == 0 {
		return 1<<63 - 1
	}
	return time.Since(time.Unix(0, last))
}

// NewFromEnv builds a Client from OPENAI_API_KEY and FLIGHTDECK_EMBED_MODEL
// (default text-embedding-3-small). When the key is empty the client is
// disabled.
func NewFromEnv() *Client {
	model := os.Getenv("FLIGHTDECK_EMBED_MODEL")
	if model == "" {
		model = defaultModel
	}
	base := os.Getenv("OPENAI_BASE_URL")
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	key := os.Getenv("OPENAI_API_KEY")
	return &Client{
		apiKey: key,
		envKey: key != "",
		model:  model,
		base:   base,
		hc:     &http.Client{Timeout: 30 * time.Second, Transport: newTransport()},
	}
}

// SetAPIKey updates the key at runtime (e.g. from the settings table). It is a
// no-op when the key was configured via OPENAI_API_KEY — env always wins, so
// env-driven deployments behave exactly as before.
func (c *Client) SetAPIKey(k string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.envKey {
		return
	}
	c.apiKey = k
}

// Enabled reports whether an API key is configured.
func (c *Client) Enabled() bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.apiKey != ""
}

// key returns the current API key under the read lock.
func (c *Client) key() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.apiKey
}

// Model returns the configured embedding model name (stored alongside vectors so
// a later model change can be detected and re-embedded).
func (c *Client) Model() string { return c.model }

// APIError is a non-2xx response from the embeddings API, typed so callers can
// distinguish rejected input (4xx — retrying is pointless) from transient
// failures (5xx, rate limits, network) that should be retried.
type APIError struct {
	StatusCode int
	Message    string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("embed: openai status %d: %s", e.StatusCode, e.Message)
}

// IsPoison reports whether err means the input itself was rejected (a 4xx other
// than 429), i.e. retrying the same content will never succeed.
func IsPoison(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) &&
		apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 &&
		apiErr.StatusCode != http.StatusTooManyRequests
}

type embedRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type embedResponse struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

// Embed returns one embedding per input string, index-aligned with inputs.
func (c *Client) Embed(ctx context.Context, inputs []string) ([][]float32, error) {
	vecs, _, err := c.EmbedTimed(ctx, inputs)
	return vecs, err
}

// EmbedTimed is Embed plus a per-phase Timing of the HTTP exchange. The timing
// is filled as far as the call got, so it is meaningful on error too.
func (c *Client) EmbedTimed(ctx context.Context, inputs []string) ([][]float32, Timing, error) {
	var tm Timing
	start := time.Now()
	// The trace callbacks can run on the transport's goroutines (a dial may
	// outlive a cancelled request), so they write under a lock and snapshot
	// reads a consistent copy.
	var mu sync.Mutex
	var dnsStart, connStart, tlsStart, wrote time.Time
	trace := &httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) { mu.Lock(); dnsStart = time.Now(); mu.Unlock() },
		DNSDone: func(httptrace.DNSDoneInfo) {
			mu.Lock()
			tm.DNS = time.Since(dnsStart)
			mu.Unlock()
		},
		ConnectStart: func(string, string) { mu.Lock(); connStart = time.Now(); mu.Unlock() },
		ConnectDone: func(string, string, error) {
			mu.Lock()
			tm.Connect = time.Since(connStart)
			mu.Unlock()
		},
		TLSHandshakeStart: func() { mu.Lock(); tlsStart = time.Now(); mu.Unlock() },
		TLSHandshakeDone: func(tls.ConnectionState, error) {
			mu.Lock()
			tm.TLS = time.Since(tlsStart)
			mu.Unlock()
		},
		GotConn:      func(i httptrace.GotConnInfo) { mu.Lock(); tm.Reused = i.Reused; mu.Unlock() },
		WroteRequest: func(httptrace.WroteRequestInfo) { mu.Lock(); wrote = time.Now(); mu.Unlock() },
		GotFirstResponseByte: func() {
			mu.Lock()
			if !wrote.IsZero() {
				tm.FirstByte = time.Since(wrote)
			}
			mu.Unlock()
		},
	}
	snapshot := func() Timing {
		mu.Lock()
		defer mu.Unlock()
		out := tm
		out.Total = time.Since(start)
		return out
	}
	vecs, err := c.embed(httptrace.WithClientTrace(ctx, trace), inputs)
	if err == nil {
		c.lastDone.Store(time.Now().UnixNano())
	}
	return vecs, snapshot(), err
}

func (c *Client) embed(ctx context.Context, inputs []string) ([][]float32, error) {
	if !c.Enabled() {
		return nil, fmt.Errorf("embed: no OPENAI_API_KEY configured")
	}
	if len(inputs) == 0 {
		return nil, nil
	}
	body, err := json.Marshal(embedRequest{Model: c.model, Input: inputs})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/embeddings", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.key())

	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var out embedResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("embed: decode response (status %d): %w", resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK {
		msg := "unknown error"
		if out.Error != nil {
			msg = out.Error.Message
		}
		return nil, &APIError{StatusCode: resp.StatusCode, Message: msg}
	}
	if len(out.Data) != len(inputs) {
		return nil, fmt.Errorf("embed: expected %d embeddings, got %d", len(inputs), len(out.Data))
	}
	// data is index-aligned per the API contract, but sort defensively.
	vecs := make([][]float32, len(inputs))
	for _, d := range out.Data {
		if d.Index < 0 || d.Index >= len(vecs) {
			return nil, fmt.Errorf("embed: out-of-range index %d", d.Index)
		}
		vecs[d.Index] = d.Embedding
	}
	return vecs, nil
}
