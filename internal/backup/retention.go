package backup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// backupNamePatterns match the compressed backup files Run writes for each
// tier (see backupBaseName). Retention only ever deletes files that match.
var backupNamePatterns = map[string]*regexp.Regexp{
	"hourly":  regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{6}Z\.db\.gz$`),
	"daily":   regexp.MustCompile(`^\d{4}-\d{2}-\d{2}\.db\.gz$`),
	"monthly": regexp.MustCompile(`^\d{4}-\d{2}\.db\.gz$`),
}

// ParseKeep parses BACKUP_KEEP. Empty means 0, which keeps every backup.
func ParseKeep(value string) (int, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, nil
	}
	keep, err := strconv.Atoi(value)
	if err != nil || keep < 0 {
		return 0, errors.New("BACKUP_KEEP must be a non-negative integer")
	}
	return keep, nil
}

// Prune deletes all but the keep most recent backups of tier in
// backupDir/tier and returns the deleted paths. keep <= 0 deletes nothing.
// Only regular files named like the tier's backups are considered; anything
// else in the directory is left alone. Names sort chronologically, so the
// lexicographically largest names are the newest.
func Prune(backupDir string, tier string, keep int) ([]string, error) {
	if keep <= 0 {
		return nil, nil
	}
	if backupDir == "" {
		backupDir = "backups"
	}
	tier = strings.ToLower(strings.TrimSpace(tier))
	pattern, ok := backupNamePatterns[tier]
	if !ok {
		return nil, fmt.Errorf("backup tier must be hourly, daily, or monthly")
	}
	tierDir := filepath.Join(backupDir, tier)
	entries, err := os.ReadDir(tierDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read backup directory: %w", err)
	}

	var names []string
	for _, entry := range entries {
		if entry.Type().IsRegular() && pattern.MatchString(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	if len(names) <= keep {
		return nil, nil
	}
	sort.Strings(names)

	var deleted []string
	var errs []error
	for _, name := range names[:len(names)-keep] {
		path := filepath.Join(tierDir, name)
		if err := os.Remove(path); err != nil {
			errs = append(errs, fmt.Errorf("remove old backup %s: %w", path, err))
			continue
		}
		deleted = append(deleted, path)
	}
	return deleted, errors.Join(errs...)
}
