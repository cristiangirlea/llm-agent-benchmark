package mixed

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const chatOK = `{"model":"chat","choices":[{"message":{"content":"Hello"}}],"usage":{"completion_tokens":9}}`
const embedOK = `{"model":"embed","data":[{"index":1,"embedding":[0.5,-1]},{"index":0,"embedding":[0,1]}]}`

func server(t *testing.T, fn http.HandlerFunc) string {
	t.Helper()
	s := httptest.NewServer(fn)
	t.Cleanup(s.Close)
	return s.URL + "/v1"
}
func config(chat, embed string) Config {
	return Config{ChatURL: chat, EmbedURL: embed, ChatModel: "chat", EmbedModel: "embed", Rounds: 2, Batch: 2, Dimensions: 2, Timeout: 3 * time.Second}
}

func TestComparison(t *testing.T) {
	// Both handlers must see the mixed request before either answers.
	atChat, atEmbed := make(chan struct{}, 1), make(chan struct{}, 1)
	syncPair := func(r *http.Request, here, other chan struct{}) {
		here <- struct{}{}
		select {
		case <-other:
			// Give even a coarse test clock a measurable service interval.
			time.Sleep(10 * time.Millisecond)
		case <-r.Context().Done():
			t.Error("expected concurrent requests")
		}
	}
	prompts := make(chan string, 5)
	chat := server(t, func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Model    string
			Stream   bool
			Messages []struct{ Content string }
		}
		if r.Method != "POST" || r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&in) != nil || in.Model != "chat" || in.Stream || len(in.Messages) != 1 {
			t.Error("bad chat request")
			return
		}
		prompts <- in.Messages[0].Content
		if len(prompts) > 3 {
			syncPair(r, atChat, atEmbed)
		} else {
			time.Sleep(10 * time.Millisecond)
		}
		io.WriteString(w, chatOK)
	})
	var batches atomic.Int32
	embed := server(t, func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Model string
			Input []string
		}
		if r.Method != "POST" || r.URL.Path != "/v1/embeddings" || json.NewDecoder(r.Body).Decode(&in) != nil || in.Model != "embed" || len(in.Input) != 2 || in.Input[0] == in.Input[1] {
			t.Error("bad batch")
			return
		}
		if batches.Add(1) > 1 {
			syncPair(r, atEmbed, atChat)
		}
		io.WriteString(w, embedOK)
	})
	got, err := Run(t.Context(), config(chat, embed))
	if err != nil {
		t.Fatal(err)
	}
	if !got.Valid || got.Overlap != 2 || batches.Load() != 3 || len(prompts) != 5 {
		t.Fatalf("warmups or mixed workload: %+v", got)
	}
	close(prompts)
	var all []string
	for p := range prompts {
		all = append(all, p)
	}
	if all[0] == all[1] || all[1] == all[2] || !slices.Equal(all[1:3], all[3:]) {
		t.Fatalf("prompts %v", all)
	}
	for _, m := range []Metrics{got.Alone, got.Mixed, got.Embeddings} {
		if m.Successes != 2 || m.P50 <= 0 || m.P95 < m.P50 || m.Rate <= 0 {
			t.Errorf("metrics %+v", m)
		}
	}
	if got.Alone.Units != 18 || got.Mixed.Units != 18 || got.Embeddings.Units != 4 {
		t.Fatalf("unexpected counts %+v", got)
	}
}

func TestFailedPairCancelsPeer(t *testing.T) {
	var chats, embeds atomic.Int32
	arrived := make(chan struct{})
	stopped := make(chan struct{})
	chat := server(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		if chats.Add(1) <= 3 {
			io.WriteString(w, chatOK)
			return
		}
		close(arrived)
		<-r.Context().Done()
		close(stopped)
	})
	embed := server(t, func(w http.ResponseWriter, r *http.Request) {
		if embeds.Add(1) == 1 {
			io.WriteString(w, embedOK)
			return
		}
		select {
		case <-arrived:
		case <-r.Context().Done():
			return
		}
		http.Error(w, "private error body", http.StatusBadGateway)
	})
	got, err := Run(t.Context(), config(chat, embed))
	if err == nil || !strings.Contains(err.Error(), "embedding: HTTP 502") || strings.Contains(err.Error(), "private") || got.Valid ||
		got.Alone.Successes != 2 || got.Mixed.Successes != 0 || got.Embeddings.Successes != 0 || embeds.Load() != 2 {
		t.Fatalf("got %+v %v", got, err)
	}
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("sibling did not stop")
	}
}

