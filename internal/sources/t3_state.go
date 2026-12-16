package sources

import (
	"os"
	"strings"
)

// T3ProjectRow holds a registered project read read-only from T3 Code's
// statev2.sqlite projection_projects table.
type T3ProjectRow struct {
	ID                    string `json:"project_id"`
	Title                 string `json:"title"`
	WorkspaceRoot         string `json:"workspace_root"`
	DefaultModelSelection string `json:"default_model_selection"`
}

// T3ModelSelectionRow holds a recent thread's provider/model selection read
// read-only from T3 Code's orchestration_v2_projection_threads table.
type T3ModelSelectionRow struct {
	ProjectID string `json:"project_id"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	CreatedBy string `json:"created_by"`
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
		`'workspace_root',coalesce(cast(workspace_root as text),''),` +
		`'default_model_selection',coalesce(cast(default_model_selection_json as text),'')` +
		`) from projection_projects where deleted_at is null order by lower(coalesce(title,'')), project_id`
	raw, err := sqliteOutput(db, query)
	if err != nil {
		lowErr := strings.ToLower(err.Error())
		if !strings.Contains(lowErr, "no such column") {
			return nil, err
		}
		const fallbackWithDeleted = `select json_object(` +
			`'project_id',cast(project_id as text),` +
			`'title',coalesce(cast(title as text),''),` +
			`'workspace_root',coalesce(cast(workspace_root as text),'')` +
			`) from projection_projects where deleted_at is null order by lower(coalesce(title,'')), project_id`
		raw, err = sqliteOutput(db, fallbackWithDeleted)
		if err != nil {
			lowErr = strings.ToLower(err.Error())
			if !strings.Contains(lowErr, "no such column") {
				return nil, err
			}
			const fallbackBare = `select json_object(` +
				`'project_id',cast(project_id as text),` +
				`'title',coalesce(cast(title as text),''),` +
				`'workspace_root',coalesce(cast(workspace_root as text),'')` +
				`) from projection_projects order by lower(coalesce(title,'')), project_id`
			raw, err = sqliteOutput(db, fallbackBare)
			if err != nil {
				return nil, err
			}
		}
	}
	return sqliteObjects[T3ProjectRow](raw)
}

// ReadT3RecentModelSelections reads the most recent non-subagent threads'
// provider/model selections from orchestration_v2_projection_threads read-only.
func ReadT3RecentModelSelections(db string) ([]T3ModelSelectionRow, error) {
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
		`'provider',coalesce(` +
		`nullif(trim(coalesce(cast(provider_instance_id as text),'')),''),` +
		`nullif(trim(coalesce(json_extract(payload_json,'$.modelSelection.providerInstanceId'),'')),''),` +
		`nullif(trim(coalesce(cast(default_provider as text),'')),'')` +
		`),` +
		`'model',trim(coalesce(json_extract(payload_json,'$.modelSelection.model'),'')),` +
		`'created_by',trim(coalesce(json_extract(payload_json,'$.createdBy'),''))` +
		`) from orchestration_v2_projection_threads ` +
		`where deleted_at is null and json_valid(payload_json) ` +
		`and coalesce(json_extract(payload_json,'$.lineage.relationshipToParent'),'') != 'subagent' ` +
		`and trim(coalesce(json_extract(payload_json,'$.modelSelection.model'),'')) != '' ` +
		`order by updated_at desc limit 32`
	raw, err := sqliteOutput(db, query)
	if err != nil {
		return nil, err
	}
	return sqliteObjects[T3ModelSelectionRow](raw)
}
