package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/polyxmedia/mnemos/internal/memory"
)

const cueUsage = "usage: mnemos cue <list|add|rm|import|test> [--agent A] [--project P] [arguments]"

// runCue manages scoped observation cues without performing delivery.
func runCue(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return usageErrorf(cueUsage)
	}
	verb := args[0]
	fs := newCommandFlagSet("cue " + verb)
	agent := fs.String("agent", "default", "observation agent")
	project := fs.String("project", serverProject(), "knowledge project")
	command := fs.String("cmd", "", "command to preview")
	path := fs.String("path", "", "path to preview, relative to project root")
	flags, operands := splitFlagArgs(fs, args[1:])
	if err := parseFlags(fs, flags); err != nil {
		return err
	}
	if verb != "test" && (*command != "" || *path != "") {
		return usageErrorf("--cmd and --path apply only to cue test")
	}
	if verb == "test" && ((*command == "") == (*path == "")) {
		return usageErrorf("cue test requires exactly one of --cmd or --path")
	}
	if verb == "test" && len(operands) != 0 {
		return usageErrorf(cueUsage)
	}
	switch verb {
	case "list":
		if len(operands) != 0 {
			return usageErrorf(cueUsage)
		}
	case "add":
		if len(operands) < 2 {
			return usageErrorf(cueUsage)
		}
	case "rm":
		if len(operands) != 2 {
			return usageErrorf(cueUsage)
		}
	case "import":
		if len(operands) != 1 {
			return usageErrorf(cueUsage)
		}
	case "test":
	default:
		return usageErrorf(cueUsage)
	}
	d, err := loadDeps(ctx)
	if err != nil {
		return err
	}
	defer d.close()
	svc := memory.NewCueService(memory.CueConfig{Store: d.db.Cues()})
	switch verb {
	case "list":
		candidates, err := svc.List(ctx, *agent, *project)
		if err != nil {
			return err
		}
		for _, c := range candidates {
			fmt.Fprintf(os.Stdout, "%s  %s\n", c.Observation.ID, c.Observation.Title)
			for _, trigger := range c.Cues {
				fmt.Fprintf(os.Stdout, "    %s\n", trigger)
			}
		}
		return nil
	case "add":
		return svc.Add(ctx, *agent, *project, operands[0], operands[1:])
	case "rm":
		return svc.Remove(ctx, *agent, *project, operands[0], operands[1])
	case "import":
		f, err := os.Open(operands[0])
		if err != nil {
			return fmt.Errorf("cue: open import file: %w", err)
		}
		defer f.Close()
		bindings, err := readCueBindings(f)
		if err != nil {
			return err
		}
		return svc.AddMany(ctx, *agent, *project, bindings)
	case "test":
		matches, err := svc.Match(ctx, memory.CueMatchInput{AgentID: *agent, Project: *project, Command: *command, Path: *path})
		if err != nil {
			return err
		}
		for _, m := range matches {
			fmt.Fprintf(os.Stdout, "fires  %s  %s  (%s)\n", m.Observation.ID, m.Observation.Title, strings.Join(m.Cues, ", "))
		}
		if len(matches) == 0 {
			fmt.Fprintf(os.Stdout, "nothing fires in project %s\n", *project)
		}
		return nil
	}
	return usageErrorf(cueUsage)
}

// readCueBindings parses the complete input before AddMany starts its transaction.
func readCueBindings(r io.Reader) ([]memory.CueBinding, error) {
	var out []memory.CueBinding
	sc := bufio.NewScanner(r)
	for line := 1; sc.Scan(); line++ {
		text := strings.TrimSpace(sc.Text())
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		fields := strings.Fields(text)
		if len(fields) < 2 {
			return nil, usageErrorf("cue import line %d: expected <id> <cue>", line)
		}
		out = append(out, memory.CueBinding{ObservationID: fields[0], Cue: strings.TrimSpace(text[len(fields[0]):])})
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("cue: read import file: %w", err)
	}
	return out, nil
}