func TestExplicitCompletion(t *testing.T) {
	for _, reason := range []string{"stop", "length"} {
		t.Run(reason, func(t *testing.T) {
			reply := strings.Replace(chatOK, `"message":`, `"finish_reason":"`+reason+`","message":`, 1)
			s := server(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/v1/embeddings" {
					io.WriteString(w, `{"error":null,`+embedOK[1:])
					return
				}
				io.WriteString(w, `{"error":null,`+reply[1:])
			})
			b := benchmark{config(s, s)}
			if chat, err := b.chat(t.Context(), 1); err != nil || chat.units != 9 {
				t.Fatalf("chat %v %v", chat, err)
			}
			if batch, err := b.embed(t.Context(), 1); err != nil || batch.units != 2 {
				t.Fatalf("embedding %v %v", batch, err)
			}
		})
	}
}

func TestRejectInvalidResponses(t *testing.T) {
	for _, test := range []struct {
		name, reply string
		embed       bool
	}{
		{"bad JSON", "{", false},
		{"empty reply", strings.Replace(chatOK, "Hello", " ", 1), false},
		{"generation failed", strings.Replace(chatOK, `"message":`, `"finish_reason":"error","message":`, 1), false},
		{"refused", strings.Replace(chatOK, `"message":`, `"finish_reason":"content_filter","message":`, 1), false},
		{"response error", `{"error":{"message":"private"},` + chatOK[1:], false},
		{"missing model", strings.Replace(chatOK, `"model":"chat",`, "", 1), false},
		{"missing embedding model", strings.Replace(embedOK, `"model":"embed",`, "", 1), true},
		{"embedding error", `{"error":"private",` + embedOK[1:], true},
		{"model mismatch", strings.Replace(chatOK, "chat", "other", 1), false},
		{"missing usage", strings.Replace(chatOK, "completion_tokens", "incorrect", 1), false},
		{"excess usage", strings.Replace(chatOK, ":9", ":65", 1), false},
		{"embedding model", strings.Replace(embedOK, "embed", "other", 1), true},
		{"missing vector", `{"model":"embed","data":[]}`, true},
		{"wrong width", strings.Replace(embedOK, "0.5,-1", "0", 1), true},
		{"null", strings.Replace(embedOK, "0.5", "null", 1), true},
		{"overflow", strings.Replace(embedOK, "0.5", "1e400", 1), true},
		{"duplicate", strings.Replace(embedOK, `"index":1`, `"index":0`, 1), true},
		{"missing index", strings.Replace(embedOK, `"index":1,`, "", 1), true},
		{"out of range", strings.Replace(embedOK, `"index":1`, `"index":2`, 1), true},
		{"oversize", chatOK + strings.Repeat(" ", maxResponse), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := server(t, func(w http.ResponseWriter, r *http.Request) {
				if test.embed && r.URL.Path == "/v1/chat/completions" {
					io.WriteString(w, chatOK)
					return
				}
				if !test.embed && r.URL.Path == "/v1/embeddings" {
					io.WriteString(w, embedOK)
					return
				}
				io.WriteString(w, test.reply)
			})
			got, err := Run(t.Context(), config(s, s))
			if got.Valid || !errors.Is(err, malformed) || got.Alone.Successes != 0 {
				t.Fatalf("%+v %v", got, err)
			}
		})
	}
}

func TestNoOverlap(t *testing.T) {
	// Hold one mixed request at the transport until the other gets a reply.
	// Both calls complete successfully, but their service windows are disjoint.
	s := server(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(15 * time.Millisecond)
		if r.URL.Path == "/v1/embeddings" {
			io.WriteString(w, embedOK)
			return
		}
		io.WriteString(w, chatOK)
	})
	firstReply := make(chan struct{})
	var writes, reads atomic.Int32
	trace := &httptrace.ClientTrace{
		WroteRequest: func(httptrace.WroteRequestInfo) {
			if writes.Add(1) == 4 {
				select {
				case <-firstReply:
				case <-time.After(time.Second):
					t.Error("peer response never arrived")
				}
			}
		},
		GotFirstResponseByte: func() {
			if reads.Add(1) == 4 {
				close(firstReply)
			}
		},
	}
	c := config(s, s)
	c.Rounds = 1
	got, err := Run(httptrace.WithClientTrace(t.Context(), trace), c)
	if got.Valid || err == nil || got.Overlap != 0 || got.Mixed.Successes != 1 || got.Embeddings.Successes != 1 {
		t.Fatalf("sequential responses: %+v %v", got, err)
	}
}

