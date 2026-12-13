package mixed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

const (
	maxTokens   = 64
	maxResponse = 4 << 20
)

var malformed = errors.New("invalid model response")

// One connection per request. The HTTP transport can report WroteRequest
// before its buffer is flushed. Observe the actual socket boundary instead.
type window struct {
	sent, first atomic.Pointer[time.Time]
}

type timedConn struct {
	net.Conn
	*window
}

func (c timedConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if n > 0 {
		now := time.Now()
		c.sent.Store(&now)
	}
	return n, err
}

func (c timedConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.first.Load() == nil {
		now := time.Now()
		c.first.CompareAndSwap(nil, &now)
	}
	return n, err
}

func (w *window) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	return timedConn{conn, w}, nil
}

// Only fixed diagnostics leave the client. A server may echo private data in an error.
func (b benchmark) post(ctx context.Context, endpoint string, payload, reply any) (observation, error) {
	var zero observation
	data, err := json.Marshal(payload)
	if err != nil {
		return zero, errors.New("cannot encode request")
	}
	var timing window
	client := http.Client{
		Transport:     &http.Transport{DialContext: timing.dial, DisableKeepAlives: true},
		Timeout:       b.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return zero, errors.New("invalid endpoint")
	}
	req.Header.Set("Content-Type", "application/json")
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return zero, requestError(ctx, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return zero, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	buf, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	elapsed := time.Since(start)
	if err != nil {
		return zero, requestError(ctx, err)
	}
	if len(buf) > maxResponse || json.Unmarshal(buf, reply) != nil {
		return zero, malformed
	}
	write, read := timing.sent.Load(), timing.first.Load()
	if write == nil || read == nil || !write.Before(*read) {
		// Very fast responses can share a clock tick with the write or race
		// the writer. Count the reply, but never claim overlap from it.
		return observation{elapsed: elapsed}, nil
	}
	return observation{start: *write, firstByte: *read, elapsed: elapsed}, nil
}

func requestError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return context.DeadlineExceeded
	}
	return errors.New("request failed")
}

func (b benchmark) chat(ctx context.Context, i int) (observation, error) {
	prompt := fmt.Sprintf("For sample %03d, explain why a queue might build up during indexing.", i)
	payload := map[string]any{"model": b.ChatModel, "messages": []map[string]string{{"role": "user", "content": prompt}},
		"temperature": 0, "max_tokens": maxTokens, "stream": false}
	var reply struct {
		Model   string
		Error   *json.RawMessage
		Choices []struct {
			Message      struct{ Content string }
			FinishReason string `json:"finish_reason"`
		}
		Usage struct {
			Tokens int `json:"completion_tokens"`
		}
	}
	o, err := b.post(ctx, b.ChatURL+"/chat/completions", payload, &reply)
	if err != nil {
		return observation{}, err
	}
	if reply.Error != nil || reply.Model != b.ChatModel || len(reply.Choices) != 1 || strings.TrimSpace(reply.Choices[0].Message.Content) == "" ||
		reply.Usage.Tokens < 1 || reply.Usage.Tokens > maxTokens {
		return observation{}, malformed
	}
	switch reply.Choices[0].FinishReason {
	case "", "stop", "length":
	default:
		return observation{}, malformed
	}
	o.units = reply.Usage.Tokens
	return o, nil
}

func (b benchmark) embed(ctx context.Context, i int) (observation, error) {
	docs := make([]string, b.Batch)
	for j := range docs {
		docs[j] = fmt.Sprintf("Batch %03d document %02d. Indexing a project adds work to the queue.", i, j)
	}
	payload := map[string]any{"model": b.EmbedModel, "input": docs, "encoding_format": "float"}
	var reply struct {
		Model string
		Error *json.RawMessage
		Data  []struct {
			Index     *int
			Embedding []*float64
		}
	}
	o, err := b.post(ctx, b.EmbedURL+"/embeddings", payload, &reply)
	if err != nil {
		return observation{}, err
	}
	if reply.Error != nil || reply.Model != b.EmbedModel || len(reply.Data) != b.Batch {
		return observation{}, malformed
	}
	seen := make([]bool, b.Batch)
	for _, item := range reply.Data {
		if item.Index == nil || *item.Index < 0 || *item.Index >= b.Batch || seen[*item.Index] || len(item.Embedding) != b.Dimensions {
			return observation{}, malformed
		}
		seen[*item.Index] = true
		for _, v := range item.Embedding {
			if v == nil {
				return observation{}, malformed
			}
		}
	}
	o.units = b.Batch
	return o, nil
}
