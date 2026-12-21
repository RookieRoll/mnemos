package main

import (
	"net/http"
	"testing"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/config"
)

func TestServeScopeCapabilitiesFailClosedPerTransport(t *testing.T) {
	var cfg config.Config
	if caps := serveScopeCapabilities(cfg, serveTransport{}, false, nil); caps.Personal || caps.GlobalPublication || caps.Combined {
		t.Fatalf("default stdio without trusted identity advertised scopes: %+v", caps)
	}
	if caps := serveScopeCapabilities(cfg, serveTransport{RESTHTTP: true}, false, nil); caps.Personal || caps.GlobalPublication || caps.Combined {
		t.Fatalf("unconfigured legacy REST HTTP advertised scopes: %+v", caps)
	}
	managedNoHost := config.Config{Access: config.AccessConfig{Managed: true}}
	if caps := serveScopeCapabilities(managedNoHost, serveTransport{RESTHTTP: true}, false, nil); caps.Personal || caps.GlobalPublication || caps.Combined {
		t.Fatalf("managed REST HTTP without host resolver advertised scopes: %+v", caps)
	}
	host := func(*http.Request) (access.Identity, bool, error) { return access.Identity{}, false, nil }
	if caps := serveScopeCapabilities(cfg, serveTransport{RESTHTTP: true}, false, host); caps.Personal || !caps.GlobalPublication || !caps.Combined {
		t.Fatalf("managed REST host capabilities wrong: %+v", caps)
	}
	managed := config.Config{Access: config.AccessConfig{Managed: true}}
	if caps := serveScopeCapabilities(managed, serveTransport{}, false, nil); caps.Personal || !caps.GlobalPublication || !caps.Combined {
		t.Fatalf("managed stdio capabilities wrong: %+v", caps)
	}
	fixed := config.Config{MCP: config.MCPConfig{FixedAgentID: "bot-a"}}
	if caps := serveScopeCapabilities(fixed, serveTransport{}, false, nil); caps.Personal || !caps.GlobalPublication || !caps.Combined {
		t.Fatalf("fixed stdio capabilities wrong (personal must stay closed without host no-project task state): %+v", caps)
	}
	if caps := serveScopeCapabilities(cfg, serveTransport{}, true, nil); caps.Personal || !caps.GlobalPublication || !caps.Combined {
		t.Fatalf("fixed HTTP capabilities wrong (personal must stay closed without host no-project task state): %+v", caps)
	}
}
