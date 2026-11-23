// Package langfuse is a minimal, dependency-free Go client for Langfuse.
//
// It exports traces over OpenTelemetry (OTLP/HTTP with JSON encoding) to
// Langfuse's /api/public/otel/v1/traces endpoint. That is the ingestion path
// supported by Langfuse Cloud v4 and by self-hosted Langfuse >= 3.22. The
// legacy /api/public/ingestion trace events used by v0.1 of this package
// stopped working on Langfuse Cloud on 2026-11-16.
//
// Every span carries the trace-level attributes (name, user, session, tags,
// metadata, release, version, environment), as Langfuse recommends, so they
// can be filtered on any observation.
package langfuse

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Version of this client, reported as the OTel instrumentation scope version.
const Version = "0.2.0"

const scopeName = "github.com/numoru-ia/langfuse-go"

// Config for a Langfuse client.
type Config struct {
	// BaseURL of Langfuse, e.g. https://cloud.langfuse.com,
	// https://us.cloud.langfuse.com or your self-hosted URL.
	BaseURL   string
	PublicKey string
	SecretKey string

	// FlushInterval controls async flushing; defaults to 3s.
	FlushInterval time.Duration
	// MaxBufferedSpans caps the in-memory buffer; when full, the oldest
	// spans are dropped and reported through OnError. Defaults to 10000.
	MaxBufferedSpans int
	HTTPClient       *http.Client

	// ServiceName is sent as the OTel resource attribute service.name.
	ServiceName string
	// Environment, Release and Version are applied to every trace.
	Environment string
	Release     string
	Version     string

	// OnError receives errors from background flushes and dropped spans.
	// Synchronous Flush/Close return their errors instead.
	OnError func(error)
}

// Client buffers spans and exports them to Langfuse. It is safe for
// concurrent use; create one per process and Close it on shutdown.
type Client struct {
	cfg       Config
	endpoint  string
	auth      string
	mu        sync.Mutex
	buffer    []span
	stop      chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

// TraceInput configures a new trace.
type TraceInput struct {
	Name      string
	SessionID string
	UserID    string
	Metadata  map[string]any
	Tags      []string
}

// Level of an observation.
type Level string

const (
	LevelDebug   Level = "DEBUG"
	LevelDefault Level = "DEFAULT"
	LevelWarning Level = "WARNING"
	LevelError   Level = "ERROR"
)

// GenerationInput describes an LLM call within a trace.
type GenerationInput struct {
	Name            string
	Model           string
	ModelParameters map[string]any
	Input           any
	Output          any
	Usage           *Usage
	// CostUSD, when > 0, is sent as the total cost of the call.
	CostUSD  float64
	Metadata map[string]any
	Level    Level
	// StatusMessage explains a WARNING/ERROR level.
	StatusMessage string
	// StartTime and EndTime default to now when zero (EndTime defaults to
	// StartTime if only that is set). CompletionStartTime marks the first
	// streamed token.
	StartTime           time.Time
	EndTime             time.Time
	CompletionStartTime time.Time
	PromptName          string
	PromptVersion       int
}

// SpanInput describes a non-LLM step (tool call, retrieval, guardrail…).
type SpanInput struct {
	Name string
	// Type is a Langfuse observation type: "span" (default), "tool",
	// "retriever", "agent", "chain", "guardrail", "evaluator", "embedding"
	// or "event".
	Type          string
	Input         any
	Output        any
	Metadata      map[string]any
	Level         Level
	StatusMessage string
	StartTime     time.Time
	EndTime       time.Time
}

// Usage holds token counts for a generation.
type Usage struct {
	InputTokens  int `json:"inputTokens"`
	OutputTokens int `json:"outputTokens"`
	TotalTokens  int `json:"totalTokens"`
}

// Trace is a handle for adding observations to one trace.
type Trace struct {
	client *Client
	id     string
	in     TraceInput
}

// New creates a client and starts its background flush loop.
func New(cfg Config) *Client {
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: 10 * time.Second}
	}
	if cfg.FlushInterval <= 0 {
		cfg.FlushInterval = 3 * time.Second
	}
	if cfg.MaxBufferedSpans <= 0 {
		cfg.MaxBufferedSpans = 10000
	}
	c := &Client{
		cfg:      cfg,
		endpoint: strings.TrimRight(cfg.BaseURL, "/") + "/api/public/otel/v1/traces",
		auth:     "Basic " + base64.StdEncoding.EncodeToString([]byte(cfg.PublicKey+":"+cfg.SecretKey)),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	go c.flushLoop()
	return c
}

