package store

import "strings"

// IsBusyError reports whether err is a transient SQLite lock contention
// (SQLITE_BUSY / SQLITE_LOCKED), as opposed to a real store failure.
func IsBusyError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "sqlite_locked")
}
