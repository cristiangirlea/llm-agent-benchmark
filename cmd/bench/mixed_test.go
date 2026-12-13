package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMixedCommand(t *testing.T) {
	for _, fail := range []bool{false, true} {
		var out, diag bytes.Buffer
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if fail {
				http.Error(w, "private details", 500)
				return
			}
			time.Sleep(40 * time.Millisecond)
			switch r.URL.Path {
			case "/v1/chat/completions":
				io.WriteString(w, `{"model":"chat","choices":[{"message":{"content":"private details"}}],"usage":{"completion_tokens":8}}`)
			case "/v1/embeddings":
				io.WriteString(w, `{"model":"embed","data":[{"index":0,"embedding":[0.5]}]}`)
			default:
				t.Errorf("wrong endpoint %s", r.URL.Path)
			}
		}))
		args := []string{"--chat-url", s.URL + "/v1", "--chat-model", "chat", "--embed-url", s.URL + "/v1", "--embed-model", "embed", "--batch", "1", "--dimensions", "1", "--rounds", "1"}
		code := runMixed(t.Context(), args, &out, &diag)
		s.Close()
		var report struct {
			Valid    *bool               `json:"valid"`
			Overlap  int                 `json:"overlapping_rounds"`
			Baseline struct{ Units int } `json:"chat_alone_tokens"`
		}
		if strings.Contains(out.String()+diag.String(), "private details") {
			t.Fatal("exposed server body")
		}
		if err := json.Unmarshal(out.Bytes(), &report); err != nil || report.Valid == nil {
			t.Fatalf("missing JSON verdict: %v", err)
		}
		if fail {
			if code != 1 || *report.Valid || !strings.Contains(diag.String(), "chat warmup") {
				t.Errorf("failed run %d %s %s", code, out.String(), diag.String())
			}
		} else if code != 0 || !*report.Valid || report.Overlap != 1 || report.Baseline.Units != 8 || diag.Len() != 0 {
			t.Errorf("successful run %d %s %s", code, out.String(), diag.String())
		}
	}
}

func TestMixedFlags(t *testing.T) {
	for _, tc := range []struct {
		args []string
		code int
	}{
		{nil, 2}, {[]string{"--help"}, 0}, {[]string{"--batch", "bad"}, 2}, {[]string{"file.json"}, 2},
	} {
		var out, diag bytes.Buffer
		if code := runMixed(t.Context(), tc.args, &out, &diag); code != tc.code || out.Len() != 0 || diag.Len() == 0 {
			t.Errorf("args %v: got %d", tc.args, code)
		}
	}
}
