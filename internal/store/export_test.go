package store

import "database/sql"

// SetDirectoryRowsAffectedForTest replaces how ApplyInstallerDirectory reads its update's row
// count, so a test can make the read fail. Tests that use it must not run in parallel.
func SetDirectoryRowsAffectedForTest(f func(sql.Result) (int64, error)) (restore func()) {
	old := directoryRowsAffected
	directoryRowsAffected = f
	return func() { directoryRowsAffected = old }
}
