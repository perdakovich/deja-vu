// Package embed computes and stores embedding vectors for index records and
// reranks search hits by them.
package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"time"
)

// Client talks to an embedding endpoint.
type Client struct {
	URL    string
	Model  string
	apiKey string
	HTTP   *http.Client
	// QueryPrefix and PassagePrefix go in front of a search query and of an
	// indexed record. Retrieval models of the e5 family are trained on
	// "query: " and "passage: " and answer worse without them; both are empty
	// unless DEJA_EMBED_QUERY_PREFIX / DEJA_EMBED_PASSAGE_PREFIX say otherwise,
	// so an endpoint that wants none sees the text as before.
	QueryPrefix   string
	PassagePrefix string
	// queryPrefixSet records that DEJA_EMBED_QUERY_PREFIX was set, even to
	// nothing: a prefix someone chose is never second-guessed.
	queryPrefixSet bool
	sendInputType  bool
	asyncBatch     *bool
	// VerifyCanary forces a live 1-vector canary cosine check on incremental
	// EmbedIndex runs even for small/toy vector dimensions (< 128).
	VerifyCanary bool
}

// autoQueryPrefix is what goes in front of a query embedded against vectors
// made with a "Document: " passage prefix. Models trained on that pair
// (jina-embeddings-v5, the omni retrieval family) were embedded with the
// passage half — the sidecar's model name says so — and a query sent without
// the matching half lands in the passage space and ranks by accident.
const autoQueryPrefix = "Query: "

func (c *Client) queryPrefixForModel(storedModel string) string {
	if c.QueryPrefix != "" || c.queryPrefixSet {
		return c.QueryPrefix
	}
	if _, set := os.LookupEnv("DEJA_EMBED_QUERY_PREFIX"); set {
		return c.QueryPrefix
	}
	if strings.HasSuffix(storedModel, "Document: ") || strings.HasSuffix(strings.TrimRight(storedModel, " "), "Document:") {
		return autoQueryPrefix
	}
	return c.QueryPrefix
}

// queryPrefixFor is the query prefix to use against s: the configured one,
// or "Query: " when none was configured and s was made with "Document: ".
func (c *Client) queryPrefixFor(s Sidecar) string {
	return c.queryPrefixForModel(s.Model)
}

func (c *Client) embedQueryForModel(ctx context.Context, storedModel, query string) ([]float32, error) {
	if p := c.queryPrefixForModel(storedModel); p != c.QueryPrefix {
		paired := *c
		paired.QueryPrefix = p
		return paired.EmbedQuery(ctx, query)
	}
	return c.EmbedQuery(ctx, query)
}

// embedQueryFor embeds a query for comparison against s's vectors, with the
// query prefix that pairs with the passage prefix they were made with.
func (c *Client) embedQueryFor(ctx context.Context, s Sidecar, query string) ([]float32, error) {
	return c.embedQueryForModel(ctx, s.Model, query)
}

func (c *Client) embedQueryForMmap(ctx context.Context, m *MmapSidecar, query string) ([]float32, error) {
	return c.embedQueryForModel(ctx, m.Model(), query)
}

// Made reports whether the vectors of s came from this client's model and
// passage prefix. Another model's vectors live in another space, and e5 vectors
// made with "passage: " compared with a query embedded without its "query: "
// counterpart rank by accident; either way the scores look valid and are not.
// A sidecar that names no model predates the field and is taken as it is.
func (c *Client) Made(s Sidecar) bool {
	return s.Model == "" || s.Model == c.storedModel()
}

// MadeMmap reports whether the mmap-backed sidecar m came from this client's
// model and passage prefix.
func (c *Client) MadeMmap(m *MmapSidecar) bool {
	if m == nil {
		return true
	}
	model := m.Model()
	return model == "" || model == c.storedModel()
}

func (c *Client) madeNoteFor(gotModel string) string {
	if !saidModelMismatch.CompareAndSwap(false, true) {
		return ""
	}
	return fmt.Sprintf("deja: the vector sidecar was made with %q, the embedder is set to %q — semantic search is off until `deja embed` runs with the same model and DEJA_EMBED_PASSAGE_PREFIX\n", gotModel, c.storedModel())
}

// MadeNote names the mismatch Made found, once per process.
func (c *Client) MadeNote(s Sidecar) string {
	return c.madeNoteFor(s.Model)
}

// MadeNoteMmap names the mismatch MadeMmap found, once per process.
func (c *Client) MadeNoteMmap(m *MmapSidecar) string {
	if m == nil {
		return ""
	}
	return c.madeNoteFor(m.Model())
}

var saidModelMismatch atomic.Bool

// storedModel is the name a sidecar is filed under: the model, plus the
// passage prefix when there is one. Vectors made with another prefix are not
// the same vectors, and this is what makes a changed prefix embed again.
func (c *Client) storedModel() string {
	if c.PassagePrefix == "" {
		return c.Model
	}
	return c.Model + "|" + c.PassagePrefix
}

