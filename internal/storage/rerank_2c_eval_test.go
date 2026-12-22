package storage

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
)

// TestRerank2CDualBackendSwitchEvaluation is the reproducible SQLite/PostgreSQL
// switch comparison prepared for later dedicated acceptance. It is opt-in so
// ordinary pure-Go unit runs do not open a database:
//
//	MNEMOS_RERANK_EVAL=1 go test ./internal/storage -run TestRerank2CDualBackendSwitchEvaluation -v
//	MNEMOS_RERANK_EVAL=1 MNEMOS_PG_TEST_DSN=postgres://... go test ./internal/storage -run TestRerank2CDualBackendSwitchEvaluation -v
func TestRerank2CDualBackendSwitchEvaluation(t *testing.T) {
	if os.Getenv("MNEMOS_RERANK_EVAL") != "1" {
		t.Skip("set MNEMOS_RERANK_EVAL=1 (and MNEMOS_PG_TEST_DSN for PostgreSQL) to run the dual-backend rerank evaluation")
	}
	data, err := os.ReadFile("testdata/rerank_2c_corpus.json")
	if err != nil {
		t.Fatalf("read labelled corpus: %v", err)
	}
	var corpus struct {
		Version   string `json:"version"`
		Documents []struct {
			ID         string `json:"id"`
			Title      string `json:"title"`
			Content    string `json:"content"`
			Type       string `json:"type"`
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
	backend := newDualBackend(t)
	db := backend.open()
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	for _, doc := range corpus.Documents {
		o := &memory.Observation{
			ID: doc.ID, AgentID: "rerank-eval", Project: "rerank-eval", Title: doc.Title, Content: doc.Content,
			Type: memory.ObsType(doc.Type), Importance: doc.Importance, CreatedAt: now, ValidFrom: now,
			SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
		}
		if err := db.Observations().Insert(ctx, o); err != nil {
			t.Fatalf("insert %s: %v", doc.ID, err)
		}
	}
	offSvc := memory.NewService(memory.Config{Store: db.Observations(), Clock: func() time.Time { return now }})
	onSvc := memory.NewService(memory.Config{Store: db.Observations(), Clock: func() time.Time { return now }, RerankEnabled: true})

	type metrics struct {
		hit1, hit5, mrr5 float64
		positive         int
		noAnswerFP       int
	}
	evaluate := func(svc *memory.Service) metrics {
		var m metrics
		for _, q := range corpus.Queries {
			out, err := svc.SearchOutcome(ctx, memory.SearchInput{
				Query: q.Query, AgentID: "rerank-eval", Project: "rerank-eval", Limit: 5,
			})
			if err != nil {
				t.Fatalf("query %s: %v", q.ID, err)
			}
			if q.NoAnswer {
				if len(out.Results) != 0 {
					m.noAnswerFP++
				}
				continue
			}
			m.positive++
			rank := 0
			for i, r := range out.Results {
				relevant := false
				for _, id := range q.Relevant {
					if r.Observation.ID == id {
						relevant = true
						break
					}
				}
				if relevant {
					rank = i + 1
					break
				}
			}
			if rank == 1 {
				m.hit1++
			}
			if rank >= 1 && rank <= 5 {
				m.hit5++
				m.mrr5 += 1.0 / float64(rank)
			}
		}
		if m.positive > 0 {
			m.hit1 /= float64(m.positive)
			m.hit5 /= float64(m.positive)
			m.mrr5 /= float64(m.positive)
		}
		return m
	}
	off := evaluate(offSvc)
	on := evaluate(onSvc)
	t.Logf("RERANK_EVAL backend=%s version=%s positive=%d no_answer_queries=1 off_hit1=%.4f on_hit1=%.4f off_hit5=%.4f on_hit5=%.4f off_mrr5=%.4f on_mrr5=%.4f no_answer_off=%d no_answer_on=%d",
		backend.name(), corpus.Version, off.positive, off.hit1, on.hit1, off.hit5, on.hit5, off.mrr5, on.mrr5, off.noAnswerFP, on.noAnswerFP)
	if on.hit1 <= off.hit1 {
		t.Fatalf("target Hit@1 did not improve on %s: off=%.4f on=%.4f", backend.name(), off.hit1, on.hit1)
	}
	if on.hit5 < off.hit5 {
		t.Fatalf("Hit@5 dropped on %s: off=%.4f on=%.4f", backend.name(), off.hit5, on.hit5)
	}
	if on.noAnswerFP > off.noAnswerFP {
		t.Fatalf("no-answer false positives increased on %s: off=%d on=%d", backend.name(), off.noAnswerFP, on.noAnswerFP)
	}
}