// Trace starts a new trace. Nothing is sent until an observation is added.
func (c *Client) Trace(in *TraceInput) *Trace {
	t := &Trace{client: c, id: randHex(16)}
	if in != nil {
		t.in = *in
	}
	return t
}

// ID returns the OTel trace id (32 hex chars), which is also the Langfuse
// trace id. Use it to link scores or to look the trace up.
func (t *Trace) ID() string { return t.id }

// Generation records an LLM call within this trace.
func (t *Trace) Generation(in *GenerationInput) {
	if in == nil {
		return
	}
	start, end := times(in.StartTime, in.EndTime)
	attrs := t.traceAttrs()
	attrs = append(attrs, kv("langfuse.observation.type", "generation"))
	if in.Model != "" {
		attrs = append(attrs,
			kv("langfuse.observation.model.name", in.Model),
			kv("gen_ai.request.model", in.Model))
	}
	attrs = appendJSON(attrs, "langfuse.observation.model.parameters", in.ModelParameters)
	attrs = appendJSON(attrs, "langfuse.observation.input", in.Input)
	attrs = appendJSON(attrs, "langfuse.observation.output", in.Output)
	if u := in.Usage; u != nil {
		total := u.TotalTokens
		if total == 0 {
			total = u.InputTokens + u.OutputTokens
		}
		attrs = appendJSON(attrs, "langfuse.observation.usage_details",
			map[string]int{"input": u.InputTokens, "output": u.OutputTokens, "total": total})
		attrs = append(attrs,
			kvInt("gen_ai.usage.input_tokens", int64(u.InputTokens)),
			kvInt("gen_ai.usage.output_tokens", int64(u.OutputTokens)))
	}
	if in.CostUSD > 0 {
		attrs = appendJSON(attrs, "langfuse.observation.cost_details", map[string]float64{"total": in.CostUSD})
	}
	if !in.CompletionStartTime.IsZero() {
		attrs = append(attrs, kv("langfuse.observation.completion_start_time",
			in.CompletionStartTime.UTC().Format(time.RFC3339Nano)))
	}
	if in.PromptName != "" {
		attrs = append(attrs, kv("langfuse.observation.prompt.name", in.PromptName))
		if in.PromptVersion > 0 {
			attrs = append(attrs, kvInt("langfuse.observation.prompt.version", int64(in.PromptVersion)))
		}
	}
	attrs = appendObservation(attrs, in.Metadata, in.Level, in.StatusMessage)
	t.client.append(t.newSpan(nameOr(in.Name, "generation"), start, end, attrs, in.Level))
}

// Span records a non-LLM step within this trace.
func (t *Trace) Span(in *SpanInput) {
	if in == nil {
		return
	}
	start, end := times(in.StartTime, in.EndTime)
	attrs := t.traceAttrs()
	attrs = append(attrs, kv("langfuse.observation.type", nameOr(in.Type, "span")))
	attrs = appendJSON(attrs, "langfuse.observation.input", in.Input)
	attrs = appendJSON(attrs, "langfuse.observation.output", in.Output)
	attrs = appendObservation(attrs, in.Metadata, in.Level, in.StatusMessage)
	t.client.append(t.newSpan(nameOr(in.Name, "span"), start, end, attrs, in.Level))
}

// Flush sends the buffer synchronously. Call it (or Close) before exit.
func (c *Client) Flush(ctx context.Context) error {
	c.mu.Lock()
	batch := c.buffer
	c.buffer = nil
	c.mu.Unlock()
	if len(batch) == 0 {
		return nil
	}
	return c.send(ctx, batch)
}

// Close stops background flushing and drains the buffer. It is safe to
// call more than once.
func (c *Client) Close(ctx context.Context) error {
	c.closeOnce.Do(func() {
		close(c.stop)
		<-c.done
	})
	return c.Flush(ctx)
}

