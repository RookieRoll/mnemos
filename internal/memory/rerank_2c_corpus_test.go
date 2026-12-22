package memory

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type rerank2CCorpusDoc struct {
	ID         string    `json:"id"`
	Title      string    `json:"title"`
	Content    string    `json:"content"`
	Type       string    `json:"type"`
	Importance int       `json:"importance"`
	TrustTier  string    `json:"trust_tier"`
	Embedding  []float32 `json:"embedding"`
}

type rerank2CCorpusQuery struct {
	ID        string    `json:"id"`
	Query     string    `json:"query"`
	Relevant  []string  `json:"relevant"`
	NoAnswer  bool      `json:"no_answer"`
	Kind      string    `json:"kind"`
	Embedding []float32 `json:"embedding"`
}

type rerank2CCorpusData struct {
	Version        string                `json:"version"`
	Description    string                `json:"description"`
	EmbeddingModel string                `json:"embedding_model"`
	Documents      []rerank2CCorpusDoc   `json:"documents"`
	Queries        []rerank2CCorpusQuery `json:"queries"`
}

func loadRerank2CCorpusForTest(t *testing.T) rerank2CCorpusData {
	t.Helper()
	path := filepath.Join("..", "storage", "testdata", "rerank_2c_corpus.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read labelled corpus: %v", err)
	}
	var corpus rerank2CCorpusData
	if err := json.Unmarshal(data, &corpus); err != nil {
		t.Fatalf("decode labelled corpus: %v", err)
	}
	return corpus
}

func TestRerank2CLabelledCorpusShape(t *testing.T) {
	corpus := loadRerank2CCorpusForTest(t)
	if corpus.Version != "2c-eval-v2" {
		t.Fatalf("corpus version=%q", corpus.Version)
	}
	if corpus.EmbeddingModel != "rerank-2c-synthetic-quality-v1" {
		t.Fatalf("embedding model=%q", corpus.EmbeddingModel)
	}
	if !strings.Contains(strings.ToLower(corpus.Description), "synthetic") ||
		!strings.Contains(strings.ToLower(corpus.Description), "not production") {
		t.Fatalf("synthetic fixture limitation missing from description: %q", corpus.Description)
	}
	docs := map[string]rerank2CCorpusDoc{}
	for _, d := range corpus.Documents {
		if d.ID == "" || d.Title == "" || d.Content == "" || d.Importance <= 0 {
			t.Fatalf("invalid corpus document: %+v", d)
		}
		if _, duplicate := docs[d.ID]; duplicate {
			t.Fatalf("duplicate corpus document id %q", d.ID)
		}
		if d.TrustTier != "" && d.TrustTier != "curated" && d.TrustTier != "raw" {
			t.Fatalf("document %s unknown trust_tier %q", d.ID, d.TrustTier)
		}
		if len(d.Embedding) != 0 && len(d.Embedding) != 4 {
			t.Fatalf("document %s embedding len=%d want 4", d.ID, len(d.Embedding))
		}
		docs[d.ID] = d
	}
	if len(docs) != 21 {
		t.Fatalf("corpus docs=%d want 21", len(docs))
	}
	if len(corpus.Queries) != 12 {
		t.Fatalf("corpus queries=%d want 12", len(corpus.Queries))
	}

	kinds := map[string]int{}
	positive := 0
	negative := 0
	hybrid := 0
	distinctDocVectors := map[string]bool{}
	for _, d := range corpus.Documents {
		if len(d.Embedding) > 0 {
			distinctDocVectors[vectorKey(d.Embedding)] = true
		}
	}
	if len(distinctDocVectors) < 4 {
		t.Fatalf("need distinguishable synthetic vectors, got %d distinct", len(distinctDocVectors))
	}
	seenQuery := map[string]bool{}
	for _, q := range corpus.Queries {
		if q.ID == "" || q.Query == "" || q.Kind == "" {
			t.Fatalf("invalid corpus query: %+v", q)
		}
		if seenQuery[q.ID] {
			t.Fatalf("duplicate corpus query id %q", q.ID)
		}
		seenQuery[q.ID] = true
		kinds[q.Kind]++
		if q.NoAnswer {
			negative++
			if len(q.Relevant) != 0 {
				t.Fatalf("no-answer query %s has relevant ids", q.ID)
			}
			if len(q.Embedding) != 0 {
				t.Fatalf("negative query %s must not carry hybrid embedding", q.ID)
			}
			continue
		}
		positive++
		if len(q.Relevant) != 1 {
			t.Fatalf("query %s relevant=%v want single target", q.ID, q.Relevant)
		}
		target, ok := docs[q.Relevant[0]]
		if !ok {
			t.Fatalf("query %s references missing doc %q", q.ID, q.Relevant[0])
		}
		exact := strings.ToLower(strings.TrimSpace(target.Title)) == strings.ToLower(strings.TrimSpace(q.Query))
		if (q.Kind == "exact" || q.Kind == "hybrid") && !exact {
			t.Fatalf("exact/hybrid query %s target title %q is not exact for %q", q.ID, target.Title, q.Query)
		}
		if q.Kind != "exact" && q.Kind != "hybrid" && exact {
			t.Fatalf("non-exact query %s target title must differ from query: %q", q.ID, q.Query)
		}
		if len([]rune(q.Query)) > rerankMaxQueryRunes || len(strings.Fields(q.Query)) > rerankMaxTerms {
			t.Fatalf("query %s exceeds 2C caps", q.ID)
		}
		if q.Kind == "hybrid" {
			hybrid++
			if len(q.Embedding) != 4 {
				t.Fatalf("hybrid query %s embedding len=%d want 4", q.ID, len(q.Embedding))
			}
			if len(target.Embedding) != 4 {
				t.Fatalf("hybrid query %s target missing embedding", q.ID)
			}
			if reflect.DeepEqual(target.Embedding, q.Embedding) {
				t.Fatalf("hybrid query %s target vector must differ from query vector", q.ID)
			}
			foundDistractorVector := false
			for id, d := range docs {
				if id != target.ID && reflect.DeepEqual(d.Embedding, q.Embedding) {
					foundDistractorVector = true
					break
				}
			}
			if !foundDistractorVector {
				t.Fatalf("hybrid query %s needs a distinguishable distractor vector equal to the query vector", q.ID)
			}
		} else if len(q.Embedding) != 0 {
			t.Fatalf("non-hybrid query %s carries embedding", q.ID)
		}
	}
	for _, kind := range []string{"exact", "nonexact", "coverage", "distance", "long", "hybrid", "negative"} {
		if kinds[kind] == 0 {
			t.Fatalf("missing corpus kind %q", kind)
		}
	}
	if positive != 10 || negative != 2 || hybrid != 2 {
		t.Fatalf("corpus positive=%d negative=%d hybrid=%d want 10/2/2", positive, negative, hybrid)
	}
	longTarget := docs["doc-long-target"]
	longDistractor := docs["doc-long-distractor"]
	if len([]rune(longTarget.Content)) <= rerankMaxContentRunes || len([]rune(longDistractor.Content)) <= rerankMaxContentRunes {
		t.Fatalf("long samples must exceed content cap: target=%d distractor=%d", len([]rune(longTarget.Content)), len([]rune(longDistractor.Content)))
	}
	rawDoc := docs["doc-neg-raw"]
	if rawDoc.TrustTier != "raw" || strings.ToLower(strings.TrimSpace(rawDoc.Title)) != "discarded raw exact title" {
		t.Fatalf("raw negative fixture malformed: %+v", rawDoc)
	}
}

