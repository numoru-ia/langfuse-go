package langfuse_test

import (
	"context"
	"log"
	"os"
	"time"

	langfuse "github.com/numoru-ia/langfuse-go"
)

func Example() {
	lf := langfuse.New(langfuse.Config{
		BaseURL:     "https://cloud.langfuse.com",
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
		Name:      "agent-turn",
		Model:     "claude-sonnet-5-5",
		Input:     "What's my outstanding balance?",
		Output:    "Your current balance is $1,240 MXN.",
		Usage:     &langfuse.Usage{InputTokens: 128, OutputTokens: 42},
		StartTime: start, EndTime: time.Now(),
	})
	trace.Span(&langfuse.SpanInput{
		Name: "lookup-balance", Type: "tool",
		Input: map[string]any{"account": "acme-01"}, Output: 1240,
	})
}
