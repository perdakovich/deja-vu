package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/vshulcz/deja-vu/internal/index"
	"github.com/vshulcz/deja-vu/internal/search"
	"github.com/vshulcz/deja-vu/internal/sources"
)

var tidyNotesFlags = []string{"--dry-run", "--file", "--json"}

// runTidyNotes normalizes project names in notes.jsonl safely and idempotently.
func runTidyNotes(dir string, args []string) error {
	dryRun := false
	asJSON := false
	filePath := ""

	args = splitKnownValueFlags(args, "--file")
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--dry-run":
			dryRun = true
		case "--json":
			asJSON = true
		case "--file":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return errors.New("tidy-notes: --file needs path")
			}
			i++
			filePath = args[i]
		default:
			if strings.HasPrefix(args[i], "-") {
				return unknownFlag("tidy-notes", args[i], tidyNotesFlags)
			}
			return fmt.Errorf("tidy-notes: unexpected argument %q", args[i])
		}
	}

	if strings.TrimSpace(filePath) == "" {
		filePath = sources.NotesFile()
	}

	if dryRun {
		if err := checkCLIAccess(dir, "read", ""); err != nil {
			return err
		}
	} else {
		if err := checkCLIAccess(dir, "write", "*"); err != nil {
			return err
		}
	}

	report, err := sources.TidyNotesFile(filePath, dryRun)
	if err != nil {
		return err
	}

	if !dryRun && report.Changed > 0 && dir != "" && !index.Manual() &&
		filepath.Clean(filePath) == filepath.Clean(sources.NotesFile()) {
		if ierr := index.EnsureForSearch(dir, search.Options{All: true}, false, noteIndexNarration(dir)); ierr != nil {
			return ierr
		}
	}

	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(report)
	}

	if report.Changed == 0 {
		fmt.Fprintf(os.Stdout, "deja: tidy-notes: %s is already clean (%d lines)\n", report.Path, report.TotalLines)
		return nil
	}
	if dryRun {
		fmt.Fprintf(os.Stdout, "deja: tidy-notes (dry-run): %d/%d lines would be normalized in %s\n", report.Changed, report.TotalLines, report.Path)
	} else {
		fmt.Fprintf(os.Stdout, "deja: tidy-notes: normalized %d/%d lines in %s (backup: %s)\n", report.Changed, report.TotalLines, report.Path, report.BackupPath)
	}
	keys := make([]string, 0, len(report.Rewrites))
	for k := range report.Rewrites {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(os.Stdout, "  %s (%d)\n", k, report.Rewrites[k])
	}
	return nil
}