var probeURLs = []string{"http://localhost:11434/api/embed", "http://localhost:1234/v1/embeddings"}

// Disabled reports whether semantic search and embedding are explicitly turned
// off via DEJA_EMBED=off.
func Disabled() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("DEJA_EMBED")), "off")
}

// Off reports whether the localhost embedding probe is switched off for this
// process. The probe below reaches localhost, so without a way to say no, a
// machine running a local model answers differently from one that is not — a
// test suite that asserts "no endpoint" goes red on a developer's machine and
// stays green on CI, which is the worst way round for a contributor to meet it.
func Off() bool {
	return os.Getenv("DEJA_EMBED_OFF") == "1" || Disabled()
}

// AsyncBatchEnabled reports whether DEJA_EMBED_ASYNC_BATCH enables OpenAI-compatible
// async Batch API indexing for this process.
func AsyncBatchEnabled() bool {
	v := strings.TrimSpace(os.Getenv("DEJA_EMBED_ASYNC_BATCH"))
	return v == "1" || strings.EqualFold(v, "true") || strings.EqualFold(v, "yes")
}

// AsyncBatch reports whether index embedding uses async Batch API endpoints.
// Query embedding always remains synchronous.
func (c *Client) AsyncBatch() bool {
	if c != nil && c.asyncBatch != nil {
		return *c.asyncBatch
	}
	return AsyncBatchEnabled()
}

// New builds a client from the DEJA_EMBED_* environment.
func New() (*Client, error) {
	return NewContext(context.Background())
}

// NewContext builds a client from the DEJA_EMBED_* environment, bounding any
// localhost probe by ctx.
func NewContext(ctx context.Context) (*Client, error) {
	if Disabled() {
		return nil, errNoEmbedEndpoint
	}
	model := os.Getenv("DEJA_EMBED_MODEL")
	if model == "" {
		model = "nomic-embed-text"
	}
	// "off" is how a caller says there is no endpoint and none is to be looked
	// for, the same thing DEJA_EMBED_OFF=1 says. Without it the probe below
	// reaches whatever is listening on this machine, so a developer running
	// Ollama got a different answer out of `deja doctor` — and out of the
	// tests — than a machine with nothing wired. Any other configured endpoint
	// wins over the switch: saying where to embed is asking for it.
	qPrefix, qSet := os.LookupEnv("DEJA_EMBED_QUERY_PREFIX")
	pPrefix, pSet := os.LookupEnv("DEJA_EMBED_PASSAGE_PREFIX")
	if !qSet && !pSet {
		qPrefix, pPrefix = defaultModelPrefixes(model)
	}
	if endpoint := os.Getenv("DEJA_EMBED_URL"); strings.EqualFold(strings.TrimSpace(endpoint), "off") {
		return nil, errNoEmbedEndpoint
	} else if endpoint != "" {
		return &Client{URL: endpoint, Model: model, apiKey: embedAPIKey(endpoint), HTTP: &http.Client{Timeout: 120 * time.Second}, QueryPrefix: qPrefix, queryPrefixSet: qSet, PassagePrefix: pPrefix}, nil
	}
	if Off() {
		return nil, errors.New("embedding is off (DEJA_EMBED_OFF=1)")
	}
	for _, endpoint := range probeURLs {
		c := &Client{URL: endpoint, Model: model, HTTP: &http.Client{Timeout: 120 * time.Second}, QueryPrefix: qPrefix, queryPrefixSet: qSet, PassagePrefix: pPrefix}
		if err := c.probe(ctx); err == nil {
			return c, nil
		}
	}
	return nil, errNoEmbedEndpoint
}

// defaultModelPrefixes supplies canonical asymmetric retrieval prefixes for
// known dual-prefix model families when the user has not explicitly configured
// DEJA_EMBED_QUERY_PREFIX or DEJA_EMBED_PASSAGE_PREFIX.
func defaultModelPrefixes(model string) (queryPrefix, passagePrefix string) {
	low := strings.ToLower(strings.TrimSpace(model))
	if strings.Contains(low, "omni-small-retrieval") || strings.Contains(low, "omni-embed") || strings.Contains(low, "jina-embeddings-v5") {
		return "Query: ", "Document: "
	}
	return "", ""
}

// errNoEmbedEndpoint is what every "nothing to embed with" path returns, so a
// caller can tell it from a transport failure.
var errNoEmbedEndpoint = errors.New("embedding endpoint unavailable (set DEJA_EMBED_URL)")

// Embed returns one vector per text.
func (c *Client) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	return c.embed(ctx, texts, "passage")
}

// wantsInputType reports whether the endpoint or model expects an "input_type"
// parameter ("passage" when indexing, "query" when searching), as NVIDIA NIM
// and asymmetric Nemotron / NV-Embed models do (#5950).
func wantsInputType(endpoint, model string) bool {
	u, m := strings.ToLower(endpoint), strings.ToLower(model)
	return strings.Contains(u, "integrate.api.nvidia.com") ||
		strings.HasPrefix(m, "nvidia/") ||
		strings.Contains(m, "nemotron") ||
		strings.Contains(m, "nv-embed")
}

