package serve

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/index"
)

func TestParseQueryAndFacetRules(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	rules := normalizeFacetRules(FacetRules{
		Aliases: map[string]string{
			"host:192.168.1.133": "host:jenkem",
			"py":                 "python",
			"loop-a":             "loop-b",
			"loop-b":             "loop-a",
		},
		Implies: map[string][]string{
			"host:jenkem": {"repo:apinet"},
			"repo:apinet": {"kind:edits", "host:jenkem"},
		},
	})

	pq := ParseQuery(`apinet +host:192.168.1.133 -harness:claude lang:py since:7d "streaming bug" relay/pseudo_error.go:43`, now, rules)
	if pq.FreeText != `apinet "streaming bug" relay/pseudo_error.go:43` {
		t.Fatalf("FreeText = %q", pq.FreeText)
	}
	if !slices.Contains(pq.Phrases, "streaming bug") {
		t.Fatalf("Phrases = %v, want streaming bug", pq.Phrases)
	}
	if pq.SinceRaw != "7d" || !pq.SinceTime.Equal(now.AddDate(0, 0, -7)) {
		t.Fatalf("Since = (%q, %v)", pq.SinceRaw, pq.SinceTime)
	}
	wantFacets := []ActiveFacet{
		{Namespace: "host", Value: "jenkem", Negated: false, Token: "host:jenkem"},
		{Namespace: "harness", Value: "claude", Negated: true, Token: "-harness:claude"},
		{Namespace: "lang", Value: "python", Negated: false, Token: "lang:python"},
	}
	if !slices.Equal(pq.ActiveFacets, wantFacets) {
		t.Fatalf("ActiveFacets = %#v, want %#v", pq.ActiveFacets, wantFacets)
	}

	// Cycle guard on aliases & implications.
	ns, val := rules.resolveAlias("repo", "loop-a")
	if ns != "repo" || val == "" {
		t.Fatalf("resolveAlias loop returned (%q, %q)", ns, val)
	}
	expanded := rules.expandImplications([]string{"host:jenkem"})
	if !slices.Contains(expanded, "repo:apinet") || !slices.Contains(expanded, "kind:edits") {
		t.Fatalf("expandImplications = %v", expanded)
	}

	// Verify since: date & unit formats.
	cases := []struct {
		raw  string
		want string
	}{
		{"since:2026-10-01", "2026-10-01"},
		{"since:24h", "24h"},
		{"since:2w", "2w"},
		{"since:1m", "1m"},
		{"since:bogus", ""},
	}
	for _, tc := range cases {
		got := ParseQuery(tc.raw, now, FacetRules{})
		if got.SinceRaw != tc.want {
			t.Errorf("ParseQuery(%q).SinceRaw = %q, want %q", tc.raw, got.SinceRaw, tc.want)
		}
	}

	// Empty query & unclosed quote edge cases.
	if empty := ParseQuery("   ", now, rules); empty.FreeText != "" || len(empty.Terms) != 0 {
		t.Fatalf("empty query = %#v", empty)
	}
	unclosed := ParseQuery(`"unclosed phrase`, now, rules)
	if len(unclosed.Phrases) != 1 || unclosed.Phrases[0] != "unclosed phrase" {
		t.Fatalf("unclosed quote phrases = %v", unclosed.Phrases)
	}
}

