package store

import (
	"database/sql"
	"fmt"
)

// SchemaVersion is the database's version: one per migration, recorded in SQLite's
// user_version when the database is opened. A database (or backup) with a higher one was
// written by a newer Switchboard, and is refused rather than half understood.
func SchemaVersion() int { return len(migrations) }

// ErrNewerSchema: the database is from a newer Switchboard.
type ErrNewerSchema struct{ Have, Want int }

func (e *ErrNewerSchema) Error() string {
	return fmt.Sprintf("the database was made by a newer Switchboard (schema %d; this one knows up to %d): update Switchboard first", e.Have, e.Want)
}

func checkSchemaVersion(db *sql.DB) error {
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return err
	}
	if v > SchemaVersion() {
		return &ErrNewerSchema{Have: v, Want: SchemaVersion()}
	}
	return nil
}
