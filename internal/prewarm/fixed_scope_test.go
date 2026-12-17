package prewarm_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/prewarm"
	"github.com/polyxmedia/mnemos/internal/skills"
)

func TestFixedScopePrewarmSkillsFilterBeforeLimit(t *testing.T) {
	pw, _, _, skl, _ := newFixture(t)
	bg := context.Background()
	p := access.WithFixedScope(bg, "agent-fixed", "proj")
	q := access.WithFixedScope(bg, "agent-fixed", "other")

	var pSkills []*skills.Skill
	for i := 0; i < 4; i++ {
		sk, err := skl.Save(p, skills.SaveInput{
			Name:        fmt.Sprintf("p-deploy-%d", i),
			Description: fmt.Sprintf("deploy psecret%d description", i),
			Procedure:   strings.Repeat("deploy ", 5) + fmt.Sprintf("p%d", i),
		})
		if err != nil {
			t.Fatalf("save p skill %d: %v", i, err)
		}
		pSkills = append(pSkills, sk)
	}
	qSk, err := skl.Save(q, skills.SaveInput{
		Name:        "q-deploy",
		Description: "deploy qsecret0 description",
		Procedure:   "deploy q steps",
	})
	if err != nil {
		t.Fatal(err)
	}

	checkNoP := func(label, text string) {
		t.Helper()
		for _, sk := range pSkills {
			for _, needle := range []string{sk.ID, sk.Name, "psecret"} {
				if strings.Contains(text, needle) {
					// psecret is shared by all P descriptions; only fail when any P row exists.
					t.Fatalf("%s leaked P skill marker %q: %s", label, needle, text)
				}
			}
		}
	}
	checkNoQ := func(label, text string) {
		t.Helper()
		for _, needle := range []string{qSk.ID, qSk.Name, "qsecret0"} {
			if strings.Contains(text, needle) {
				t.Fatalf("%s leaked Q skill marker %q: %s", label, needle, text)
			}
		}
	}

	for _, mode := range []prewarm.Mode{prewarm.ModeSessionStart, prewarm.ModePremortem} {
		label := fmt.Sprintf("%d", mode)
		t.Run("P/"+label, func(t *testing.T) {
			block, err := pw.Build(p, prewarm.Request{
				Mode: mode, AgentID: "agent-fixed", Project: "proj", Goal: "deploy", MaxTokens: 2000,
			})
			if err != nil {
				t.Fatal(err)
			}
			checkNoQ("P "+label, block.Text)
			if !strings.Contains(block.Text, "p-deploy-") || !strings.Contains(block.Text, "psecret") {
				t.Fatalf("P %s missing own skill: %s", label, block.Text)
			}
		})
		t.Run("Q/"+label, func(t *testing.T) {
			block, err := pw.Build(q, prewarm.Request{
				Mode: mode, AgentID: "agent-fixed", Project: "other", Goal: "deploy", MaxTokens: 2000,
			})
			if err != nil {
				t.Fatal(err)
			}
			checkNoP("Q "+label, block.Text)
			if !strings.Contains(block.Text, "q-deploy") || !strings.Contains(block.Text, "qsecret0") {
				t.Fatalf("Q %s missing own skill (limit-before-filter regression): %s", label, block.Text)
			}
		})
	}
}

func TestPrewarmUntaggedSkillStillSurfacesWithoutFixedScope(t *testing.T) {
	pw, _, _, skl, _ := newFixture(t)
	bg := context.Background()
	if _, err := skl.Save(bg, skills.SaveInput{
		AgentID: "agent-fixed", Name: "legacy-deploy",
		Description: "deploy legacy skill", Procedure: "deploy legacy steps",
	}); err != nil {
		t.Fatal(err)
	}
	block, err := pw.Build(bg, prewarm.Request{
		Mode: prewarm.ModeSessionStart, AgentID: "agent-fixed", Project: "proj", Goal: "deploy", MaxTokens: 2000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(block.Text, "legacy-deploy") || !strings.Contains(block.Text, "deploy legacy skill") {
		t.Fatalf("unmanaged prewarm lost untagged skill: %s", block.Text)
	}
}
