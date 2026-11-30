package memory_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestScopedTitleIDsResolveWithoutCrossProjectRead(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "titles.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := memory.NewService(memory.Config{Store: db.Observations()})
	save := func(agent, project, title string) string {
		t.Helper()
		got, err := svc.Save(ctx, memory.SaveInput{AgentID: agent, Project: project, Title: title, Content: title + " content", Type: memory.TypeContext})
		if err != nil {
			t.Fatal(err)
		}
		return got.Observation.ID
	}
	current := save("reader", "p", "current title")
	global := save("reader", "", "global title")
	other := save("reader", "other", "other title")
	foreign := save("other", "p", "foreign agent title")
	read := func(ids ...string) (*memory.GetManyResult, error) {
		return svc.GetMany(ctx, memory.GetManyInput{IDs: ids, Project: "p", AgentID: "reader"})
	}
	got, err := read(current, global, other, foreign)
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []memory.ReadStatus{memory.ReadOK, memory.ReadOK, memory.ReadUnavailable, memory.ReadUnavailable} {
		if got.Items[i].Status != want {
			t.Fatalf("item %d = %+v", i, got.Items[i])
		}
	}
	// The scoped resolver accepts a unique short prefix, returns the full
	// ID, and does not let an invisible project create ambiguity.
	for n := 1; n <= len(current); n++ {
		prefix := current[:n]
		matches := 0
		for _, id := range []string{current, global} {
			if strings.HasPrefix(id, prefix) {
				matches++
			}
		}
		if matches == 1 && n < 26 {
			got, err = read(prefix)
			if err != nil || len(got.Items) != 1 || got.Items[0].ID != current || got.Items[0].Status != memory.ReadOK {
				t.Fatalf("unique prefix %q: %+v %v", prefix, got, err)
			}
			break
		}
	}
	common := 0
	for common < len(current) && common < len(global) && current[common] == global[common] {
		common++
	}
	if common == 0 {
		t.Fatal("fixture IDs have no common short prefix")
	}
	if _, err := read(current[:common]); !errors.Is(err, memory.ErrAmbiguousReadID) {
		t.Fatalf("ambiguous prefix: %v", err)
	}
}
