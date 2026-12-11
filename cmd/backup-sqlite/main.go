package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"private-workspace/internal/backup"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	sqlitePath, err := backup.RequiredEnv("SQLITE_PATH")
	if err != nil {
		fatal(err)
	}

	keep, err := backup.ParseKeep(os.Getenv("BACKUP_KEEP"))
	if err != nil {
		fatal(err)
	}
	backupDir := backup.Env("BACKUP_DIR", "backups")
	tier := backup.Env("BACKUP_TIER", "hourly")

	report, err := backup.Run(ctx, backup.Options{
		SQLitePath: sqlitePath,
		BackupDir:  backupDir,
		Tier:       tier,
		R2:         backup.R2OptionsFromEnv(),
	})
	if errors.Is(err, backup.ErrBackupExists) {
		// e.g. a second daily run on the same UTC day: nothing to do, and
		// not a failure of the systemd unit.
		fmt.Printf("%v, skipping\n", err)
		err = nil
	}
	if report != nil {
		markdown := report.Markdown()
		reportPath := backup.Env("BACKUP_REPORT_PATH", defaultReportPath("backup-report", report.CompletedAt))
		if err := os.MkdirAll(filepath.Dir(reportPath), 0o750); err != nil {
			fatal(err)
		}
		if writeErr := os.WriteFile(reportPath, []byte(markdown), 0o640); writeErr != nil {
			fatal(writeErr)
		}
		fmt.Print(markdown)
		fmt.Printf("\nwrote backup report to %s\n", reportPath)
	}
	if err != nil {
		fatal(err)
	}

	// Local retention runs only after a successful (or already present)
	// backup, and only when BACKUP_KEEP > 0; unset or 0 keeps everything.
	deleted, pruneErr := backup.Prune(backupDir, tier, keep)
	for _, path := range deleted {
		fmt.Printf("pruned old backup %s\n", path)
	}
	if pruneErr != nil {
		fatal(pruneErr)
	}
}

func defaultReportPath(prefix string, completedAt time.Time) string {
	if completedAt.IsZero() {
		completedAt = time.Now().UTC()
	}
	return filepath.Join(".docs", prefix+"-"+completedAt.UTC().Format("20060102T150405Z")+".md")
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}
