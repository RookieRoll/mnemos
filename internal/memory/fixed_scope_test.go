package memory_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func newFixedMemory(t *testing.T) (*memory.Service, *storage.DB) {
	t.Helper()
	db, err := storage.Open(context.Background(), filepath.Join(t.TempDir(), "memory-fixed.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return memory.NewService(memory.Config{Store: db.Observations()}), db
}

func seedFixedObservation(t *testing.T, svc *memory.Service, ctx context.Context, agent, project, title, content string, pinned bool) *memory.Observation {
	t.Helper()
	res, err := svc.Save(ctx, memory.SaveInput{
		Title: title, Content: content, Type: memory.TypePattern,
		AgentID: agent, Project: project, Importance: 7, Pinned: pinned,
	})
	if err != nil {
		t.Fatal(err)
	}
	return res.Observation
}

func TestFixedScopeStoredObservationOwnership(t *testing.T) {
	svc, db := newFixedMemory(t)
	bg := context.Background()
	p := access.WithFixedScope(bg, "agent-fixed", "proj")
	q := access.WithFixedScope(bg, "agent-fixed", "other")
	raw := db.Observations().(memory.UntrackedGetter)

	empty := seedFixedObservation(t, svc, bg, "agent-fixed", "", "EMPTY_SECRET", "empty secret body", false)
	foreignProject := seedFixedObservation(t, svc, bg, "agent-fixed", "other", "FOREIGN_PROJECT_SECRET", "foreign project body", false)
	foreignAgent := seedFixedObservation(t, svc, bg, "other", "proj", "FOREIGN_AGENT_SECRET", "foreign agent body", false)
	own := seedFixedObservation(t, svc, bg, "agent-fixed", "proj", "OWN_POSITIVE", "own positive body", false)

	omitted, err := svc.Save(p, memory.SaveInput{Title: "fixed omitted", Content: "fixed omitted body", Type: memory.TypePattern})
	if err != nil {
		t.Fatalf("request-side omitted save: %v", err)
	}
	if omitted.Observation.AgentID != "agent-fixed" || omitted.Observation.Project != "proj" {
		t.Fatalf("request-side fill agent=%q project=%q", omitted.Observation.AgentID, omitted.Observation.Project)
	}

	if _, err := svc.Get(p, own.ID); err != nil {
		t.Fatalf("own get: %v", err)
	}
	rejected := []string{empty.ID, foreignProject.ID, foreignAgent.ID}
	for _, id := range rejected {
		if _, err := svc.Get(p, id); !errors.Is(err, memory.ErrNotFound) {
			t.Fatalf("get %s err=%v", id, err)
		}
		if err := svc.Delete(p, id); !errors.Is(err, memory.ErrNotFound) {
			t.Fatalf("delete %s err=%v", id, err)
		}
		if _, err := svc.Pin(p, id, true); !errors.Is(err, memory.ErrNotFound) {
			t.Fatalf("pin %s err=%v", id, err)
		}
		if err := svc.Invalidate(p, id); !errors.Is(err, memory.ErrNotFound) {
			t.Fatalf("invalidate %s err=%v", id, err)
		}
		if err := svc.Promote(p, memory.PromoteInput{ID: id, ToTier: memory.TrustSkill, WhyBetter: "confirmed by synthetic test signal"}); !errors.Is(err, memory.ErrNotFound) {
			t.Fatalf("promote %s err=%v", id, err)
		}
	}
	for _, seed := range []*memory.Observation{empty, foreignProject, foreignAgent} {
		got, err := raw.GetUntracked(bg, seed.ID)
		if err != nil {
			t.Fatalf("raw get %s: %v", seed.ID, err)
		}
		if got.Title != seed.Title || got.Content != seed.Content || got.AccessCount != 0 || got.Pinned ||
			got.InvalidatedAt != nil || got.ValidUntil != nil || got.TrustTier != memory.TrustCurated {
			t.Fatalf("rejected operations changed row %s: %+v", seed.ID, got)
		}
	}

	many, err := svc.GetMany(p, memory.GetManyInput{IDs: []string{empty.ID, foreignProject.ID, foreignAgent.ID, own.ID}, Project: "proj"})
	if err != nil {
		t.Fatalf("get many: %v", err)
	}
	encoded, err := json.Marshal(many)
	if err != nil {
		t.Fatal(err)
	}
	payload := string(encoded)
	for _, secret := range []string{"EMPTY_SECRET", "FOREIGN_PROJECT_SECRET", "FOREIGN_AGENT_SECRET"} {
		if strings.Contains(payload, secret) {
			t.Fatalf("get many leaked %s: %s", secret, payload)
		}
	}
	statuses := map[string]string{}
	for _, item := range many.Items {
		statuses[item.ID] = string(item.Status)
	}
	if statuses[own.ID] != string(memory.ReadOK) {
		t.Fatalf("own get many status=%q", statuses[own.ID])
	}
	for _, id := range rejected {
		if statuses[id] != string(memory.ReadUnavailable) {
			t.Fatalf("rejected get many %s status=%q", id, statuses[id])
		}
	}

	if got, err := svc.Get(q, foreignProject.ID); err != nil || got.Content != foreignProject.Content {
		t.Fatalf("q own positive get=%+v err=%v", got, err)
	}
	if _, err := svc.Get(q, own.ID); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("q read p record err=%v", err)
	}
	if _, err := svc.Get(bg, empty.ID); err != nil {
		t.Fatalf("legacy get empty attribution: %v", err)
	}
	if _, err := svc.Pin(p, own.ID, true); err != nil {
		t.Fatalf("pin own positive: %v", err)
	}
	if got, err := raw.GetUntracked(bg, own.ID); err != nil || !got.Pinned {
		t.Fatalf("own pin not stored=%+v err=%v", got, err)
	}
	if err := svc.Delete(p, own.ID); err != nil {
		t.Fatalf("delete own positive: %v", err)
	}
	if _, err := raw.GetUntracked(bg, own.ID); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("own delete left row err=%v", err)
	}
}

