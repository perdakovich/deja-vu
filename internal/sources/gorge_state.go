package sources

import (
	"os"
	"strings"
)

// GorgeStateEntity holds the container and account metadata extracted read-only
// from a Gorge state.sqlite entities row.
type GorgeStateEntity struct {
	EntityID      string `json:"entity_id"`
	Account       string `json:"account"`
	CookieStoreID string `json:"cookie_store_id"`
}

// GorgeStateStamp returns a fast file+WAL stamp for db so callers can cache
// parsed Gorge entity mappings across lookups and invalidate on WAL writes.
func GorgeStateStamp(db string) (string, bool) {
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

// ReadGorgeStateEntities queries gemini.google.com and ai-mode.google.com rows
// from Gorge's state.sqlite read-only without mutating the database or its -shm/-wal.
func ReadGorgeStateEntities(db string) ([]GorgeStateEntity, error) {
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
		`'entity_id',cast(entity_id as text),` +
		`'account',case when json_valid(site_meta_json) then coalesce(cast(json_extract(site_meta_json,'$.account') as text),'') else '' end,` +
		`'cookie_store_id',case when json_valid(site_meta_json) then coalesce(cast(json_extract(site_meta_json,'$.cookie_store_id') as text),'') else '' end` +
		`) from entities where domain in ('gemini.google.com','ai-mode.google.com') order by updated_at_ms desc, domain asc, entity_id asc`
	raw, err := sqliteOutput(db, query)
	if err != nil {
		return nil, err
	}
	return sqliteObjects[GorgeStateEntity](raw)
}
