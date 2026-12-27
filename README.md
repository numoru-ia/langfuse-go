# langfuse-go

[![Go Reference](https://pkg.go.dev/badge/github.com/numoru-ia/langfuse-go.svg)](https://pkg.go.dev/github.com/numoru-ia/langfuse-go)
[![License](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE)
[![Go Version](https://img.shields.io/badge/go-1.21%2B-00ADD8.svg)](https://go.dev)

> **Minimal, zero-dependency Go client for [Langfuse](https://langfuse.com).** Exports traces over OpenTelemetry (OTLP/HTTP, JSON) to Langfuse Cloud v4 and self-hosted Langfuse ≥ 3.22 — no OTel SDK required.

> [!IMPORTANT]
> **v0.2.0 (2026-11-23): moved from `/api/public/ingestion` to OpenTelemetry.** Langfuse Cloud became v4-only on 2026-11-16 and removed legacy trace ingestion ([compatibility table](https://langfuse.com/docs/compatibility)), so v0.1 silently stopped delivering traces to Cloud. Upgrade with `go get github.com/numoru-ia/langfuse-go@v0.2.0`; the API is backward compatible. See [CHANGELOG.md](CHANGELOG.md).

Companion article: [Memory for your AI agents without losing control or audit](https://numoru.com/en/contributions/langfuse-redis-memoria-agentes) ([español](https://numoru.com/es/contributions/langfuse-redis-memoria-agentes)).

---

## Why another Langfuse client?

The official Langfuse SDKs are Python/JS-first. Go teams that need LLM tracing typically hand-roll a client or pull in a heavy OpenTelemetry pipeline. `langfuse-go` sits in between: a single-file client that writes OTLP/JSON with Langfuse's documented `langfuse.*` span attributes (plus `gen_ai.*` semantic conventions), batches spans in memory, and flushes asynchronously.

| Feature | `langfuse-go` | Official Python SDK | OpenTelemetry → Langfuse | Hand-rolled `http.Client` |
|---|---|---|---|---|
| Native Go | ✅ | ❌ | ✅ | ✅ |
| Works on Langfuse Cloud v4 | ✅ (OTLP) | ✅ | ✅ | depends |
| Zero external deps | ✅ | ❌ | ❌ | ✅ |
| Async batching | ✅ | ✅ | ✅ | ❌ |
| Configurable flush interval | ✅ | ✅ | ✅ | ❌ |
| Built-in LLM semantics (traces / generations / usage) | ✅ | ✅ | ⚠️ via conventions | ❌ |
| Binary size overhead | ~0 KB | n/a | ~2–4 MB | 0 KB |
| Learning curve | Minutes | Hours | Days | Hours |

---

## Install

```bash
go get github.com/numoru-ia/langfuse-go
```

Requires **Go 1.21+**. No third-party dependencies — the package uses only the standard library.

---

## Quick start

```go
package main

import (
    "context"
    "log"
    "os"
    "time"

    langfuse "github.com/numoru-ia/langfuse-go"
)

func main() {
    lf := langfuse.New(langfuse.Config{
        BaseURL:     "https://cloud.langfuse.com", // or https://us.cloud.langfuse.com, or self-hosted
        PublicKey:   os.Getenv("LANGFUSE_PUBLIC_KEY"),
        SecretKey:   os.Getenv("LANGFUSE_SECRET_KEY"),
        ServiceName: "support-agent",
        Environment: "production",
        OnError:     func(err error) { log.Println("langfuse:", err) },
    })
    defer lf.Close(context.Background())

    start := time.Now()

    trace := lf.Trace(&langfuse.TraceInput{
        Name:      "support-agent",
        SessionID: "session-42",
        UserID:    "user-7",
        Metadata:  map[string]any{"tenant_id": "acme"},
        Tags:      []string{"prod", "es-MX"},
    })

    trace.Generation(&langfuse.GenerationInput{
        Name:   "agent-turn",
        Model:  "claude-sonnet-5-5",
        Input:  "What's my outstanding balance?",
        Output: "Your current balance is $1,240 MXN.",
        Usage: &langfuse.Usage{
            InputTokens:  128,
            OutputTokens: 42,
        },
        StartTime: start, EndTime: time.Now(),
    })

    trace.Span(&langfuse.SpanInput{
        Name: "lookup-balance", Type: "tool",
        Input: map[string]any{"account": "acme-01"}, Output: 1240,
    })
}
```

---

## Architecture

Events are appended to an in-memory buffer and flushed on a timer (or on explicit `Flush` / `Close`). A single background goroutine owns the flush loop; all public methods are safe for concurrent use from multiple goroutines.

```mermaid
flowchart LR
    A[Your Go code] -->|Trace / Generation| B[Client.append]
    B --> C{{In-memory buffer}}
    D[flushLoop goroutine] -->|every FlushInterval| E[Client.Flush]
    E --> C
    E -->|POST /api/public/otel/v1/traces (OTLP/JSON)| F[(Langfuse API)]
    G[Close / Flush] --> E
    F -->|200 OK| H[Langfuse UI / Dashboards]

    style C fill:#fef3c7,stroke:#d97706
    style F fill:#dbeafe,stroke:#2563eb
    style H fill:#dcfce7,stroke:#16a34a
```

### Client lifecycle — state diagram

```mermaid
stateDiagram-v2
    [*] --> Initialized: New(cfg)
    Initialized --> Running: flushLoop started
    Running --> Running: Generation() / Span() append spans
    Running --> Flushing: ticker fires OR Flush() called
    Flushing --> Running: batch sent (buffer emptied)
    Running --> Closing: Close(ctx)
    Closing --> Flushed: final Flush drains buffer
    Flushed --> [*]

    note right of Running
        All public methods are
        goroutine-safe (sync.Mutex)
    end note
```

### Sequence: tracing an LLM call

```mermaid
sequenceDiagram
    autonumber
    participant App as Your Go service
    participant LF as langfuse.Client
    participant Buf as In-memory buffer
    participant Loop as flushLoop()
    participant API as Langfuse API

    App->>LF: lf.Trace(TraceInput{...})
    LF-->>App: *Trace handle (OTel trace id, nothing sent yet)

    App->>LF: trace.Generation(GenerationInput{...})
    LF->>Buf: append(span: langfuse.observation.type=generation)

    Note over Loop,Buf: Every FlushInterval (default 3s)
    Loop->>Buf: drain buffer
    Loop->>API: POST /api/public/otel/v1/traces<br/>Basic auth (pk:sk) + x-langfuse-ingestion-version: 4
    API-->>Loop: 2xx / error

    App->>LF: lf.Close(ctx)  // on shutdown
    LF->>Buf: drain remaining events
    LF->>API: final batch POST
    API-->>LF: 2xx
```

---

## API surface

| Type / Function | Purpose |
|---|---|
| `Config` | Base URL, credentials, flush interval, optional `*http.Client` |
| `New(Config) *Client` | Construct the client and start the flush loop |
| `*Client.Trace(*TraceInput) *Trace` | Open a new trace; returns a handle for child events |
| `*Trace.ID() string` | OTel trace id = Langfuse trace id (use it to attach scores) |
| `*Trace.Generation(*GenerationInput)` | Record an LLM call: model, parameters, input/output, usage, cost, timing, prompt name/version, level |
| `*Trace.Span(*SpanInput)` | Record a non-LLM step; `Type` can be `tool`, `retriever`, `agent`, `guardrail`… |
| `*Client.Flush(ctx) error` | Synchronously send any buffered events |
| `*Client.Close(ctx) error` | Stop the flush loop and drain the buffer |

### Configuration

| Field | Default | Description |
|---|---|---|
| `BaseURL` | — (required) | e.g. `https://cloud.langfuse.com` or your self-hosted URL |
| `PublicKey` | — (required) | Langfuse project public key (`pk-lf-…`) |
| `SecretKey` | — (required) | Langfuse project secret key (`sk-lf-…`) |
| `FlushInterval` | `3s` | How often the background goroutine flushes |
| `HTTPClient` | `&http.Client{Timeout: 10s}` | Inject for custom transports, proxies, or retries |
| `MaxBufferedSpans` | `10000` | Buffer cap; oldest spans are dropped (and reported) when full |
| `ServiceName` | `langfuse-go` | OTel `service.name` resource attribute |
| `Environment`, `Release`, `Version` | — | Applied to every trace (`langfuse.environment`, `langfuse.release`, `langfuse.version`) |
| `OnError` | — | Receives background flush errors and dropped-span notices |

### What is sent

One OTLP `ExportTraceServiceRequest` per flush, as JSON, with `Authorization: Basic base64(pk:sk)` and `x-langfuse-ingestion-version: 4` (real-time ingestion into the v4 data model). Trace-level attributes (`langfuse.trace.name`, `langfuse.user.id`, `langfuse.session.id`, `langfuse.trace.tags`, `langfuse.trace.metadata.*`) are copied onto **every** span, as Langfuse recommends, so you can filter on any observation. Generations set `langfuse.observation.type=generation`, `langfuse.observation.model.name`, `langfuse.observation.usage_details` (`input`/`output`/`total`) and the matching `gen_ai.*` keys. Attribute reference: [Langfuse OpenTelemetry docs](https://langfuse.com/integrations/native/opentelemetry).

---

## Best practices

- **Always `Close` on shutdown.** `Close` stops the flush goroutine and drains remaining events — without it you may lose the last batch.
- **One client per process.** The client is cheap but maintains an independent buffer and goroutine; share it across request handlers.
- **Set `SessionID` to correlate multi-turn conversations.** Langfuse groups traces by session for replay.
- **Scrub PII before `Input` / `Output`.** Langfuse stores what you send; redact sensitive fields upstream.
- **Pick a sensible `FlushInterval`.** Low values (≤1s) increase request rate; high values (>10s) delay observability.

---

## Testing against a local Langfuse

Spin up the full self-hosted stack (Langfuse + Postgres + ClickHouse + Redis) in ~30 seconds using the companion repo [`ai-stack-do`](https://github.com/numoru-ia/ai-stack-do), then point `BaseURL` at `http://localhost:3000`.

---

## Roadmap

- [x] `Span` observations (tool, retriever, agent, guardrail…) — v0.2.0
- [x] OpenTelemetry export (OTLP/HTTP JSON) — v0.2.0
- [ ] Nested observations (parent span ids)
- [ ] `Score` creation (`/api/public/scores`) for evaluation feedback loops
- [ ] Retry with exponential backoff on 5xx / 429
- [ ] gzip request bodies

---

## Contributing

Issues and PRs are welcome. For material changes, open an issue first to discuss design. Please keep the client dependency-free — that is a hard constraint.

## License

Apache 2.0 — see [LICENSE](LICENSE).
