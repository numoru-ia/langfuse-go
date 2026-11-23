# Changelog

## v0.2.0 — 2026-11-23

**Transport: OpenTelemetry instead of the legacy ingestion API.** Langfuse Cloud became v4-only on 2026-11-16 and removed legacy trace ingestion through `/api/public/ingestion` ([compatibility table](https://langfuse.com/docs/compatibility)). v0.1 kept posting there, and background flush errors were discarded, so traces silently stopped arriving on Cloud.

- Spans are exported as OTLP/HTTP JSON to `/api/public/otel/v1/traces`, with `x-langfuse-ingestion-version: 4`. Still zero dependencies.
- Works on Langfuse Cloud (EU, US, JP, HIPAA) and self-hosted Langfuse ≥ 3.22.
- Public API is backward compatible (`Config`, `New`, `Trace`, `Generation`, `Usage`, `Flush`, `Close`).
- **Behaviour change:** a trace is created by its first observation. `Trace()` alone no longer sends anything, so a trace with no generations or spans does not appear.
- New: `Trace.Span` (types `tool`, `retriever`, `agent`, `guardrail`, …), `Trace.ID`, generation `ModelParameters`, `CostUSD`, `StartTime`/`EndTime`, `CompletionStartTime`, prompt name/version, `Level`/`StatusMessage`, observation `Metadata`.
- New config: `ServiceName`, `Environment`, `Release`, `Version`, `MaxBufferedSpans`, `OnError`.
- Fixes: ids are now random (`crypto/rand`; v0.1 derived them from the clock and could collide under concurrency); `Close` is idempotent and waits for the flush loop; the buffer is bounded; non-2xx responses return a `*StatusError` with the response body.
- Tests: 97% coverage, race detector clean.

## v0.1.0 — 2026-04-19

Initial scaffold: batching client for the Langfuse v3 ingestion API.
