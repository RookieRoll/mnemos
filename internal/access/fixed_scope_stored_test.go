package access

import (
	"context"
	"errors"
	"testing"
)

func TestFixedScopeRequestFillVsStoredOwnership(t *testing.T) {
	ctx := WithFixedScope(context.Background(), "agent-fixed", "proj")
	subject, project, err := Scope(ctx, "", "", Recall)
	if err != nil || subject != "agent-fixed" || project != "proj" {
		t.Fatalf("request-side omitted scope=(%q,%q) err=%v", subject, project, err)
	}
	if _, _, err := Scope(ctx, "agent-fixed", "other", Recall); !errors.Is(err, ErrDenied) {
		t.Fatalf("foreign request project err=%v", err)
	}
	tests := []struct {
		name       string
		subjectID  string
		projectID  string
		wantDenied bool
	}{
		{"exact stored ownership", "agent-fixed", "proj", false},
		{"empty stored project", "agent-fixed", "", true},
		{"empty stored subject", "", "proj", true},
		{"foreign stored project", "agent-fixed", "other", true},
		{"foreign stored subject", "other", "proj", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := EnforceStored(ctx, tt.subjectID, tt.projectID, Write)
			if tt.wantDenied && !errors.Is(err, ErrDenied) {
				t.Fatalf("err=%v want ErrDenied", err)
			}
			if !tt.wantDenied && err != nil {
				t.Fatalf("err=%v", err)
			}
		})
	}
	if err := EnforceStored(context.Background(), "", "", Write); err != nil {
		t.Fatalf("legacy context changed: %v", err)
	}
}