func (c *Client) embed(ctx context.Context, texts []string, inputType string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	if inputType == "" {
		inputType = "passage"
	}
	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 120 * time.Second}
	}
	withInputType := c.sendInputType || wantsInputType(c.URL, c.Model)
	result, status, detail, err := c.doEmbed(ctx, httpClient, texts, inputType, withInputType)
	if err != nil && status == http.StatusBadRequest && !withInputType && strings.Contains(strings.ToLower(detail), "input_type") {
		c.sendInputType = true
		result, status, detail, err = c.doEmbed(ctx, httpClient, texts, inputType, true)
		withInputType = true
	}
	if err != nil && (status == http.StatusBadRequest || status == http.StatusRequestEntityTooLarge) && isContextLengthError(detail) {
		if len(texts) > 1 {
			mid := len(texts) / 2
			left, lerr := c.embed(ctx, texts[:mid], inputType)
			if lerr != nil {
				return nil, lerr
			}
			right, rerr := c.embed(ctx, texts[mid:], inputType)
			if rerr != nil {
				return nil, rerr
			}
			return append(left, right...), nil
		}
		cur := texts[0]
		for range 5 {
			next, ok := shrinkForContextLimit(cur, c.PassagePrefix, c.QueryPrefix)
			if !ok {
				break
			}
			cur = next
			res, st, det, rerr := c.doEmbed(ctx, httpClient, []string{cur}, inputType, withInputType)
			if rerr == nil {
				return res, nil
			}
			if (st != http.StatusBadRequest && st != http.StatusRequestEntityTooLarge) || !isContextLengthError(det) {
				return nil, rerr
			}
		}
	}
	return result, err
}

func isContextLengthError(detail string) bool {
	low := strings.ToLower(detail)
	for _, needle := range []string{
		"exceed_context_size",
		"context size",
		"context length",
		"maximum context",
		"too many tokens",
		"input length",
		"token limit",
		"n_ctx",
	} {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return false
}

func shrinkForContextLimit(s, passagePrefix, queryPrefix string) (string, bool) {
	prefix := ""
	switch {
	case passagePrefix != "" && strings.HasPrefix(s, passagePrefix):
		prefix = passagePrefix
	case queryPrefix != "" && strings.HasPrefix(s, queryPrefix):
		prefix = queryPrefix
	}
	body := []rune(s[len(prefix):])
	if len(body) <= 64 {
		return "", false
	}
	half := max(64, len(body)/2)
	return prefix + string(body[:half]), true
}

func (c *Client) doEmbed(ctx context.Context, httpClient *http.Client, texts []string, inputType string, withInputType bool) ([][]float32, int, string, error) {
	payload := map[string]any{"model": c.Model, "input": texts}
	if withInputType {
		payload["input_type"] = inputType
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, 0, "", fmt.Errorf("encode embedding request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL, bytes.NewReader(body))
	if err != nil {
		return nil, 0, "", fmt.Errorf("create embedding request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, 0, "", fmt.Errorf("embedding request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// The body says why: Ollama answers a batch holding one empty input
		// with 400 and {"error":"empty content"}, and the status alone sent
		// people hunting (#4975).
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		d := strings.TrimSpace(string(detail))
		if c.apiKey != "" {
			// An endpoint that echoes the request must not hand the key back.
			d = strings.ReplaceAll(d, c.apiKey, "<redacted>")
		}
		if d != "" {
			return nil, resp.StatusCode, d, fmt.Errorf("embedding endpoint returned %s: %s", resp.Status, d)
		}
		return nil, resp.StatusCode, "", fmt.Errorf("embedding endpoint returned %s", resp.Status)
	}
	var out struct {
		Embeddings [][]float32 `json:"embeddings"`
		Data       []struct {
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, resp.StatusCode, "", fmt.Errorf("decode embedding response: %w", err)
	}
	result := out.Embeddings
	if len(result) == 0 {
		result = make([][]float32, len(out.Data))
		for i := range out.Data {
			result[i] = out.Data[i].Embedding
		}
	}
	if len(result) != len(texts) {
		return nil, resp.StatusCode, "", fmt.Errorf("embedding endpoint returned %d vectors for %d texts", len(result), len(texts))
	}
	return result, resp.StatusCode, "", nil
}

func embedAPIKey(endpoint string) string {
	if key := os.Getenv("DEJA_EMBED_KEY"); key != "" {
		return key
	}
	parsed, err := url.Parse(endpoint)
	if err == nil && strings.EqualFold(parsed.Scheme, "https") && strings.EqualFold(parsed.Hostname(), "api.openai.com") {
		return os.Getenv("OPENAI_API_KEY")
	}
	return ""
}

func (c *Client) probe(ctx context.Context) error {
	probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	v, err := c.Embed(probeCtx, []string{"deja probe"})
	if err != nil || len(v) != 1 || len(v[0]) == 0 {
		if err != nil {
			return err
		}
		return errors.New("empty embedding response")
	}
	return nil
}
