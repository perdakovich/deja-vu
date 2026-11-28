package embed

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/vshulcz/deja-vu/internal/testenv"
)

// TestMain isolates internal/embed tests from the developer's ambient XDG_*
// directories and DEJA_EMBED_* shell configuration (#4405, #4178).
func TestMain(m *testing.M) {
	root, err := os.MkdirTemp("", "deja-embed-test-")
	if err != nil {
		panic(err)
	}
	testenv.Scrub(map[string]string{
		"HOME":            root,
		"USERPROFILE":     root,
		"APPDATA":         filepath.Join(root, "AppData", "Roaming"),
		"LOCALAPPDATA":    filepath.Join(root, "AppData", "Local"),
		"XDG_DATA_HOME":   "",
		"XDG_CONFIG_HOME": "",
		"XDG_CACHE_HOME":  "",
	})
	code := m.Run()
	_ = os.RemoveAll(root)
	os.Exit(code)
}