func TestCancelActivePair(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var calls atomic.Int32
	s := server(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		n := calls.Add(1)
		if n > 4 {
			if n == 6 {
				cancel()
			}
			<-r.Context().Done()
			return
		}
		if r.URL.Path == "/v1/embeddings" {
			io.WriteString(w, embedOK)
			return
		}
		io.WriteString(w, chatOK)
	})
	got, err := Run(ctx, config(s, s))
	if got.Valid || !errors.Is(err, context.Canceled) || calls.Load() != 6 || got.Alone.Successes != 2 || got.Mixed.Successes != 0 || got.Embeddings.Successes != 0 {
		t.Fatalf("cancelled pair: %+v %v", got, err)
	}
}

func TestNoRedirectOrFallback(t *testing.T) {
	var calls atomic.Int32
	dest := server(t, func(w http.ResponseWriter, r *http.Request) { calls.Add(1) })
	src := server(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, dest, http.StatusTemporaryRedirect) })
	got, err := Run(t.Context(), config(src, dest))
	if got.Valid || err == nil || !strings.Contains(err.Error(), "307") || calls.Load() != 0 {
		t.Fatalf("%+v %v", got, err)
	}
}

func TestTimeoutAndCancellation(t *testing.T) {
	s := server(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	})
	c := config(s, s)
	c.Timeout = 100 * time.Millisecond
	got, err := Run(t.Context(), c)
	if got.Valid || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout %+v %v", got, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	got, err = Run(ctx, c)
	if got.Valid || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel %+v %v", got, err)
	}
}

func TestBounds(t *testing.T) {
	valid := config("http://127.0.0.1:80/v1", "http://[::1]:81/v1")
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"http://example.invalid:8000/v1", "http://127.0.0.1:0/v1", "http://127.0.0.1:65536/v1", "http://127.0.0.1/v1", "http://user@127.0.0.1:80/v1", "http://127.0.0.1:80/v1?a=b", "http://127.0.0.1:80/v1#x", "http://127.0.0.1:80/v1/other", "file:///tmp"} {
		if local(bad) {
			t.Errorf("accepted %q", bad)
		}
	}
	for _, alter := range []func(*Config){
		func(c *Config) { c.Rounds = 0 }, func(c *Config) { c.Rounds = 101 }, func(c *Config) { c.Dimensions = 0 }, func(c *Config) { c.Dimensions = 4097 },
		func(c *Config) { c.Batch = 0 }, func(c *Config) { c.Batch = 33 }, func(c *Config) { c.Timeout = 0 }, func(c *Config) { c.Timeout = 6 * time.Minute },
		func(c *Config) { c.EmbedModel = "" }, func(c *Config) { c.ChatModel = " " }, func(c *Config) { c.EmbedURL = "" }, func(c *Config) { c.ChatURL = "" }} {
		c := valid
		alter(&c)
		if c.Validate() == nil {
			t.Errorf("accepted %+v", c)
		}
	}
}

func TestStatistics(t *testing.T) {
	var samples []observation
	for i := 20; i > 0; i-- {
		samples = append(samples, observation{elapsed: time.Duration(i) * time.Millisecond, units: 21})
	}
	got := stats(append(samples, observation{}))
	if got.P50 != 10 || got.P95 != 19 || got.Rate != 2000 || got.Successes != 20 {
		t.Fatalf("%+v", got)
	}
	start := time.Now()
	window := func(i int) observation {
		return observation{start: start.Add(time.Duration(i)), firstByte: start.Add(time.Duration(i + 2))}
	}
	if window(1).overlaps(window(3)) || window(5).overlaps(window(1)) || !window(1).overlaps(window(2)) {
		t.Fatal("incorrect overlap")
	}
	report := Report{Rounds: 2, Overlap: 1, Alone: got, Mixed: got, Embeddings: got}
	if report.finish() == nil || report.Valid {
		t.Fatal("accepted a non-overlapping round")
	}
	report.Overlap = 2
	report.Mixed.Rate = 0
	if report.finish() == nil || report.Valid {
		t.Fatal("reported a run with no measurable duration")
	}
}
