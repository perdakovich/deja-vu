package sources

import (
	"os"
	"strings"
)

// T3ProjectRow holds a registered project read read-only from T3 Code's
// statev2.sqlite projection_projects table.
type T3ProjectRow struct {
	ID            string `json:"project_id"`
	Title         string `json:"title"`
	WorkspaceRoot string `json:"workspace_root"`
}

// T3StateStamp returns a fast file+WAL stamp for T3 Code's statev2.sqlite so
// callers can cache parsed project rows and invalidate on writes.
func T3StateStamp(db string) (string, bool) {
	db = strings.TrimSpace(db)
	if db == "" {
		return "", false
	}
	fi, err := os.Stat(db)
	if err != nil || fi.IsDir() || fi.Size() == 0 {
		return "", false
	}
	return sqliteFileStamp(db)
}

// ReadT3Projects queries projection_projects from T3 Code's statev2.sqlite
// read-only without mutating the database or its -shm/-wal sidecars.
func ReadT3Projects(db string) ([]T3ProjectRow, error) {
	db = strings.TrimSpace(db)
	if db == "" {
		return nil, os.ErrNotExist
	}
	fi, err := os.Stat(db)
	if err != nil {
		return nil, err
	}
	if fi.IsDir() || fi.Size() == 0 {
		return nil, nil
	}
	const query = `select json_object(` +
		`'project_id',cast(project_id as text),` +
		`'title',coalesce(cast(title as text),''),` +
		`'workspace_root',coalesce(cast(workspace_root as text),'')` +
		`) from projection_projects where deleted_at is null order by lower(coalesce(title,'')), project_id`
	raw, err := sqliteOutput(db, query)
	if err != nil {
		// Only fall back when the schema lacks deleted_at; never double-wait on
		// transient SQLITE_BUSY or I/O errors.
		lowErr := strings.ToLower(err.Error())
		if !strings.Contains(lowErr, "no such column") && !strings.Contains(lowErr, "deleted_at") {
			return nil, err
		}
		const fallbackQuery = `select json_object(` +
			`'project_id',cast(project_id as text),` +
			`'title',coalesce(cast(title as text),''),` +
			`'workspace_root',coalesce(cast(workspace_root as text),'')` +
			`) from projection_projects order by lower(coalesce(title,'')), project_id`
		raw, err = sqliteOutput(db, fallbackQuery)
		if err != nil {
			return nil, err
		}
	}
	return sqliteObjects[T3ProjectRow](raw)
}
