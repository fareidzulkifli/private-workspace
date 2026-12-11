package tasks

import (
	"context"
	"fmt"
	"log"
	"time"

	"private-workspace/internal/shared"
)

// ObjectDeleter deletes stored attachment objects (R2). It is the subset of
// ObjectStore that the task, project and organization delete handlers need.
type ObjectDeleter interface {
	DeleteObject(ctx context.Context, key string) error
}

// objectCleanupTimeout bounds the best-effort object deletion that runs after
// a delete request has already been committed to the database.
const objectCleanupTimeout = 30 * time.Second

// CollectAttachmentKeys returns the distinct r2_key values selected by query,
// which must select a single r2_key column. Call it inside the same
// transaction as the delete that cascades to task_attachments.
func CollectAttachmentKeys(ctx context.Context, q shared.SQLer, query string, args ...any) ([]string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("collect attachment keys: %w", err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, fmt.Errorf("scan attachment key: %w", err)
		}
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		keys = append(keys, key)
	}
	return keys, rows.Err()
}

// UnreferencedKeys filters keys down to those no longer referenced by any
// task_attachments row, so an object shared by a surviving attachment is kept.
// Call it inside the delete transaction, after the cascading DELETE.
func UnreferencedKeys(ctx context.Context, q shared.SQLer, keys []string) ([]string, error) {
	var out []string
	for _, key := range keys {
		var count int
		if err := q.QueryRowContext(ctx, "SELECT COUNT(*) FROM task_attachments WHERE r2_key = ?", key).Scan(&count); err != nil {
			return nil, fmt.Errorf("check attachment key: %w", err)
		}
		if count == 0 {
			out = append(out, key)
		}
	}
	return out, nil
}

// DeleteObjectsBestEffort deletes each key from store, logging failures. It
// never fails: the database rows are already gone and the request must
// succeed. A nil store (R2 not configured) is a no-op. The parent context's
// cancellation is ignored so a client disconnect does not abort the cleanup.
func DeleteObjectsBestEffort(parent context.Context, store ObjectDeleter, keys []string) {
	if store == nil || len(keys) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), objectCleanupTimeout)
	defer cancel()
	for _, key := range keys {
		if err := store.DeleteObject(ctx, key); err != nil {
			log.Printf("attachment object cleanup failed key=%s: %v", key, err)
		}
	}
}
