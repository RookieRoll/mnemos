package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestVerificationConfigDefaultsAndWiring(t *testing.T) {
	def := Default()
	if def.Verification.Enabled || def.Verification.RequireForNewSharing || len(def.Verification.Reviewers) != 0 {
		t.Fatalf("verification defaults not off/empty: %+v", def.Verification)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	body := "[storage]\npath = \"mnemos.db\"\n[verification]\nenabled = true\nrequire_for_new_sharing = true\n[verification.reviewers]\nproj = [\"reviewer-a\", \"reviewer-b\"]\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Verification.Enabled || !cfg.Verification.RequireForNewSharing {
		t.Fatalf("verification switches not loaded: %+v", cfg.Verification)
	}
	if got := strings.Join(cfg.Verification.Reviewers["proj"], ","); got != "reviewer-a,reviewer-b" {
		t.Fatalf("reviewers=%q", got)
	}
}

func TestVerificationConfigRejectsInvalidReviewers(t *testing.T) {
	for name, body := range map[string]string{
		"blank project":   "[verification.reviewers]\n\" \" = [\"reviewer\"]\n",
		"blank reviewer":  "[verification.reviewers]\nproj = [\" \"]\n",
		"duplicate":       "[verification.reviewers]\nproj = [\"reviewer\", \"reviewer\"]\n",
		"padded reviewer": "[verification.reviewers]\nproj = [\" reviewer\"]\n",
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte("[storage]\npath=\"mnemos.db\"\n"+body), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "verification.reviewers") {
				t.Fatalf("invalid verification config err=%v", err)
			}
		})
	}
}
