package store

import (
	"database/sql"
	"fmt"
	"html"
	"strings"
)

// ArtifactTitle is an artifact's title as it is stored: plain text on one line (white space
// collapsed and trimmed). An html artifact (a page, a design canvas) is named by agents as
// its <title> is written, entities and all ("Login · mobile &amp; desktop"): those are
// decoded, so the lists, the "#" picker and the API show the text and not its markup. The
// pages write it escaped again (core expandCanvas, PlanPage).
func ArtifactTitle(kind, title string) string {
	if kind == "html" && strings.Contains(title, "&") {
		title = html.UnescapeString(title)
	}
	return strings.Join(strings.Fields(title), " ")
}

// unescapeArtifactTitles fixes, once, the html artifacts stored before ArtifactTitle with
// entities in their titles. The number of titles changed.
func unescapeArtifactTitles(db *sql.DB) (int, error) {
	var done string
	if db.QueryRow(`SELECT value FROM settings WHERE key='artifact_titles_unescaped'`).Scan(&done) == nil {
		return 0, nil
	}
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	rows, err := tx.Query(`SELECT id,title FROM artifacts WHERE kind='html' AND title LIKE '%&%;%'`)
	if err != nil {
		return 0, err
	}
	fixed := map[string]string{}
	for rows.Next() {
		var id, title string
		if err := rows.Scan(&id, &title); err != nil {
			rows.Close()
			return 0, err
		}
		if t := ArtifactTitle("html", title); t != title {
			fixed[id] = t
		}
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	for id, t := range fixed {
		if _, err := tx.Exec(`UPDATE artifacts SET title=? WHERE id=?`, t, id); err != nil {
			return 0, fmt.Errorf("artifact %s: %w", id, err)
		}
	}
	if _, err := tx.Exec(`INSERT OR REPLACE INTO settings(key,value) VALUES('artifact_titles_unescaped','1')`); err != nil {
		return 0, err
	}
	return len(fixed), tx.Commit()
}
