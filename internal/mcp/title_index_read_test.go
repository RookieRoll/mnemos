package mcp_test

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestCoreGetManyOpensScopedTitleHandles(t *testing.T) {
	h := newHarness(t)
	defer h.close()
	save := func(project, title string) string {
		t.Helper()
		res, text := h.call("mnemos_save", map[string]any{"title": title, "content": title + " body", "type": "context", "project": project})
		if res.IsError {
			t.Fatal(text)
		}
		var got struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatal(err)
		}
		return got.ID
	}
	first := save("p", "first title")
	second := save("p", "second title")
	other := save("other", "private title")
	call := func(id string) (bool, string) {
		res, text := h.call("mnemos_get_many", map[string]any{"project": "p", "ids": []string{id}})
		return res.IsError, text
	}
	if failed, body := call(first); failed || !strings.Contains(body, first) {
		t.Fatalf("full ID: %s", body)
	}
	for n := 1; n < len(first); n++ {
		p := first[:n]
		if !strings.HasPrefix(second, p) && !strings.HasPrefix(other, p) {
			if failed, body := call(p); failed || !strings.Contains(body, first) {
				t.Fatalf("short ID %q: %s", p, body)
			}
			break
		}
	}
	common := 0
	for common < len(first) && first[common] == second[common] {
		common++
	}
	if common == 0 {
		t.Fatal("IDs lack an ambiguous prefix")
	}
	if failed, body := call(first[:common]); !failed || !strings.Contains(body, "ambiguous") {
		t.Fatalf("ambiguous ID: %s", body)
	}
	if failed, body := call(other); failed || !strings.Contains(body, "unavailable") || strings.Contains(body, "private title") {
		t.Fatalf("cross project detail: %s", body)
	}
}
