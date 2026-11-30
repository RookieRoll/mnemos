package prewarm_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/polyxmedia/mnemos/internal/delivery"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/prewarm"
)

type failedDecisionStore struct{}

func (failedDecisionStore) RecordDecision(context.Context, delivery.Decision) error {
	return errors.New("writer failed")
}

func TestDeliveryDecisionMatchesFinalBudgetedContext(t *testing.T) {
	_, mem, _, _, db := newFixture(t)
	ctx := context.Background()
	first, err := mem.Save(ctx, memory.SaveInput{Project: "p", Title: "short rule", Content: "short body", Type: memory.TypeContext, Importance: 9})
	if err != nil {
		t.Fatal(err)
	}
	second, err := mem.Save(ctx, memory.SaveInput{Project: "p", Title: strings.Repeat("large title ", 100), Content: "large body", Type: memory.TypeContext, Importance: 8})
	if err != nil {
		t.Fatal(err)
	}
	makeService := func(recorder *delivery.Recorder) *prewarm.Service {
		return prewarm.NewService(prewarm.Config{Observations: db.Observations(), Sessions: db.Sessions(), Skills: db.Skills(), Touches: db.Touches(), Decisions: recorder})
	}
	req := prewarm.Request{Mode: prewarm.ModeSessionStart, Index: true, AgentID: "default", Project: "p", MaxTokens: 85}
	block, err := makeService(delivery.NewRecorder(db.Deliveries(), nil)).Build(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	var candidates, displayed string
	var count, chars, confirmed int
	var channel string
	if err := db.SQL().QueryRow(`SELECT channel,candidate_count,candidate_ids,displayed_ids,chars,host_confirmed FROM delivery_events`).Scan(&channel, &count, &candidates, &displayed, &chars, &confirmed); err != nil {
		t.Fatal(err)
	}
	var candidateIDs, displayedIDs []string
	if err := json.Unmarshal([]byte(candidates), &candidateIDs); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(displayed), &displayedIDs); err != nil {
		t.Fatal(err)
	}
	if channel != "prewarm" || count != 2 || chars != utf8.RuneCountInString(block.Text) || confirmed != 0 {
		t.Fatalf("decision metadata: channel=%s count=%d chars=%d confirmed=%d", channel, count, chars, confirmed)
	}
	if !reflect.DeepEqual(candidateIDs, []string{first.Observation.ID, second.Observation.ID}) || !reflect.DeepEqual(displayedIDs, []string{first.Observation.ID}) {
		t.Fatalf("candidates=%v displayed=%v text=%s", candidateIDs, displayedIDs, block.Text)
	}
	if len(block.Surfaced) != 0 {
		t.Fatalf("title counted as body: %+v", block.Surfaced)
	}

	without, err := makeService(delivery.NewRecorder(failedDecisionStore{}, nil)).Build(ctx, req)
	if err != nil || without.Text != block.Text || !reflect.DeepEqual(without.DisplayedIDs, block.DisplayedIDs) {
		t.Fatalf("event failure affected context: %+v %v", without, err)
	}
}
