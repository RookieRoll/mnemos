package mcp

import (
	"context"
	"errors"
	"testing"

	"github.com/polyxmedia/mnemos/internal/access"
)

func TestBoundRuminateToolsRejectUnscopedAccess(t *testing.T) {
	identity := access.Identity{HostID: "h", SubjectID: "agent", ProjectID: "p", WorkspaceID: "w", HostInstance: "i", SessionID: "s"}
	effective, err := access.Resolve(access.Policy{Identity: identity, Mode: access.ReadWrite, WriterID: "agent", Recall: true, Inject: true, Capture: true, Touch: true}, access.RequestScope{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := access.WithEffective(context.Background(), effective)
	s := &Server{}
	cases := []struct {
		name string
		call func() error
	}{
		{"list", func() error {
			_, _, err := s.handleRuminateList(ctx, nil, ruminateListArgs{})
			return err
		}},
		{"pack", func() error {
			_, _, err := s.handleRuminatePack(ctx, nil, ruminatePackArgs{ID: "candidate"})
			return err
		}},
		{"resolve", func() error {
			_, _, err := s.handleRuminateResolve(ctx, nil, ruminateResolveArgs{ID: "candidate"})
			return err
		}},
		{"dismiss", func() error {
			_, _, err := s.handleRuminateDismiss(ctx, nil, ruminateDismissArgs{ID: "candidate"})
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.call(); !errors.Is(err, access.ErrDenied) {
				t.Fatalf("bound ruminate %s error=%v", tc.name, err)
			}
		})
	}
}
