// Package mixed compares a fixed chat workload with and without concurrent embedding work.
package mixed

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

type Config struct {
	ChatURL, ChatModel, EmbedURL, EmbedModel string
	Rounds, Batch, Dimensions                int
	Timeout                                  time.Duration
}

func local(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") || u.EscapedPath() != "/v1" {
		return false
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if err != nil || ip.Zone() != "" || !ip.IsLoopback() {
		return false
	}
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	return err == nil && port > 0
}

func (c Config) Validate() error {
	if !local(c.ChatURL) || !local(c.EmbedURL) {
		return errors.New("use explicit HTTP loopback IPs with port and /v1 path")
	}
	for _, model := range []string{c.ChatModel, c.EmbedModel} {
		if strings.TrimSpace(model) == "" || len(model) > 256 {
			return errors.New("supply both model IDs (1–256 bytes)")
		}
	}
	if c.Rounds < 1 || c.Rounds > 100 || c.Batch < 1 || c.Batch > 32 || c.Dimensions < 1 || c.Dimensions > 4096 || c.Timeout <= 0 || c.Timeout > 5*time.Minute {
		return errors.New("require 1–100 rounds, 1–32 documents, 1–4096 dimensions and a positive timeout up to 5m")
	}
	return nil
}

type Metrics struct {
	Successes int     `json:"successful_requests"`
	Units     int     `json:"units"`
	P50       float64 `json:"p50_ms"`
	P95       float64 `json:"p95_ms"`
	Rate      float64 `json:"units_per_second"`
}

type Report struct {
	Valid      bool    `json:"valid"`
	ChatModel  string  `json:"chat_model"`
	EmbedModel string  `json:"embedding_model"`
	Dimensions int     `json:"dimensions"`
	Rounds     int     `json:"planned_rounds"`
	Batch      int     `json:"batch"`
	Alone      Metrics `json:"chat_alone_tokens"`
	Mixed      Metrics `json:"chat_mixed_tokens"`
	Embeddings Metrics `json:"mixed_documents"`
	Overlap    int     `json:"overlapping_rounds"`
}

type observation struct {
	start, firstByte time.Time
	elapsed          time.Duration
	units            int
}

func (a observation) overlaps(b observation) bool {
	// Require both complete requests to have been written before either response began.
	return !a.start.IsZero() && !b.start.IsZero() && a.start.Before(b.firstByte) && b.start.Before(a.firstByte)
}

func stats(samples []observation) Metrics {
	var m Metrics
	var total time.Duration
	var times []time.Duration
	for _, s := range samples {
		if s.units == 0 {
			continue
		}
		m.Units += s.units
		total += s.elapsed
		times = append(times, s.elapsed)
	}
	m.Successes = len(times)
	if m.Successes > 0 {
		slices.Sort(times)
		percentile := func(p int) float64 { return float64(times[(p*len(times)+99)/100-1]) / float64(time.Millisecond) }
		m.P50, m.P95 = percentile(50), percentile(95)
		if total > 0 {
			m.Rate = float64(m.Units) / total.Seconds()
		}
	}
	return m
}

type benchmark struct {
	Config
}

// Run stops on the first failure. Successful observations are retained even on a partial run.
func Run(ctx context.Context, c Config) (r Report, err error) {
	if err = c.Validate(); err != nil {
		return r, err
	}
	b := benchmark{c}
	r = Report{ChatModel: c.ChatModel, EmbedModel: c.EmbedModel, Dimensions: c.Dimensions, Rounds: c.Rounds, Batch: c.Batch}
	var alone, mixed, embeds []observation
	defer func() {
		r.Alone, r.Mixed, r.Embeddings = stats(alone), stats(mixed), stats(embeds)
		if err == nil {
			err = r.finish()
		}
	}()
	if _, err = b.chat(ctx, 0); err != nil {
		return r, fmt.Errorf("chat warmup: %w", err)
	}
	if _, err = b.embed(ctx, 0); err != nil {
		return r, fmt.Errorf("embedding warmup: %w", err)
	}
	for i := 1; i <= c.Rounds; i++ {
		s, e := b.chat(ctx, i)
		if e != nil {
			return r, fmt.Errorf("chat alone round %d: %w", i, e)
		}
		alone = append(alone, s)
	}
	for i := 1; i <= c.Rounds; i++ {
		chat, embed, e := b.pair(ctx, i)
		mixed = append(mixed, chat)
		embeds = append(embeds, embed)
		if e != nil {
			return r, fmt.Errorf("mixed round %d: %w", i, e)
		}
		if chat.overlaps(embed) {
			r.Overlap++
		}
	}
	return r, ctx.Err()
}

func (r *Report) finish() error {
	if r.Overlap != r.Rounds {
		return errors.New("could not confirm overlap in every mixed round")
	}
	if r.Alone.Rate == 0 || r.Mixed.Rate == 0 || r.Embeddings.Rate == 0 {
		return errors.New("insufficient clock resolution")
	}
	r.Valid = true
	return nil
}

func (b benchmark) pair(parent context.Context, i int) (observation, observation, error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	var embedding observation
	var embedErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		embedding, embedErr = b.embed(ctx, i)
		if embedErr != nil {
			cancel()
		}
	}()
	chat, chatErr := b.chat(ctx, i)
	if chatErr != nil {
		cancel()
	}
	<-done
	if embedErr != nil && !errors.Is(embedErr, context.Canceled) {
		return chat, embedding, fmt.Errorf("embedding: %w", embedErr)
	}
	if chatErr != nil {
		return chat, embedding, fmt.Errorf("chat: %w", chatErr)
	}
	return chat, embedding, embedErr
}
