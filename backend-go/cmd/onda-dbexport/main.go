// Command onda-dbexport is the rollback path from PostgreSQL to SQLite (BER-15).
// It starts from the SQLite backup taken before the cutover, reads the current
// PostgreSQL state in one read-only snapshot, and writes a new SQLite file with
// the reconciled delta. It never modifies the base or PostgreSQL, refuses to
// continue on divergence, and never prints row content.
//
//	onda-dbexport -base backup-pre-cutover.sqlite -out rollback.sqlite -report report.json
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"onda/backend-go/internal/onda"
)

func main() {
	base := flag.String("base", "", "SQLite backup taken before the cutover (never modified)")
	target := flag.String("target", "", "PostgreSQL DSN (defaults to DATABASE_URL)")
	out := flag.String("out", "", "SQLite file to create")
	replace := flag.Bool("replace", false, "overwrite -out when it already exists")
	allowLive := flag.Bool("allow-live", false, "skip the check that PostgreSQL was idle during the export (rehearsals only)")
	reportPath := flag.String("report", "", "write the JSON report to this file")
	asJSON := flag.Bool("json", false, "print the JSON report instead of the summary")
	flag.Parse()

	if *base == "" || *out == "" {
		fmt.Fprintln(os.Stderr, "-base and -out are required")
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
	report, err := onda.ExportPostgresToSQLite(*base, dsn, *out, cfg, onda.ExportOptions{Replace: *replace, AllowLive: *allowLive})
	if report != nil {
		data, _ := json.MarshalIndent(report, "", "  ")
		if *reportPath != "" {
			tmp := *reportPath + ".tmp"
			if werr := os.WriteFile(tmp, append(data, '\n'), 0o600); werr == nil {
				_ = os.Rename(tmp, *reportPath)
			} else {
				fmt.Fprintf(os.Stderr, "write report: %v\n", werr)
			}
		}
		if *asJSON {
			fmt.Println(string(data))
		} else {
			printSummary(report)
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "export aborted: %v\n", err)
		os.Exit(1)
	}
}

func printSummary(r *onda.ExportReport) {
	fmt.Printf("base=%s output=%s target=%s outcome=%s\n", filepath.Base(r.Base), filepath.Base(r.Output), r.Target, r.Outcome)
	for _, t := range r.Tables {
		fmt.Printf("  %-24s base=%-6d pg=%-6d out=%-6d unchanged=%d updated=%d added=%d deleted=%d match=%v\n",
			t.Table, t.BaseRows, t.PostgresRows, t.OutputRows, t.Unchanged, t.Updated, t.Added, t.Deleted, t.Match)
	}
	for _, d := range r.Divergences {
		fmt.Printf("  DIVERGENCE %s %s %s x%d\n", d.Table, d.Kind, d.Column, d.Count)
	}
	for _, w := range r.Warnings {
		fmt.Printf("  warning: %s\n", w)
	}
	fmt.Printf("  auditChain base=%v postgres=%v output=%v rows=%d->%d baseUnchanged=%v sha256=%s\n",
		r.AuditChain.BaseValid, r.AuditChain.PostgresValid, r.AuditChain.OutputValid, r.AuditChain.BaseRows, r.AuditChain.OutputRows, r.BaseUnchanged, r.OutputSHA256)
}