func (c *Client) append(s span) {
	c.mu.Lock()
	var dropped int
	if over := len(c.buffer) + 1 - c.cfg.MaxBufferedSpans; over > 0 {
		dropped = over
		c.buffer = append(c.buffer[:0], c.buffer[over:]...)
	}
	c.buffer = append(c.buffer, s)
	c.mu.Unlock()
	if dropped > 0 {
		c.report(fmt.Errorf("langfuse: buffer full, dropped %d span(s)", dropped))
	}
}

func (c *Client) report(err error) {
	if err != nil && c.cfg.OnError != nil {
		c.cfg.OnError(err)
	}
}

func (c *Client) flushLoop() {
	defer close(c.done)
	t := time.NewTicker(c.cfg.FlushInterval)
	defer t.Stop()
	for {
		select {
		case <-c.stop:
			return
		case <-t.C:
			c.report(c.Flush(context.Background()))
		}
	}
}

// StatusError is returned when Langfuse answers with a non-2xx status.
type StatusError struct {
	StatusCode int
	Body       string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("langfuse otel export: status %d: %s", e.StatusCode, e.Body)
}

func (c *Client) send(ctx context.Context, spans []span) error {
	if c.cfg.BaseURL == "" {
		return ErrNoBaseURL
	}
	body, err := json.Marshal(c.payload(spans))
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", c.auth)
	req.Header.Set("Content-Type", "application/json")
	// Real-time ingestion into the Langfuse v4 data model.
	req.Header.Set("x-langfuse-ingestion-version", "4")
	res, err := c.cfg.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 512))
		return &StatusError{StatusCode: res.StatusCode, Body: strings.TrimSpace(string(msg))}
	}
	_, _ = io.Copy(io.Discard, res.Body)
	return nil
}

// ErrNoBaseURL is reported when Config.BaseURL is empty.
var ErrNoBaseURL = errors.New("langfuse: Config.BaseURL is empty")

// ---- OTLP/JSON encoding (opentelemetry-proto, JSON mapping) ----

type span struct {
	TraceID           string     `json:"traceId"`
	SpanID            string     `json:"spanId"`
	Name              string     `json:"name"`
	Kind              int        `json:"kind"`
	StartTimeUnixNano string     `json:"startTimeUnixNano"`
	EndTimeUnixNano   string     `json:"endTimeUnixNano"`
	Attributes        []keyValue `json:"attributes"`
	Status            *status    `json:"status,omitempty"`
}

type status struct {
	Code    int    `json:"code"`
	Message string `json:"message,omitempty"`
}

type keyValue struct {
	Key   string   `json:"key"`
	Value anyValue `json:"value"`
}

type anyValue struct {
	StringValue *string     `json:"stringValue,omitempty"`
	IntValue    *string     `json:"intValue,omitempty"`
	BoolValue   *bool       `json:"boolValue,omitempty"`
	DoubleValue *float64    `json:"doubleValue,omitempty"`
	ArrayValue  *arrayValue `json:"arrayValue,omitempty"`
}

type arrayValue struct {
	Values []anyValue `json:"values"`
}

func (c *Client) payload(spans []span) map[string]any {
	res := []keyValue{
		kv("service.name", nameOr(c.cfg.ServiceName, "langfuse-go")),
		kv("telemetry.sdk.name", "langfuse-go"),
		kv("telemetry.sdk.language", "go"),
		kv("telemetry.sdk.version", Version),
	}
	if c.cfg.Environment != "" {
		res = append(res, kv("deployment.environment.name", c.cfg.Environment))
	}
	return map[string]any{
		"resourceSpans": []any{map[string]any{
			"resource": map[string]any{"attributes": res},
			"scopeSpans": []any{map[string]any{
				"scope": map[string]any{"name": scopeName, "version": Version},
				"spans": spans,
			}},
		}},
	}
}

func (t *Trace) newSpan(name string, start, end time.Time, attrs []keyValue, lvl Level) span {
	s := span{
		TraceID:           t.id,
		SpanID:            randHex(8),
		Name:              name,
		Kind:              1, // SPAN_KIND_INTERNAL
		StartTimeUnixNano: strconv.FormatInt(start.UnixNano(), 10),
		EndTimeUnixNano:   strconv.FormatInt(end.UnixNano(), 10),
		Attributes:        attrs,
	}
	if lvl == LevelError {
		s.Status = &status{Code: 2} // STATUS_CODE_ERROR
	}
	return s
}

