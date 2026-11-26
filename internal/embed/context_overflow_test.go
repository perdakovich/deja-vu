package embed

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestEmbedSplitsBatchAndHalvesSingleItemOnContextSize400(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		for _, txt := range req.Input {
			if utf8.RuneCountInString(txt) > 300 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":{"code":400,"message":"request (1046 tokens) exceeds the available context size (1024 tokens)","type":"exceed_context_size_error","n_ctx":1024}}`))
				return
			}
		}
		type item struct {
			Embedding []float32 `json:"embedding"`
		}
		data := make([]item, len(req.Input))
		for i, txt := range req.Input {
			if !strings.HasPrefix(txt, "Document: ") {
				t.Errorf("prefix lost during context shrink: %q", txt)
			}
			data[i] = item{Embedding: []float32{float32(len(txt)), 1, 0, 0}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	defer srv.Close()

	c := &Client{
		URL:           srv.URL,
		Model:         "omni-small-retrieval",
		PassagePrefix: "Document: ",
		QueryPrefix:   "Query: ",
		HTTP:          srv.Client(),
	}
	inputs := []string{
		"Document: short passage one",
		"Document: " + strings.Repeat("dense_token:", 120), // > 300 runes -> triggers split & halving
		"Document: short passage three",
	}
	vecs, err := c.Embed(context.Background(), inputs)
	if err != nil {
		t.Fatalf("Embed failed on context overflow batch: %v", err)
	}
	if len(vecs) != 3 {
		t.Fatalf("got %d vectors, want 3", len(vecs))
	}
	// Item 0 and 2 must NOT be truncated when item 1 overflows.
	if got, want := int(vecs[0][0]), len(inputs[0]); got != want {
		t.Fatalf("item 0 length = %d, want untouched %d", got, want)
	}
	if got, want := int(vecs[2][0]), len(inputs[2]); got != want {
		t.Fatalf("item 2 length = %d, want untouched %d", got, want)
	}
	if got := int(vecs[1][0]); got <= len("Document: ") || got > 300 {
		t.Fatalf("item 1 shrunk length = %d, want in (10, 300]", got)
	}
}
