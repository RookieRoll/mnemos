package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/polyxmedia/mnemos/internal/memory"
)

func TestPromptDecisionMatchesRenderedOutput(t *testing.T) {
	root := t.TempDir()
	cwd := filepath.Join(root, "delivery")
	project := projectFromHook(hookInput{CWD: cwd})
	_, ctx := selectedConfig(t, "[storage]\npath = \""+filepath.ToSlash(filepath.Join(root, "delivery.db"))+"\"\n")
	d, err := loadDeps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 25; i++ {
		title := fmt.Sprintf("unrelated build record %d", i)
		if i == 0 {
			title = "greenhouse permit rule"
		}
		if _, err := d.mem.Save(ctx, memory.SaveInput{Project: project, Title: title, Content: title + " details", Type: memory.TypeConvention, Importance: 10}); err != nil {
			t.Fatal(err)
		}
	}
	d.close()
	result := collectUserPrompt(ctx, hookInput{CWD: cwd, Prompt: "greenhouse permit rule"})
	if result.MemoryBlock == "" {
		t.Fatalf("fixture did not produce prompt memory: %+v", result)
	}
	d, err = loadDeps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	var candidates, displayed, channel string
	var chars, count, confirmed int
	if err := d.db.SQL().QueryRow(`SELECT channel,candidate_count,candidate_ids,displayed_ids,chars,host_confirmed FROM delivery_events WHERE channel='prompt_hook' ORDER BY created_at DESC LIMIT 1`).Scan(&channel, &count, &candidates, &displayed, &chars, &confirmed); err != nil {
		t.Fatal(err)
	}
	var candidateIDs, displayedIDs []string
	if err := json.Unmarshal([]byte(candidates), &candidateIDs); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(displayed), &displayedIDs); err != nil {
		t.Fatal(err)
	}
	if channel != "prompt_hook" || count != len(candidateIDs) || chars != utf8.RuneCountInString(result.context()) || confirmed != 0 {
		t.Fatalf("event metadata count=%d chars=%d confirmed=%d result=%q", count, chars, confirmed, result.context())
	}
	for _, id := range displayedIDs {
		if !strings.Contains(result.context(), "greenhouse") {
			t.Fatalf("display ID %s has no visible memory block: %q", id, result.context())
		}
	}
}

func TestPreToolDecisionMatchesRenderedOutput(t *testing.T) {
	root := t.TempDir()
	cwd := filepath.Join(root, "delivery")
	project := projectFromHook(hookInput{CWD: cwd})
	_, ctx := selectedConfig(t, "[storage]\npath = \""+filepath.ToSlash(filepath.Join(root, "pretool.db"))+"\"\n")
	d, err := loadDeps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 25; i++ {
		title := fmt.Sprintf("unrelated build record %d", i)
		if i == 0 {
			title = "greenhouse permit migration"
		}
		if _, err := d.mem.Save(ctx, memory.SaveInput{Project: project, Title: title, Content: title + " details", Type: memory.TypeConvention, Importance: 10}); err != nil {
			t.Fatal(err)
		}
	}
	d.close()
	result := collectPreToolMemory(ctx, hookInput{CWD: cwd, ToolInput: map[string]any{"file_path": "src/greenhouse/permit_migration.go"}})
	if len(result.Hits) == 0 {
		t.Fatal("fixture did not produce pre-tool memory")
	}
	d, err = loadDeps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	var displayed string
	var chars, count int
	if err := d.db.SQL().QueryRow(`SELECT candidate_count,displayed_ids,chars FROM delivery_events WHERE channel='pre_tool' ORDER BY created_at DESC LIMIT 1`).Scan(&count, &displayed, &chars); err != nil {
		t.Fatal(err)
	}
	var ids []string
	if err := json.Unmarshal([]byte(displayed), &ids); err != nil {
		t.Fatal(err)
	}
	if count < len(ids) || len(ids) != len(result.Hits) || chars != utf8.RuneCountInString(formatPreToolMemory(result)) {
		t.Fatalf("pre-tool event count=%d ids=%v chars=%d output=%q", count, ids, chars, formatPreToolMemory(result))
	}
}