func TestFixedScopeGlobalPinDisplayVsModify(t *testing.T) {
	svc, db := newFixedMemory(t)
	bg := context.Background()
	p := access.WithFixedScope(bg, "agent-fixed", "proj")
	q := access.WithFixedScope(bg, "agent-fixed", "other")
	raw := db.Observations().(memory.UntrackedGetter)

	global := seedFixedObservation(t, svc, bg, "agent-fixed", "", "GLOBAL_PIN_TITLE", "GLOBAL_PIN_BODY", true)
	pPin := seedFixedObservation(t, svc, bg, "agent-fixed", "proj", "PIN_P_TITLE", "PIN_P_BODY", true)
	qPin := seedFixedObservation(t, svc, bg, "agent-fixed", "other", "PIN_Q_TITLE", "PIN_Q_BODY", true)

	ids := func(rows []memory.Observation) map[string]bool {
		out := map[string]bool{}
		for _, row := range rows {
			out[row.ID] = true
		}
		return out
	}
	rowsP, err := db.Observations().ListPinned(bg, "agent-fixed", "proj", 50)
	if err != nil {
		t.Fatal(err)
	}
	seenP := ids(rowsP)
	if !seenP[global.ID] || !seenP[pPin.ID] || seenP[qPin.ID] {
		t.Fatalf("p displayed pinned=%v", seenP)
	}
	rowsQ, err := db.Observations().ListPinned(bg, "agent-fixed", "other", 50)
	if err != nil {
		t.Fatal(err)
	}
	seenQ := ids(rowsQ)
	if !seenQ[global.ID] || !seenQ[qPin.ID] || seenQ[pPin.ID] {
		t.Fatalf("q displayed pinned=%v", seenQ)
	}

	if _, err := svc.Get(p, global.ID); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("p read global pin by ID err=%v", err)
	}
	if err := svc.Delete(p, global.ID); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("p delete global pin err=%v", err)
	}
	if _, err := svc.Pin(p, global.ID, false); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("p unpin global err=%v", err)
	}
	if _, err := svc.Pin(p, qPin.ID, false); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("p unpin q pin err=%v", err)
	}
	if _, err := svc.Pin(q, global.ID, false); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("q unpin global err=%v", err)
	}
	for _, id := range []string{global.ID, qPin.ID} {
		got, err := raw.GetUntracked(bg, id)
		if err != nil || !got.Pinned || got.AccessCount != 0 {
			t.Fatalf("global/foreign pin changed %s: %+v err=%v", id, got, err)
		}
	}
	if _, err := svc.Pin(p, pPin.ID, false); err != nil {
		t.Fatalf("p unpin own pin: %v", err)
	}
	if got, err := raw.GetUntracked(bg, pPin.ID); err != nil || got.Pinned {
		t.Fatalf("own pin not cleared=%+v err=%v", got, err)
	}
}
