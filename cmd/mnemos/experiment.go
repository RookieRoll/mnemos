package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/polyxmedia/mnemos/internal/experiment"
)

func readJSONFile(path string, target any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("experiment: read %s: %w", path, err)
	}
	if err := json.Unmarshal(data, target); err != nil {
		return fmt.Errorf("experiment: decode %s: %w", path, err)
	}
	return nil
}

func writeJSONFile(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("experiment: encode export: %w", err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0600); err != nil {
		return fmt.Errorf("experiment: write %s: %w", path, err)
	}
	return nil
}

func runExperiment(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usageErrorf("usage: mnemos experiment <sample|score|report> [flags]")
	}
	verb := args[0]
	fs := newCommandFlagSet("experiment " + verb)
	limit := fs.Int("n", 100, "maximum events to sample")
	seed := fs.Uint64("seed", 20261130, "fixed sample seed")
	labels := fs.String("labels", "", "labelled sample JSON")
	conversations := fs.String("conversations", "", "windowed conversation metrics JSON")
	flags, operands := splitFlagArgs(fs, args[1:])
	if err := parseFlags(fs, flags); err != nil {
		return err
	}
	if len(operands) != 0 || (verb != "sample" && verb != "score" && verb != "report") {
		return usageErrorf("usage: mnemos experiment <sample|score|report> [flags]")
	}
	d, err := loadDeps(ctx)
	if err != nil {
		return err
	}
	defer d.close()
	cfg := d.cfg.Experiment
	if !cfg.Enabled || cfg.Version == "" || cfg.ExportPath == "" {
		return fmt.Errorf("experiment: enable a versioned window and set export_path in the selected TOML file")
	}
	start, err := time.Parse(time.RFC3339, cfg.Start)
	if err != nil {
		return fmt.Errorf("experiment: parse configured start: %w", err)
	}
	eventsPath := cfg.ExportPath + ".events.json"
	switch verb {
	case "sample":
		if !cfg.CollectPrompts || *limit <= 0 {
			return fmt.Errorf("experiment: sample requires collect_prompts and a positive n")
		}
		events, texts, err := d.db.ExperimentSampleData(ctx, cfg.Version, start, time.Now())
		if err != nil {
			return err
		}
		pairs := experiment.Sample(events, texts, *limit, *seed)
		if err := writeJSONFile(cfg.ExportPath, pairs); err != nil {
			return err
		}
		if err := writeJSONFile(eventsPath, events); err != nil {
			return err
		}
		fmt.Fprintf(os.Stdout, "events=%d pairs=%d sample=%s scoring_log=%s\n", len(events), len(pairs), cfg.ExportPath, eventsPath)
	case "score", "report":
		if *labels == "" {
			return usageErrorf("experiment %s requires --labels", verb)
		}
		var pairs []experiment.Pair
		var events []experiment.Event
		if err := readJSONFile(*labels, &pairs); err != nil {
			return err
		}
		if err := readJSONFile(eventsPath, &events); err != nil {
			return err
		}
		byID := make(map[string]experiment.Event, len(events))
		for _, e := range events {
			byID[e.ID] = e
		}
		scores := experiment.Score(pairs, byID)
		if verb == "score" {
			return json.NewEncoder(os.Stdout).Encode(scores)
		}
		if *conversations == "" {
			return usageErrorf("experiment report requires --conversations")
		}
		var rows []experiment.WindowedConversation
		if err := readJSONFile(*conversations, &rows); err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(struct {
			Version string
			Start   time.Time
			Scores  experiment.Scores
			Report  experiment.Report
		}{cfg.Version, start, scores, experiment.BuildWindow(rows, cfg.Version, start)})
	}
	return nil
}
