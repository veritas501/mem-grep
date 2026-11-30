package distill

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/veritas501/mem-grep/internal/util"
)

// The optional models of mgd, both served over HTTP by whatever the settings point at:
//
//   - an embedding model (OpenAI's /v1/embeddings shape) tells when two memories say the same,
//     which names alone do not: a pass merges such memories and, when the user said the same in
//     two projects, makes the memory global;
//   - a reranker (the /v1/rerank shape of Jina, TEI and others) orders memories by a task for
//     mgd recall.
//
// Without them mgd works as before; a model that cannot be reached is logged and skipped, never
// a reason to lose a memory.

// Embedder turns texts into vectors, one for each text.
type Embedder func(ctx context.Context, texts []string) ([][]float32, error)

// Reranker scores documents against a query: one score for each document, higher is closer.
type Reranker func(ctx context.Context, query string, documents []string) ([]float64, error)

var httpClient = &http.Client{Timeout: 2 * time.Minute}

// post sends a JSON request to an endpoint and decodes the JSON answer.
func post(ctx context.Context, e Endpoint, request, answer any) error {
	body, err := json.Marshal(request)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if key := e.Key(); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s: %s: %s", e.URL, resp.Status, util.Truncate(string(data), 200))
	}
	return json.Unmarshal(data, answer)
}

// HTTPEmbedder calls an embeddings endpoint; nil when none is configured.
func HTTPEmbedder(e Endpoint) Embedder {
	if !e.Configured() {
		return nil
	}
	return func(ctx context.Context, texts []string) ([][]float32, error) {
		var answer struct {
			Data []struct {
				Index     int       `json:"index"`
				Embedding []float32 `json:"embedding"`
			} `json:"data"`
		}
		if err := post(ctx, e, map[string]any{"model": e.Model, "input": texts}, &answer); err != nil {
			return nil, err
		}
		out := make([][]float32, len(texts))
		for _, d := range answer.Data {
			if d.Index >= 0 && d.Index < len(out) {
				out[d.Index] = d.Embedding
			}
		}
		for i, v := range out {
			if len(v) == 0 {
				return nil, fmt.Errorf("%s: no embedding for input %d", e.URL, i)
			}
		}
		return out, nil
	}
}

// HTTPReranker calls a rerank endpoint; nil when none is configured.
func HTTPReranker(e Endpoint) Reranker {
	if !e.Configured() {
		return nil
	}
	return func(ctx context.Context, query string, documents []string) ([]float64, error) {
		var answer struct {
			Results []struct {
				Index int     `json:"index"`
				Score float64 `json:"relevance_score"`
			} `json:"results"`
		}
		if err := post(ctx, e, map[string]any{"model": e.Model, "query": query, "documents": documents}, &answer); err != nil {
			return nil, err
		}
		if len(answer.Results) != len(documents) {
			return nil, fmt.Errorf("%s: %d scores for %d documents", e.URL, len(answer.Results), len(documents))
		}
		out := make([]float64, len(documents))
		for _, r := range answer.Results {
			if r.Index >= 0 && r.Index < len(out) {
				out[r.Index] = r.Score
			}
		}
		return out, nil
	}
}

// cosine is the cosine similarity of two vectors; 0 when they cannot be compared.
func cosine(a, b []float32) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / math.Sqrt(na*nb)
}

// embedText is what stands for a memory when memories are compared.
func embedText(m Memory) string { return m.Description + "\n" + m.Body }

// vectors keeps the embeddings of the store's memories on disk, so that a pass embeds only what
// is new: $MG_HOME/vectors/<id>.f32 holds the SHA-256 of the model and text it was made from,
// then the vector as little-endian float32.
type vectors struct {
	dir   string
	model string
	embed Embedder
}

func (v vectors) path(id string) string { return filepath.Join(v.dir, id+".f32") }

func (v vectors) sum(m Memory) [32]byte {
	return sha256.Sum256([]byte(v.model + "\x00" + embedText(m)))
}

// load reads a cached vector; ok is false when there is none for this text.
func (v vectors) load(m Memory) ([]float32, bool) {
	data, err := os.ReadFile(v.path(m.ID))
	sum := v.sum(m)
	if err != nil || len(data) < 32+4 || !bytes.Equal(data[:32], sum[:]) || (len(data)-32)%4 != 0 {
		return nil, false
	}
	out := make([]float32, (len(data)-32)/4)
	for i := range out {
		out[i] = math.Float32frombits(binary.LittleEndian.Uint32(data[32+4*i:]))
	}
	return out, true
}

func (v vectors) save(m Memory, vec []float32) {
	sum := v.sum(m)
	data := make([]byte, 32+4*len(vec))
	copy(data, sum[:])
	for i, f := range vec {
		binary.LittleEndian.PutUint32(data[32+4*i:], math.Float32bits(f))
	}
	_ = writeAtomic(v.path(m.ID), data)
}

func (v vectors) remove(id string) { _ = os.Remove(v.path(id)) }

// of returns the vectors of memories, embedding those not cached.
func (v vectors) of(ctx context.Context, ms []Memory) ([][]float32, error) {
	out := make([][]float32, len(ms))
	var missing []int
	var texts []string
	for i, m := range ms {
		if vec, ok := v.load(m); ok {
			out[i] = vec
		} else {
			missing = append(missing, i)
			texts = append(texts, embedText(m))
		}
	}
	const batch = 16
	for start := 0; start < len(missing); start += batch {
		end := min(start+batch, len(missing))
		vecs, err := v.embed(ctx, texts[start:end])
		if err != nil {
			return nil, err
		}
		for k, vec := range vecs {
			i := missing[start+k]
			out[i] = vec
			if ms[i].ID != "" {
				v.save(ms[i], vec)
			}
		}
	}
	return out, nil
}

// twin is what a new memory duplicates.
type twin struct {
	old Memory
	// promote: the user said the same in another project, so the memory belongs to every project.
	promote bool
	score   float64
}

// habit reports whether a memory is the user's own word about themselves or their way of working.
func habit(m Memory) bool { return (m.Type == "user" || m.Type == "feedback") && trusted(m) }

// findTwin looks among the store's memories for one that says what m says. In m's own project
// or among the global ones that is a duplicate; in another project it counts only when both are
// the user's habits, and then promotes. A memory of the same id is not a twin: merge handles it.
func (v vectors) findTwin(ctx context.Context, m Memory, known []Memory, threshold float64, now time.Time) (twin, bool, error) {
	var others []Memory
	for _, k := range known {
		if k.ID != m.ID && !(k.Unreviewed() && k.Expired(now)) {
			others = append(others, k)
		}
	}
	if len(others) == 0 {
		return twin{}, false, nil
	}
	vecs, err := v.of(ctx, append([]Memory{{Description: m.Description, Body: m.Body}}, others...))
	if err != nil {
		return twin{}, false, err
	}
	var best twin
	found := false
	for i, k := range others {
		score := cosine(vecs[0], vecs[i+1])
		if score < threshold {
			continue
		}
		t := twin{old: k, score: score}
		if k.Project != m.Project && k.Project != "" {
			if m.Project == "" || !habit(k) || !habit(m) {
				continue // similar facts of different projects are different facts
			}
			t.promote = true
		}
		// a duplicate in scope beats a promotion; among equals the closer one wins
		if !found || (best.promote && !t.promote) || (best.promote == t.promote && t.score > best.score) {
			best, found = t, true
		}
	}
	return best, found, nil
}
