package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/native"
)

type getManyArgs struct {
	NativeCrossProject bool     `json:"native_cross_project,omitempty" jsonschema:"explicitly allow native notes from other projects within the configured root"`
	IDs                []string `json:"ids" jsonschema:"1-32 observation IDs; first occurrences determine result order"`
	Project            string   `json:"project" jsonschema:"required hard project scope (empty only when scope=personal)"`
	Scope              string   `json:"scope,omitempty" jsonschema:"optional explicit scope: project|personal|global|combined; omitted keeps legacy project behavior"`
	AgentID            string   `json:"agent_id,omitempty"`
	IncludeRaw         bool     `json:"include_raw,omitempty"`
	IncludeStale       bool     `json:"include_stale,omitempty"`
	AsOf               string   `json:"as_of,omitempty" jsonschema:"RFC3339 historical validity time; not a complete database snapshot"`
	MaxBytes           int      `json:"max_bytes,omitempty" jsonschema:"encoded selected observation JSON bytes, excluding status envelope; default 32768, maximum 262144"`
}

func (s *Server) handleGetMany(ctx context.Context, req *mcpsdk.CallToolRequest, a getManyArgs) (*mcpsdk.CallToolResult, any, error) {
	if err := s.applyFixedAgent(&a.AgentID); err != nil {
		return nil, nil, err
	}
	if err := s.validateCallAgentIDs(req); err != nil {
		return nil, nil, err
	}
	scope, parseErr := toolScope(a.Scope)
	if parseErr != nil {
		return nil, nil, parseErr
	}
	project := a.Project
	if scope == "" {
		if s.fixedAgentEnabled() {
			if strings.TrimSpace(a.Project) == "" {
				return nil, nil, memory.ErrInvalidReadInput
			}
			ctx = s.withFixedScope(ctx, a.Project)
			if s.cfg.FixedHTTP {
				ctx = access.WithSharedProjectRead(ctx)
			}
		}
	} else {
		var subject string
		ctx, scope, subject, project, parseErr = s.prepareReadScope(ctx, scope, a.AgentID, a.Project)
		if parseErr != nil {
			return nil, nil, parseErr
		}
		if scope == memory.ScopePersonal || scope == memory.ScopeGlobal || scope == memory.ScopeCombined {
			a.AgentID = subject
		}
		a.Project = project
	}
	if len(a.IDs) < 1 || len(a.IDs) > 32 {
		return nil, nil, memory.ErrInvalidReadInput
	}
	obsIDs, nativeIDs := a.IDs, []string{}
	if s.cfg.Native != nil {
		obsIDs = []string{}
		for _, id := range a.IDs {
			if strings.HasPrefix(id, native.IDPrefix) {
				nativeIDs = append(nativeIDs, id)
			} else {
				obsIDs = append(obsIDs, id)
			}
		}
	}
	in := memory.GetManyInput{Scope: scope, IDs: obsIDs, Project: project, AgentID: a.AgentID, IncludeRaw: a.IncludeRaw, IncludeStale: a.IncludeStale, MaxBytes: a.MaxBytes}
	if t, err := parseTime(a.AsOf); err != nil {
		return nil, nil, err
	} else if t != nil {
		in.AsOf = *t
	}
	var out *memory.GetManyResult
	var err error
	if len(obsIDs) > 0 {
		out, err = s.cfg.Memory.GetMany(ctx, in)
		if err != nil {
			return nil, nil, err
		}
	} else {
		budget := a.MaxBytes
		if budget == 0 {
			budget = memory.DefaultReadMaxBytes
		}
		if budget < 1 || budget > memory.MaxReadBytes {
			return nil, nil, memory.ErrInvalidReadInput
		}
		out = &memory.GetManyResult{Items: []memory.ReadResult{}, MaxBytes: budget}
	}
	if len(nativeIDs) == 0 {
		return jsonResult(out)
	}
	var items []map[string]any
	for _, id := range nativeIDs {
		remaining := out.MaxBytes - out.BytesReturned
		if remaining < 1 {
			remaining = 1
		}
		read, err := s.cfg.Native.Get(ctx, native.ReadInput{ID: id, Project: a.Project, CrossProject: a.NativeCrossProject, MaxBytes: remaining})
		if errors.Is(err, native.ErrNotFound) {
			items = append(items, map[string]any{"id": id, "status": "unavailable"})
			continue
		}
		if errors.Is(err, native.ErrStale) {
			items = append(items, map[string]any{"id": id, "status": "stale"})
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		item := map[string]any{"id": id, "status": read.Status, "safety_risk": read.SafetyRisk, "doc": read.Doc}
		if read.Status == "ok" {
			encoded, err := json.Marshal(read.Doc)
			if err != nil {
				return nil, nil, err
			}
			if len(encoded) > out.MaxBytes-out.BytesReturned {
				item["status"] = "omitted_for_size"
				delete(item, "doc")
				out.ContentLimited = true
			} else {
				out.BytesReturned += len(encoded)
			}
		} else {
			out.ContentLimited = true
		}
		items = append(items, item)
	}
	var response map[string]any
	encoded, err := json.Marshal(out)
	if err != nil {
		return nil, nil, err
	}
	if err := json.Unmarshal(encoded, &response); err != nil {
		return nil, nil, err
	}
	response["native_items"] = items
	return jsonResult(response)
}

type neighborhoodArgs struct {
	ID           string `json:"id"`
	Project      string `json:"project" jsonschema:"required hard project scope"`
	AgentID      string `json:"agent_id,omitempty"`
	Before       *int   `json:"before,omitempty" jsonschema:"visible observations before anchor; default 3, range 0-10"`
	After        *int   `json:"after,omitempty" jsonschema:"visible observations after anchor; default 3, range 0-10"`
	IncludeRaw   bool   `json:"include_raw,omitempty"`
	IncludeStale bool   `json:"include_stale,omitempty"`
	AsOf         string `json:"as_of,omitempty" jsonschema:"RFC3339 historical validity time"`
	MaxBytes     int    `json:"max_bytes,omitempty" jsonschema:"encoded selected summary JSON bytes, excluding status envelope; default 32768, maximum 262144"`
}

func (s *Server) handleNeighborhood(ctx context.Context, req *mcpsdk.CallToolRequest, a neighborhoodArgs) (*mcpsdk.CallToolResult, any, error) {
	if err := s.applyFixedAgent(&a.AgentID); err != nil {
		return nil, nil, err
	}
	if err := s.validateCallAgentIDs(req); err != nil {
		return nil, nil, err
	}
	if s.fixedAgentEnabled() {
		if strings.TrimSpace(a.Project) == "" {
			return nil, nil, memory.ErrInvalidReadInput
		}
		ctx = s.withFixedScope(ctx, a.Project)
	}
	in := memory.NeighborhoodInput{ID: a.ID, Project: a.Project, AgentID: a.AgentID, Before: a.Before, After: a.After, IncludeRaw: a.IncludeRaw, IncludeStale: a.IncludeStale, MaxBytes: a.MaxBytes}
	if t, err := parseTime(a.AsOf); err != nil {
		return nil, nil, err
	} else if t != nil {
		in.AsOf = *t
	}
	out, err := s.cfg.Memory.Neighborhood(ctx, in)
	if err != nil {
		return nil, nil, err
	}
	return jsonResult(out)
}