func (t *Trace) traceAttrs() []keyValue {
	in, cfg := t.in, t.client.cfg
	var a []keyValue
	if in.Name != "" {
		a = append(a, kv("langfuse.trace.name", in.Name))
	}
	if in.UserID != "" {
		a = append(a, kv("langfuse.user.id", in.UserID))
	}
	if in.SessionID != "" {
		a = append(a, kv("langfuse.session.id", in.SessionID))
	}
	if len(in.Tags) > 0 {
		vals := make([]anyValue, len(in.Tags))
		for i, tag := range in.Tags {
			vals[i] = str(tag)
		}
		a = append(a, keyValue{"langfuse.trace.tags", anyValue{ArrayValue: &arrayValue{vals}}})
	}
	a = appendMetadata(a, "langfuse.trace.metadata.", in.Metadata)
	if cfg.Release != "" {
		a = append(a, kv("langfuse.release", cfg.Release))
	}
	if cfg.Version != "" {
		a = append(a, kv("langfuse.version", cfg.Version))
	}
	if cfg.Environment != "" {
		a = append(a, kv("langfuse.environment", cfg.Environment))
	}
	return a
}

func appendObservation(a []keyValue, md map[string]any, lvl Level, msg string) []keyValue {
	a = appendMetadata(a, "langfuse.observation.metadata.", md)
	if lvl != "" {
		a = append(a, kv("langfuse.observation.level", string(lvl)))
	}
	if msg != "" {
		a = append(a, kv("langfuse.observation.status_message", msg))
	}
	return a
}

// appendMetadata flattens one level: each key becomes its own filterable
// attribute; non-scalar values are JSON-encoded.
func appendMetadata(a []keyValue, prefix string, md map[string]any) []keyValue {
	for _, k := range sortedKeys(md) {
		a = append(a, keyValue{prefix + k, toValue(md[k])})
	}
	return a
}

func toValue(v any) anyValue {
	switch x := v.(type) {
	case string:
		return str(x)
	case bool:
		return anyValue{BoolValue: &x}
	case int:
		s := strconv.FormatInt(int64(x), 10)
		return anyValue{IntValue: &s}
	case int64:
		s := strconv.FormatInt(x, 10)
		return anyValue{IntValue: &s}
	case float64:
		return anyValue{DoubleValue: &x}
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return str(fmt.Sprint(x))
		}
		return str(string(b))
	}
}

// appendJSON adds v as a JSON string attribute; strings are sent as-is so
// plain-text prompts are not double-quoted. nil and empty maps are skipped.
func appendJSON(a []keyValue, key string, v any) []keyValue {
	switch x := v.(type) {
	case nil:
		return a
	case string:
		return append(a, kv(key, x))
	case map[string]any:
		if len(x) == 0 {
			return a
		}
	}
	b, err := json.Marshal(v)
	if err != nil {
		return append(a, kv(key, fmt.Sprint(v)))
	}
	return append(a, kv(key, string(b)))
}

func kv(k, v string) keyValue { return keyValue{k, str(v)} }

func kvInt(k string, v int64) keyValue {
	s := strconv.FormatInt(v, 10)
	return keyValue{k, anyValue{IntValue: &s}}
}

func str(s string) anyValue { return anyValue{StringValue: &s} }

func nameOr(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func times(start, end time.Time) (time.Time, time.Time) {
	if start.IsZero() {
		start = time.Now()
		if !end.IsZero() && end.Before(start) {
			start = end
		}
	}
	if end.IsZero() {
		end = start
	}
	return start, end
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// randHex returns n random bytes hex-encoded. OTel requires non-zero ids.
func randHex(n int) string {
	b := make([]byte, n)
	for {
		if _, err := rand.Read(b); err != nil {
			panic("langfuse: crypto/rand failed: " + err.Error())
		}
		for _, x := range b {
			if x != 0 {
				return hex.EncodeToString(b)
			}
		}
	}
}
