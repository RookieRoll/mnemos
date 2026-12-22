package memory

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRerank2CLabelledCorpusShape(t *testing.T) {
	path := filepath.Join("..", "storage", "testdata", "rerank_2c_corpus.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read labelled corpus: %v", err)
	}
	var corpus struct {
		Version   string `json:"version"`
		Documents []struct {
			ID         string `json:"id"`
			Title      string `json:"title"`
			Content    string `json:"content"`
			Importance int    `json:"importance"`
		} `json:"documents"`
		Queries []struct {
			ID       string   `json:"id"`
			Query    string   `json:"query"`
			Relevant []string `json:"relevant"`
			NoAnswer bool     `json:"no_answer"`
		} `json:"queries"`
	}
	if err := json.Unmarshal(data, &corpus); err != nil {
		t.Fatalf("decode labelled corpus: %v", err)
	}
	if corpus.Version != "2c-eval-v1" {
		t.Fatalf("corpus version=%q", corpus.Version)
	}
	docs := map[string]struct {
		Title string
	}{}
	for _, d := range corpus.Documents {
		if d.ID == "" || d.Title == "" || d.Content == "" || d.Importance <= 0 {
			t.Fatalf("invalid corpus document: %+v", d)
		}
		if _, duplicate := docs[d.ID]; duplicate {
			t.Fatalf("duplicate corpus document id %q", d.ID)
		}
		docs[d.ID] = struct{ Title string }{d.Title}
	}
	if len(docs) != 8 || len(corpus.Queries) != 5 {
		t.Fatalf("corpus shape docs=%d queries=%d", len(docs), len(corpus.Queries))
	}
	positive := 0
	for _, q := range corpus.Queries {
		if q.ID == "" || q.Query == "" {
			t.Fatalf("invalid corpus query: %+v", q)
		}
		if q.NoAnswer {
			if len(q.Relevant) != 0 {
				t.Fatalf("no-answer query %s has relevant ids", q.ID)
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
		if strings.ToLower(strings.TrimSpace(target.Title)) != strings.ToLower(strings.TrimSpace(q.Query)) {
			t.Fatalf("query %s target title %q is not an exact match for %q", q.ID, target.Title, q.Query)
		}
		if len([]rune(q.Query)) > rerankMaxQueryRunes || len(strings.Fields(q.Query)) > rerankMaxTerms {
			t.Fatalf("query %s exceeds 2C caps", q.ID)
		}
	}
	if positive != 4 {
		t.Fatalf("positive labelled queries=%d want 4", positive)
	}
}