func vectorKey(v []float32) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// TestRerank2CCorpusTargetsWinAfterRerank checks the labelled fixture itself
// offline: for each positive sample, put its target behind a competing result
// with a higher base score and confirm the bounded reranker promotes the target.
func TestRerank2CCorpusTargetsWinAfterRerank(t *testing.T) {
	corpus := loadRerank2CCorpusForTest(t)
	docs := map[string]rerank2CCorpusDoc{}
	for _, d := range corpus.Documents {
		docs[d.ID] = d
	}
	for _, q := range corpus.Queries {
		if q.NoAnswer {
			continue
		}
		target := docs[q.Relevant[0]]
		terms := strings.Fields(strings.ToLower(q.Query))
		var competitor rerank2CCorpusDoc
		bestOverlap := -1
		for _, d := range corpus.Documents {
			if d.ID == target.ID {
				continue
			}
			text := strings.ToLower(d.Title + " " + d.Content)
			overlap := 0
			for _, term := range terms {
				if strings.Contains(text, term) {
					overlap++
				}
			}
			if overlap > bestOverlap {
				bestOverlap = overlap
				competitor = d
			}
		}
		if competitor.ID == "" {
			t.Fatalf("query %s has no competitor fixture", q.ID)
		}
		results := []SearchResult{
			rrResult(competitor.ID, competitor.Title, competitor.Content, 100),
			rrResult(target.ID, target.Title, target.Content, 1),
		}
		if ok := applyRerankWindow(q.Query, results, computeRerankPlan, rerankWorkBudget); !ok {
			t.Fatalf("query %s rerank failed", q.ID)
		}
		if results[0].Observation.ID != target.ID {
			t.Fatalf("query %s kind=%s target %s did not win over %s (order=%v)", q.ID, q.Kind, target.ID, competitor.ID, rrIDs(results))
		}
	}
}
