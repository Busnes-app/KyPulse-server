package store

import (
	"context"
	"database/sql"
	"time"
)

// SetDirectoryRowsAffectedForTest replaces how ApplyDirectory reads its update's row
// count, so a test can make the read fail. Tests that use it must not run in parallel.
func SetDirectoryRowsAffectedForTest(f func(sql.Result) (int64, error)) (restore func()) {
	old := directoryRowsAffected
	directoryRowsAffected = f
	return func() { directoryRowsAffected = old }
}

// SetDatabaseClockForTest moves the database's clock by offset. Tests that use it must not run in
// parallel.
func SetDatabaseClockForTest(offset time.Duration) (restore func()) {
	old := databaseNow
	databaseNow = func(ctx context.Context, s *SQLStore, q dbtx) (time.Time, error) {
		now, err := old(ctx, s, q)
		return now.Add(offset), err
	}
	return func() { databaseNow = old }
}
