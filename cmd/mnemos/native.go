package main

import (
	"context"
	"fmt"
	"os"

	"github.com/polyxmedia/mnemos/internal/native"
)

func configuredNative(d *deps) (*native.Service, error) {
	if !d.cfg.NativeMemory.Enabled || d.cfg.NativeMemory.Root == "" {
		return nil, fmt.Errorf("native: enable native_memory and set its root in the selected TOML file")
	}
	return native.NewService(native.Config{Store: d.db.Native(), Roots: []string{d.cfg.NativeMemory.Root}}), nil
}

func runNative(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usageErrorf("usage: mnemos native <sync|rebuild|search|get>")
	}
	verb := args[0]
	fs := newCommandFlagSet("native " + verb)
	project := fs.String("project", serverProject(), "current knowledge project")
	cross := fs.Bool("cross-project", false, "explicitly include other projects")
	maxBytes := fs.Int("max-bytes", 0, "maximum encoded result bytes")
	flags, operands := splitFlagArgs(fs, args[1:])
	if err := parseFlags(fs, flags); err != nil {
		return err
	}
	switch verb {
	case "sync", "rebuild":
		if len(operands) != 0 {
			return usageErrorf("usage: mnemos native %s", verb)
		}
	case "search", "get":
		if len(operands) != 1 {
			return usageErrorf("usage: mnemos native %s <query-or-id> [--project P] [--cross-project]", verb)
		}
	default:
		return usageErrorf("usage: mnemos native <sync|rebuild|search|get>")
	}
	d, err := loadDeps(ctx)
	if err != nil {
		return err
	}
	defer d.close()
	svc, err := configuredNative(d)
	if err != nil {
		return err
	}
	var stats native.SyncStats
	if verb == "search" {
		hits, err := svc.Search(ctx, native.SearchInput{Query: operands[0], Project: *project, CrossProject: *cross, MaxBytes: *maxBytes})
		if err != nil {
			return err
		}
		for _, hit := range hits {
			fmt.Fprintf(os.Stdout, "native %s [%s] %s (%s; %s)\n  %s\n", hit.ID, hit.Project, hit.Name, hit.Root, hit.ModifiedAt.Format("2006-01-02T15:04:05Z07:00"), hit.Snippet)
		}
		return nil
	}
	if verb == "get" {
		result, err := svc.Get(ctx, native.ReadInput{ID: operands[0], Project: *project, CrossProject: *cross, MaxBytes: *maxBytes})
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stdout, "native %s [%s] %s (%s; %s) status=%s risk=%s\n%s\n", result.Doc.ID, result.Doc.Project, result.Doc.Name, result.Doc.Root, result.Doc.ModifiedAt.Format("2006-01-02T15:04:05Z07:00"), result.Status, result.SafetyRisk, result.Doc.Body)
		return nil
	}
	if verb == "sync" {
		stats, err = svc.Sync(ctx)
	} else {
		stats, err = svc.Rebuild(ctx)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stdout, "scanned=%d updated=%d removed=%d\n", stats.Scanned, stats.Updated, stats.Removed)
	return nil
}
