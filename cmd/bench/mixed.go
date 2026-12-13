package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/cristiangirlea/llm-agent-benchmark/internal/mixed"
)

func runMixed(ctx context.Context, args []string, out, diagnostics io.Writer) int {
	var c mixed.Config
	f := flag.NewFlagSet("mixed", flag.ContinueOnError)
	f.SetOutput(diagnostics)
	f.StringVar(&c.ChatURL, "chat-url", "", "chat endpoint (http://127.0.0.1:PORT/v1)")
	f.StringVar(&c.ChatModel, "chat-model", "", "served chat model ID")
	f.StringVar(&c.EmbedURL, "embed-url", "", "embedding endpoint (http://127.0.0.1:PORT/v1)")
	f.StringVar(&c.EmbedModel, "embed-model", "", "served embedding model ID")
	f.IntVar(&c.Dimensions, "dimensions", 0, "expected embedding width (required)")
	f.IntVar(&c.Rounds, "rounds", 20, "measured chat requests per phase")
	f.IntVar(&c.Batch, "batch", 8, "documents per mixed round")
	f.DurationVar(&c.Timeout, "timeout", 30*time.Second, "per-request timeout")
	if err := f.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if f.NArg() != 0 {
		f.Usage()
		return 2
	}
	if err := c.Validate(); err != nil {
		fmt.Fprintln(diagnostics, "bench mixed:", err)
		return 2
	}
	report, err := mixed.Run(ctx, c)
	if e := json.NewEncoder(out).Encode(report); e != nil {
		fmt.Fprintln(diagnostics, "bench mixed: could not write report")
		return 1
	}
	if err != nil {
		fmt.Fprintln(diagnostics, "bench mixed:", err)
		return 1
	}
	return 0
}
