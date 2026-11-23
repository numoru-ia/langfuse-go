package langfuse

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type captured struct {
	mu   sync.Mutex
	reqs []*http.Request
	body [][]byte
}

func (c *captured) server(t *testing.T, code int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.reqs = append(c.reqs, r)
		c.body = append(c.body, b)
		c.mu.Unlock()
		w.WriteHeader(code)
		_, _ = w.Write([]byte(`{"error":"nope"}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// otlp mirrors just enough of ExportTraceServiceRequest to assert on.
type otlp struct {
	ResourceSpans []struct {
		Resource struct {
			Attributes []keyValue `json:"attributes"`
		} `json:"resource"`
		ScopeSpans []struct {
			Scope struct{ Name, Version string } `json:"scope"`
			Spans []span                         `json:"spans"`
		} `json:"scopeSpans"`
	} `json:"resourceSpans"`
}

func attrMap(kvs []keyValue) map[string]anyValue {
	m := make(map[string]anyValue, len(kvs))
	for _, a := range kvs {
		m[a.Key] = a.Value
	}
	return m
}

func sv(t *testing.T, m map[string]anyValue, k string) string {
	t.Helper()
	v, ok := m[k]
	if !ok || v.StringValue == nil {
		t.Fatalf("attribute %q missing or not a string: %+v", k, v)
	}
	return *v.StringValue
}

func newTestClient(url string, cfg Config) *Client {
	cfg.BaseURL = url
	if cfg.PublicKey == "" {
		cfg.PublicKey, cfg.SecretKey = "pk-lf-test", "sk-lf-test"
	}
	cfg.FlushInterval = time.Hour // tests flush explicitly
	return New(cfg)
}

func TestGenerationExportsOTLPJSON(t *testing.T) {
	var cap captured
	srv := cap.server(t, 200)
	c := newTestClient(srv.URL+"/", Config{ServiceName: "support-bot", Environment: "prod", Release: "v1.2.3", Version: "agent-7"})

	tr := c.Trace(&TraceInput{
		Name: "support-agent", SessionID: "s-42", UserID: "u-7",
		Tags: []string{"prod", "es-MX"}, Metadata: map[string]any{"tenant": "acme", "tier": 2},
	})
	start := time.Date(2026, 11, 23, 10, 0, 0, 0, time.UTC)
	tr.Generation(&GenerationInput{
		Name: "agent-turn", Model: "claude-sonnet-5-5",
		ModelParameters: map[string]any{"temperature": 0.2},
		Input:           []map[string]string{{"role": "user", "content": "¿saldo?"}},
		Output:          "Tu saldo es 1,240 MXN.",
		Usage:           &Usage{InputTokens: 128, OutputTokens: 42},
		CostUSD:         0.0012,
		StartTime:       start, EndTime: start.Add(1500 * time.Millisecond),
		CompletionStartTime: start.Add(300 * time.Millisecond),
		PromptName:          "support", PromptVersion: 3,
		Metadata: map[string]any{"retries": 1},
	})
	if err := c.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	if len(cap.reqs) != 1 {
		t.Fatalf("want 1 request, got %d", len(cap.reqs))
	}
	r := cap.reqs[0]
	if r.URL.Path != "/api/public/otel/v1/traces" {
		t.Errorf("path = %s", r.URL.Path)
	}
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("pk-lf-test:sk-lf-test"))
	if got := r.Header.Get("Authorization"); got != wantAuth {
		t.Errorf("auth = %q", got)
	}
	if r.Header.Get("x-langfuse-ingestion-version") != "4" || r.Header.Get("Content-Type") != "application/json" {
		t.Errorf("headers = %v", r.Header)
	}

	var p otlp
	if err := json.Unmarshal(cap.body[0], &p); err != nil {
		t.Fatal(err)
	}
	res := attrMap(p.ResourceSpans[0].Resource.Attributes)
	if sv(t, res, "service.name") != "support-bot" || sv(t, res, "deployment.environment.name") != "prod" {
		t.Errorf("resource attrs = %+v", res)
	}
	ss := p.ResourceSpans[0].ScopeSpans[0]
	if ss.Scope.Name != scopeName || ss.Scope.Version != Version {
		t.Errorf("scope = %+v", ss.Scope)
	}
	s := ss.Spans[0]
	if s.TraceID != tr.ID() || len(s.TraceID) != 32 || len(s.SpanID) != 16 {
		t.Errorf("ids trace=%q span=%q", s.TraceID, s.SpanID)
	}
	if s.Name != "agent-turn" || s.StartTimeUnixNano != "1795428000000000000" || s.EndTimeUnixNano != "1795428001500000000" {
		t.Errorf("span = %+v", s)
	}
	a := attrMap(s.Attributes)
	for k, want := range map[string]string{
		"langfuse.trace.name":                        "support-agent",
		"langfuse.user.id":                           "u-7",
		"langfuse.session.id":                        "s-42",
		"langfuse.trace.metadata.tenant":             "acme",
		"langfuse.release":                           "v1.2.3",
		"langfuse.version":                           "agent-7",
		"langfuse.environment":                       "prod",
		"langfuse.observation.type":                  "generation",
		"langfuse.observation.model.name":            "claude-sonnet-5-5",
		"gen_ai.request.model":                       "claude-sonnet-5-5",
		"langfuse.observation.model.parameters":      `{"temperature":0.2}`,
		"langfuse.observation.input":                 `[{"content":"¿saldo?","role":"user"}]`,
		"langfuse.observation.output":                "Tu saldo es 1,240 MXN.",
		"langfuse.observation.usage_details":         `{"input":128,"output":42,"total":170}`,
		"langfuse.observation.cost_details":          `{"total":0.0012}`,
		"langfuse.observation.completion_start_time": "2026-11-23T10:00:00.3Z",
		"langfuse.observation.prompt.name":           "support",
	} {
		if got := sv(t, a, k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if v := a["langfuse.trace.metadata.tier"]; v.IntValue == nil || *v.IntValue != "2" {
		t.Errorf("tier = %+v", v)
	}
	if v := a["langfuse.observation.metadata.retries"]; v.IntValue == nil || *v.IntValue != "1" {
		t.Errorf("retries = %+v", v)
	}
	if v := a["langfuse.observation.prompt.version"]; v.IntValue == nil || *v.IntValue != "3" {
		t.Errorf("prompt.version = %+v", v)
	}
	if v := a["gen_ai.usage.input_tokens"]; v.IntValue == nil || *v.IntValue != "128" {
		t.Errorf("gen_ai input tokens = %+v", v)
	}
	tags := a["langfuse.trace.tags"].ArrayValue
	if tags == nil || len(tags.Values) != 2 || *tags.Values[1].StringValue != "es-MX" {
		t.Errorf("tags = %+v", tags)
	}
	if s.Status != nil {
		t.Errorf("unexpected status %+v", s.Status)
	}
}

func TestSpanAndErrorLevel(t *testing.T) {
	var cap captured
	srv := cap.server(t, 200)
	c := newTestClient(srv.URL, Config{})
	tr := c.Trace(&TraceInput{Name: "rag"})
	tr.Span(&SpanInput{Name: "search", Type: "retriever", Input: map[string]any{"q": "x"}, Output: []string{"doc1"}})
	tr.Span(&SpanInput{Name: "tool", Level: LevelError, StatusMessage: "timeout"})
	tr.Span(nil)
	tr.Generation(nil)
	if err := c.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	var p otlp
	if err := json.Unmarshal(cap.body[0], &p); err != nil {
		t.Fatal(err)
	}
	spans := p.ResourceSpans[0].ScopeSpans[0].Spans
	if len(spans) != 2 {
		t.Fatalf("want 2 spans, got %d", len(spans))
	}
	a0, a1 := attrMap(spans[0].Attributes), attrMap(spans[1].Attributes)
	if sv(t, a0, "langfuse.observation.type") != "retriever" || sv(t, a0, "langfuse.observation.input") != `{"q":"x"}` {
		t.Errorf("span0 = %+v", a0)
	}
	if sv(t, a1, "langfuse.observation.type") != "span" || sv(t, a1, "langfuse.observation.level") != "ERROR" ||
		sv(t, a1, "langfuse.observation.status_message") != "timeout" {
		t.Errorf("span1 = %+v", a1)
	}
	if spans[1].Status == nil || spans[1].Status.Code != 2 {
		t.Errorf("status = %+v", spans[1].Status)
	}
	if spans[0].TraceID != spans[1].TraceID || spans[0].SpanID == spans[1].SpanID {
		t.Error("spans must share trace id and have distinct span ids")
	}
	if spans[0].StartTimeUnixNano != spans[0].EndTimeUnixNano {
		t.Error("zero times should default to an instant span")
	}
	_ = c.Close(context.Background())
}

func TestStatusErrorAndEmptyFlush(t *testing.T) {
	var cap captured
	srv := cap.server(t, 401)
	c := newTestClient(srv.URL, Config{})
	if err := c.Flush(context.Background()); err != nil || len(cap.reqs) != 0 {
		t.Fatalf("empty flush should be a no-op: %v", err)
	}
	c.Trace(nil).Span(&SpanInput{})
	err := c.Flush(context.Background())
	var se *StatusError
	if !errors.As(err, &se) || se.StatusCode != 401 || !strings.Contains(se.Error(), "nope") {
		t.Fatalf("err = %v", err)
	}
	_ = c.Close(context.Background())
	_ = c.Close(context.Background()) // idempotent, must not panic
}

func TestNoBaseURL(t *testing.T) {
	c := New(Config{FlushInterval: time.Hour})
	c.Trace(nil).Span(&SpanInput{})
	if err := c.Close(context.Background()); !errors.Is(err, ErrNoBaseURL) {
		t.Fatalf("err = %v", err)
	}
}

func TestBufferCapDropsOldest(t *testing.T) {
	var errs []error
	c := newTestClient("http://unused", Config{MaxBufferedSpans: 2, OnError: func(e error) { errs = append(errs, e) }})
	tr := c.Trace(nil)
	for _, n := range []string{"a", "b", "c"} {
		tr.Span(&SpanInput{Name: n})
	}
	c.mu.Lock()
	got := []string{c.buffer[0].Name, c.buffer[1].Name}
	c.buffer = nil
	c.mu.Unlock()
	if got[0] != "b" || got[1] != "c" || len(errs) != 1 {
		t.Fatalf("buffer = %v errs = %v", got, errs)
	}
	_ = c.Close(context.Background())
}

func TestBackgroundFlushReportsErrors(t *testing.T) {
	var cap captured
	srv := cap.server(t, 500)
	errc := make(chan error, 4)
	c := New(Config{BaseURL: srv.URL, FlushInterval: 10 * time.Millisecond, OnError: func(e error) { errc <- e }})
	c.Trace(nil).Span(&SpanInput{Name: "x"})
	select {
	case err := <-errc:
		var se *StatusError
		if !errors.As(err, &se) || se.StatusCode != 500 {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("background flush did not run")
	}
	_ = c.Close(context.Background())
}

func TestConcurrentUse(t *testing.T) {
	var cap captured
	srv := cap.server(t, 200)
	c := newTestClient(srv.URL, Config{})
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tr := c.Trace(&TraceInput{Name: "t"})
			for j := 0; j < 10; j++ {
				tr.Generation(&GenerationInput{Model: "m", Usage: &Usage{InputTokens: 1, TotalTokens: 5}})
				_ = c.Flush(context.Background())
			}
		}()
	}
	wg.Wait()
	if err := c.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, b := range cap.body {
		var p otlp
		if err := json.Unmarshal(b, &p); err != nil {
			t.Fatal(err)
		}
		n += len(p.ResourceSpans[0].ScopeSpans[0].Spans)
	}
	if n != 200 {
		t.Fatalf("exported %d spans, want 200", n)
	}
}

func TestToValueAndTimes(t *testing.T) {
	if v := toValue(true); v.BoolValue == nil || !*v.BoolValue {
		t.Error("bool")
	}
	if v := toValue(1.5); v.DoubleValue == nil || *v.DoubleValue != 1.5 {
		t.Error("float")
	}
	if v := toValue(int64(9)); v.IntValue == nil || *v.IntValue != "9" {
		t.Error("int64")
	}
	if v := toValue([]int{1}); *v.StringValue != "[1]" {
		t.Error("slice")
	}
	if v := toValue(func() {}); v.StringValue == nil {
		t.Error("unmarshalable falls back to fmt")
	}
	if a := appendJSON(nil, "k", map[string]any{}); len(a) != 0 {
		t.Error("empty map skipped")
	}
	if a := appendJSON(nil, "k", func() {}); len(a) != 1 {
		t.Error("unmarshalable falls back to fmt")
	}
	end := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	s, e := times(time.Time{}, end)
	if !s.Equal(end) || !e.Equal(end) {
		t.Errorf("times(zero, past end) = %v %v", s, e)
	}
}