func TestLoadFacetRulesFromFileAndConfigHome(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("USERPROFILE", tmp)
	cfgHome := filepath.Join(tmp, "xdg")
	t.Setenv("XDG_CONFIG_HOME", cfgHome)

	cfgFile := filepath.Join(cfgHome, "deja", "facets.json")
	if err := os.MkdirAll(filepath.Dir(cfgFile), 0o755); err != nil {
		t.Fatal(err)
	}
	data := `{"aliases":{"host:192.168.1.133":"host:jenkem","ts":"ts"},"implies":{"host:jenkem":["repo:apinet"]}}`
	if err := os.WriteFile(cfgFile, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	r := loadFacetRules("")
	if r.Aliases["host:192.168.1.133"] != "host:jenkem" {
		t.Fatalf("loaded aliases = %#v", r.Aliases)
	}
	if !slices.Contains(r.Implies["host:jenkem"], "repo:apinet") {
		t.Fatalf("loaded implies = %#v", r.Implies)
	}

	// Explicit invalid JSON degrades cleanly to empty rules.
	bad := filepath.Join(tmp, "bad.json")
	if err := os.WriteFile(bad, []byte("{bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := loadFacetRules(bad); len(got.Aliases) != 0 || len(got.Implies) != 0 {
		t.Fatalf("bad rules = %#v", got)
	}
}

func TestExtractHostsFromCommands(t *testing.T) {
	rules := normalizeFacetRules(FacetRules{
		Aliases: map[string]string{
			"host:192.168.1.133": "host:jenkem",
		},
	})
	cmds := []string{
		`ssh -p 2222 -i ~/.ssh/id_ed25519 -o StrictHostKeyChecking=no root@apinet "systemctl status new-api"`,
		`sudo timeout 10 ssh john@192.168.1.133 'journalctl -n 20' && scp -P 22 local.go prod-box:/srv/app/`,
		`rsync -avz ./dist/ prox:/var/www/ && gb-desktop --remote korol list`,
		`gb-desktop --remote=build01.lan status`,
		`ssh localhost ls; ssh 127.0.0.1 id; ssh 10.0.0.5 uptime; ssh -v $TARGET_HOST; ssh <placeholder>`,
		`ssh -- bastion.internal uptime`,
		`curl http://127.0.0.1:8080/health`,
	}
	got := extractHostsFromCommands(cmds, rules)
	want := []string{"apinet", "bastion.internal", "build01.lan", "jenkem", "korol", "prod-box", "prox"}
	if !slices.Equal(got, want) {
		t.Fatalf("extractHostsFromCommands = %v, want %v", got, want)
	}
}

func TestExtractSessionFacetsAndTransducers(t *testing.T) {
	rules := normalizeFacetRules(FacetRules{
		Implies: map[string][]string{
			"host:jenkem": {"repo:apinet"},
		},
	})
	meta := index.SessionMeta{
		ID:      "sess-1",
		Harness: "antigravity",
		Project: "tmp/ai",
		From:    "archbox",
		SessionDerived: index.SessionDerived{Touched: []string{
			"/home/dev/Projects/apinet/relay/helper/pseudo_error.go",
			"/home/dev/Projects/apinet/scripts/eval_replay.py",
			"/root/gateway/Dockerfile",
			"/home/dev/Projects/apinet/Makefile",
		}},
		Lifecycle: "accepted",
	}
	facets, primaryRepo := extractSessionFacets(meta, []string{"ssh apinet uptime", "ssh jenkem status"}, false, true, 3, rules)
	if primaryRepo != "apinet" {
		t.Fatalf("primaryRepo = %q, want apinet", primaryRepo)
	}
	for _, want := range []string{
		"repo:apinet",
		"repo:gateway",
		"host:apinet",
		"host:jenkem",
		"host:archbox",
		"harness:antigravity",
		"lang:go",
		"lang:python",
		"lang:docker",
		"lang:make",
		"kind:edits",
		"kind:swarm",
		"kind:notes",
		"kind:preserved",
	} {
		if !slices.Contains(facets, want) {
			t.Errorf("facets %v missing %q", facets, want)
		}
	}
	if slices.Contains(facets, "repo:tmp-ai") {
		t.Errorf("blocked umbrella workspace pseudo-repo 'repo:tmp-ai' must not be emitted: %v", facets)
	}

	// ToolCalls edit signal even when Touched is empty.
	metaEdits := index.SessionMeta{
		ID:        "sess-2",
		Harness:   "claude",
		Project:   "Projects/deja-vu",
		ToolCalls: map[string]int{"edit_file": 2},
	}
	f2, repo2 := extractSessionFacets(metaEdits, nil, true, false, 0, FacetRules{})
	if repo2 != "deja-vu" {
		t.Fatalf("repo2 = %q, want deja-vu", repo2)
	}
	if !slices.Contains(f2, "kind:edits") || !slices.Contains(f2, "kind:spawned") {
		t.Fatalf("f2 = %v, want kind:edits and kind:spawned", f2)
	}

	// Additional repoSlugFromProject & skipShellWrappers edge cases.
	if repoSlugFromProject("") != "" {
		t.Fatal("empty project slug should be empty")
	}
	if repoSlugFromProject("home/users/tmp") != "tmp" {
		t.Fatalf("generic fallback = %q", repoSlugFromProject("home/users/tmp"))
	}
	if repoSlugFromProject("foo/.hidden/bar") != "bar" {
		t.Fatalf("hidden dir slug = %q", repoSlugFromProject("foo/.hidden/bar"))
	}
	if got := extractHostsFromCommands([]string{"$ FOO=1 ssh -o BatchMode=yes apinet uptime"}, FacetRules{}); !slices.Equal(got, []string{"apinet"}) {
		t.Fatalf("prompt+env ssh host = %v", got)
	}
	if namespaceOrder("unknown") != 5 {
		t.Fatal("unknown namespace order should be 5")
	}

	// Regression (#44.1): leaf filenames like src/index.ts or src/core.js must
	// never be emitted as repo: facets, while real ~/src/<repo>/... & Projects/<repo>/... are kept.
	repos := extractReposFromPaths([]string{
		"src/index.ts",
		"src/core.js",
		"/app/src/utils/index.js",
		"/home/dev/Projects/apinet/src/index.ts",
		"/home/dev/src/mytool/main.go",
		"~/src/othertool/lib.rs",
		"/root/index.ts/weird",
	})
	for _, bad := range []string{"index.ts", "core.js", "index.js", "utils"} {
		if slices.Contains(repos, bad) {
			t.Errorf("extractReposFromPaths leaked non-repo %q in %v", bad, repos)
		}
	}
	for _, want := range []string{"apinet", "mytool", "othertool"} {
		if !slices.Contains(repos, want) {
			t.Errorf("extractReposFromPaths missing %q in %v", want, repos)
		}
	}
}
