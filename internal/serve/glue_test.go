package serve

import "testing"

func TestCanonicalGlueFileKeyStripsWorktreeContainers(t *testing.T) {
	cases := []struct {
		name  string
		paths []string
		want  string
	}{
		{
			name: "two-segment repo path across main, t3, antigravity, and dot-wt",
			paths: []string{
				"/home/alice/src/github.com/example-org/deja-vu/pkg/foo.go",
				"/home/alice/.t3/worktrees/deja-vu/t3-deadbeef1234/pkg/foo.go",
				"/home/alice/.gemini/antigravity-cli/worktrees/deja-vu/wt-alpha/pkg/foo.go",
				"/home/alice/.local/state/agy-acp/gemini_home/antigravity-cli/worktrees/deja-vu/wt-beta/pkg/foo.go",
				"/home/alice/Projects/.deja-wt/feat-branch/pkg/foo.go",
			},
			want: "deja-vu/pkg/foo.go",
		},
		{
			name: "three-segment deep repo path across worktrees",
			paths: []string{
				"/home/alice/src/deja-vu/cmd/deja/hook_coord.go",
				"/home/alice/.t3/worktrees/deja-vu/t3-c1dfdfa3-b6acb61e79ff68d4/cmd/deja/hook_coord.go",
				"/home/alice/.gemini/antigravity-cli/worktrees/deja-vu/wt-1/cmd/deja/hook_coord.go",
			},
			want: "cmd/deja/hook_coord.go",
		},
		{
			name: "generic repo name inside t3 worktree",
			paths: []string{
				"/home/alice/src/orders-svc/api/handler.go",
				"/home/alice/.t3/worktrees/orders-svc/t3-a1b2c3d4/api/handler.go",
				"/home/alice/.gemini/antigravity-cli/worktrees/orders-svc/wt-2/api/handler.go",
			},
			want: "orders-svc/api/handler.go",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, p := range tc.paths {
				if got := canonicalGlueFileKey(p); got != tc.want {
					t.Errorf("canonicalGlueFileKey(%q) = %q, want %q", p, got, tc.want)
				}
			}
		})
	}
}
