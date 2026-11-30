// Command onda-dbimport copies a SQLite Onda database into PostgreSQL and
// verifies the copy before it commits. It never writes to the source and never
// prints row content, so a rehearsal report is safe to share.
//
//	onda-dbimport -source ./data/app.sqlite -target "$DATABASE_URL" -reset
//	onda-dbimport -source ./data/app.sqlite -target "$DATABASE_URL" -verify-only -json
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	"onda/backend-go/internal/onda"
)

func main() {
	source := flag.String("source", "", "SQLite database file to import (read-only)")
	target := flag.String("target", "", "PostgreSQL DSN (defaults to DATABASE_URL)")
	reset := flag.Bool("reset", false, "truncate the target tables inside the import transaction first")
	verifyOnly := flag.Bool("verify-only", false, "compare an existing target against the source without writing")
	batch := flag.Int("batch", 200, "rows per INSERT")
	asJSON := flag.Bool("json", false, "print the full report as JSON")
	flag.Parse()

	if *source == "" {
		fmt.Fprintln(os.Stderr, "-source is required")
		os.Exit(2)
	}
	cfg := onda.DefaultConfig()
	dsn := *target
	if dsn == "" {
		dsn = cfg.DatabaseURL
	}
	if dsn == "" {
		fmt.Fprintln(os.Stderr, "-target or DATABASE_URL is required")
		os.Exit(2)
	}
	report, err := onda.ImportSQLiteToPostgres(*source, dsn, cfg, onda.ImportOptions{
		Reset:      *reset,
		VerifyOnly: *verifyOnly,
		BatchSize:  *batch,
	})
	if *asJSON && report != nil {
		data, _ := json.MarshalIndent(report, "", "  ")
		fmt.Println(string(data))
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "import failed (%s): %v\n", report.Outcome, err)
		os.Exit(1)
	}
	if !*asJSON {
		printSummary(report)
	}
}

func printSummary(r *onda.ImportReport) {
	fmt.Printf("source=%s target=%s schema=%s journal=%s outcome=%s\n", r.Source, r.Target, r.SchemaVersion, r.SourceJournalMode, r.Outcome)
	var total int64
	for _, t := range r.Tables {
		mark := "ok"
		if !t.Match {
			mark = "MISMATCH"
		}
		total += t.SourceRows
		fmt.Printf("  %-24s %6d rows  %s  %s\n", t.Table, t.SourceRows, t.SourceDigest[:12], mark)
	}
	fmt.Printf("  rows=%d auditChain=%v durationMs=%d\n", total, r.AuditChainValid, r.DurationMs)
	for _, c := range r.Checks {
		mark := "ok"
		if !c.Match {
			mark = "MISMATCH"
		}
		fmt.Printf("  check %-42s source=%d target=%d %s\n", c.Name, c.Source, c.Target, mark)
	}
}
