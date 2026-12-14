package sources

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vshulcz/deja-vu/internal/model"
)

func TestParseDeepSeekSeededForkSkipsPreForkCopiedEvents(t *testing.T) {
	const forkCreatedMS = int64(1790000010000)
	body := strings.Join([]string{
		`{"type":"session","version":4,"id":"session-fork-child-1","createdAt":1790000010000,"cwd":"/work/pgbouncer-lab","parentSession":"session-trunk-parent-1","isSeeded":true,"delegationDepth":0}`,
		`{"type":"user/message","seq":1,"time":1790000001000,"data":{"content":[{"type":"text","text":"trunkneedle opening prompt"}],"source":{"kind":"user"},"role":"user"}}`,
		`{"type":"session/title","seq":2,"time":1790000001500,"data":{"title":"trunk copied title","source":{"kind":"fallback"}}}`,
		`{"type":"assistant/chunk","seq":3,"time":1790000002000,"data":{"turn":1,"step":1,"chunk":{"type":"text-delta","text":"trunkdelta "}}}`,
		`{"type":"text-chunks","seq0":4,"time0":1790000003000,"data":{"turn":1,"step":1,"index":0,"dt":[50,50],"texts":["trunkpacked1 ","trunkpacked2"]}}`,
		`{"type":"assistant/message","seq":7,"time":1790000004000,"data":{"turn":1,"step":1,"message":{"role":"assistant","content":[{"type":"text","text":"trunkanswer from parent"}],"source":{"kind":"model"}}}}`,
		`{"type":"tool/call","seq":8,"time":1790000005000,"data":{"turn":1,"step":1,"callId":"c_pre","name":"edit","arguments":"{\"file_path\":\"/work/pgbouncer-lab/trunk.go\",\"old_string\":\"old\",\"new_string\":\"new\"}"}}`,
		`{"type":"tool/result","seq":9,"time":1790000006000,"data":{"turn":1,"step":1,"message":{"role":"tool","source":{"kind":"tool","callId":"c_pre"},"content":[{"type":"text","text":"trunktool updated trunk.go"}]}}}`,
		`{"type":"step/end","seq":10,"time":1790000007000,"data":{"turn":1,"step":1}}`,
		`{"type":"turn/end","seq":11,"time":1790000007001,"data":{"turn":1}}`,
		`{"type":"session/end-seed","seq":12,"time":1790000010001,"data":{}}`,
		`{"type":"compaction/prune","seq":13,"time":1790000010002,"data":{"callId":"c_pre"}}`,
		`{"type":"tool/result","seq":14,"time":1790000010003,"data":{"turn":1,"step":1,"message":{"role":"tool","source":{"kind":"tool","callId":"c_pre"},"content":[{"type":"text","text":"trunkpruned parent tool output"}]}}}`,
		`{"type":"user/message","seq":15,"time":1790000010000,"data":{"content":[{"type":"text","text":"forkbranch exact boundary question"}],"source":{"kind":"user"},"role":"user"}}`,
		`{"type":"tool/call","seq":14,"time":1790000012000,"data":{"turn":2,"step":1,"callId":"c_post","name":"bash","arguments":"{\"command\":\"go test ./fork/...\"}"}}`,
		`{"type":"tool/result","seq":15,"time":1790000013000,"data":{"turn":2,"step":1,"message":{"role":"tool","source":{"kind":"tool","callId":"c_post"},"content":[{"type":"text","text":"ok\tfork\t0.02s"}]}}}`,
		`{"type":"text-chunks","seq0":16,"time0":1790000014000,"data":{"turn":2,"step":2,"index":0,"dt":[20,20],"texts":["forkstream ","complete"]}}`,
		`{"type":"turn/end","seq":19,"time":1790000015000,"data":{"turn":2}}`,
	}, "\n") + "\n"

	path := writeDeepSeekSession(t, t.TempDir(), "fork-child-1", body, false)
	ss, err := ParseDeepSeekFile(path)
	if err != nil {
		t.Fatalf("ParseDeepSeekFile: %v", err)
	}
	if len(ss) != 1 {
		t.Fatalf("len(ss) = %d, want 1", len(ss))
	}
	s := ss[0]
	if s.ID != "fork-child-1" {
		t.Errorf("ID = %q, want fork-child-1", s.ID)
	}
	if s.Kind != model.KindFork || s.Parent != "trunk-parent-1" {
		t.Errorf("Kind/Parent = %q/%q, want %q/%q", s.Kind, s.Parent, model.KindFork, "trunk-parent-1")
	}
	if s.IsSpawned() {
		t.Errorf("KindFork session must not report IsSpawned() == true")
	}
	if s.Title != "" {
		t.Errorf("Title = %q, want empty when only pre-fork copied session/title was present", s.Title)
	}
	wantStart := time.UnixMilli(forkCreatedMS)
	if !s.Started.Equal(wantStart) {
		t.Errorf("Started = %v, want forkCreatedAt %v", s.Started, wantStart)
	}
	wantUpdated := time.UnixMilli(1790000014000)
	if !s.Updated.Equal(wantUpdated) {
		t.Errorf("Updated = %v, want %v", s.Updated, wantUpdated)
	}

	for _, m := range s.Messages {
		for _, leaked := range []string{"trunkneedle", "trunkdelta", "trunkpacked", "trunkanswer", "trunk.go", "trunktool", "trunkpruned"} {
			if strings.Contains(m.Text, leaked) {
				t.Errorf("pre-fork copied content %q leaked into child fork message: %+v", leaked, m)
			}
		}
	}

	gotRoles := make([]string, 0, len(s.Messages))
	for _, m := range s.Messages {
		gotRoles = append(gotRoles, m.Role+":"+m.Text)
	}
	wantRoles := []string{
		"user:forkbranch exact boundary question",
		RoleCommand + ":$ go test ./fork/...  → exit 0",
		RoleToolOutput + ":ok\tfork\t0.02s",
		"assistant:forkstream complete",
	}
	if strings.Join(gotRoles, "|") != strings.Join(wantRoles, "|") {
		t.Fatalf("messages = %v, want %v", gotRoles, wantRoles)
	}
}

func TestParseDeepSeekSeededForkKeepsPostForkTitleAndHandlesEmptyFork(t *testing.T) {
	t.Run("seeded fork without post-fork turns returns empty", func(t *testing.T) {
		body := strings.Join([]string{
			`{"type":"session","version":3,"id":"session-empty-fork","createdAt":1790000010000,"cwd":"/work/app","parentSession":"session-trunk-1","isSeeded":true,"delegationDepth":0}`,
			`{"type":"user/message","seq":1,"time":1790000001000,"data":{"content":[{"type":"text","text":"copied parent question"}],"source":{"kind":"user"},"role":"user"}}`,
			`{"type":"assistant/message","seq":2,"time":1790000002000,"data":{"turn":1,"step":1,"message":{"role":"assistant","content":[{"type":"text","text":"copied parent answer"}],"source":{"kind":"model"}}}}`,
			`{"type":"session/end-seed","seq":3,"time":1790000010001,"data":{}}`,
			`{"type":"session/title","seq":4,"time":1790000010035,"data":{"title":"Parent title (1)","source":{"kind":"user"}}}`,
		}, "\n") + "\n"

		path := writeDeepSeekSession(t, t.TempDir(), "empty-fork", body, false)
		ss, err := ParseDeepSeekFile(path)
		if err != nil {
			t.Fatalf("ParseDeepSeekFile: %v", err)
		}
		if len(ss) != 0 {
			t.Fatalf("expected 0 sessions when seeded fork has no post-fork turns, got %+v", ss)
		}
	})

	t.Run("seeded fork keeps post-fork title", func(t *testing.T) {
		body := strings.Join([]string{
			`{"type":"session","version":3,"id":"session-titled-fork","createdAt":1790000010000,"cwd":"/work/app","parentSession":"session-trunk-1","isSeeded":true,"delegationDepth":0}`,
			`{"type":"session/title","seq":1,"time":1790000001000,"data":{"title":"Old trunk title"}}`,
			`{"type":"user/message","seq":2,"time":1790000002000,"data":{"content":[{"type":"text","text":"copied turn"}],"source":{"kind":"user"},"role":"user"}}`,
			`{"type":"session/title","seq":3,"time":1790000010050,"data":{"title":"Renamed fork branch"}}`,
			`{"type":"user/message","seq":4,"time":1790000011000,"data":{"content":[{"type":"text","text":"new turn in fork"}],"source":{"kind":"user"},"role":"user"}}`,
		}, "\n") + "\n"

		path := writeDeepSeekSession(t, t.TempDir(), "titled-fork", body, false)
		ss, err := ParseDeepSeekFile(path)
		if err != nil || len(ss) != 1 {
			t.Fatalf("ParseDeepSeekFile = (%v, %v), want 1 session", ss, err)
		}
		if ss[0].Title != "Renamed fork branch" {
			t.Errorf("Title = %q, want %q", ss[0].Title, "Renamed fork branch")
		}
		if len(ss[0].Messages) != 1 || ss[0].Messages[0].Text != "new turn in fork" {
			t.Errorf("Messages = %+v, want only post-fork turn", ss[0].Messages)
		}
	})
}

func TestParseDeepSeekForkAndSubagentLineageVariants(t *testing.T) {
	cases := []struct {
		name      string
		header    string
		events    string
		wantKind  string
		wantPar   string
		wantMsgs  int
		wantStart int64
	}{
		{
			name:      "unseeded manual fork preserves lineage and messages",
			header:    `{"type":"session","version":4,"id":"session-unseeded-fork","createdAt":1790000010000,"cwd":"/work/app","parentSession":"session-parent-u","isSeeded":false,"delegationDepth":0}`,
			events:    `{"type":"user/message","seq":1,"time":1790000010100,"data":{"content":[{"type":"text","text":"fresh fork turn"}],"source":{"kind":"user"},"role":"user"}}`,
			wantKind:  model.KindFork,
			wantPar:   "parent-u",
			wantMsgs:  1,
			wantStart: 1790000010000,
		},
		{
			name:   "seeded subagent stays KindSubagent and keeps seeded context",
			header: `{"type":"session","version":3,"id":"session-sub-seeded","createdAt":1790000010000,"cwd":"/work/app","parentSession":"session-parent-sub","isSeeded":true,"origin":"subagent","delegationDepth":1}`,
			events: strings.Join([]string{
				`{"type":"user/message","seq":1,"time":1790000005000,"data":{"content":[{"type":"text","text":"pre-spawn context"}],"source":{"kind":"user"},"role":"user"}}`,
				`{"type":"user/message","seq":2,"time":1790000010500,"data":{"content":[{"type":"text","text":"subagent task"}],"source":{"kind":"user"},"role":"user"}}`,
			}, "\n"),
			wantKind:  model.KindSubagent,
			wantPar:   "parent-sub",
			wantMsgs:  2,
			wantStart: 1790000005000,
		},
		{
			name:      "self-parenting header ignored",
			header:    `{"type":"session","version":4,"id":"session-self-id","createdAt":1790000010000,"cwd":"/work/app","parentSession":"session-self-id","isSeeded":true}`,
			events:    `{"type":"user/message","seq":1,"time":1790000005000,"data":{"content":[{"type":"text","text":"not skipped when self-parent"}],"source":{"kind":"user"},"role":"user"}}`,
			wantKind:  "",
			wantPar:   "",
			wantMsgs:  1,
			wantStart: 1790000005000,
		},
		{
			name:      "seeded fork without createdAt keeps transcript rather than guessing",
			header:    `{"type":"session","version":4,"id":"session-no-clock","cwd":"/work/app","parentSession":"bare-parent-id","isSeeded":true}`,
			events:    `{"type":"user/message","seq":1,"time":1790000005000,"data":{"content":[{"type":"text","text":"kept without fork clock"}],"source":{"kind":"user"},"role":"user"}}`,
			wantKind:  model.KindFork,
			wantPar:   "bare-parent-id",
			wantMsgs:  1,
			wantStart: 1790000005000,
		},
	}

	root := t.TempDir()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(root, strings.ReplaceAll(tc.name, " ", "_"))
			if mkErr := os.MkdirAll(dir, 0o755); mkErr != nil {
				t.Fatal(mkErr)
			}
			p := filepath.Join(dir, "session.v4.jsonl")
			if wrErr := os.WriteFile(p, []byte(tc.header+"\n"+tc.events+"\n"), 0o600); wrErr != nil {
				t.Fatal(wrErr)
			}
			ss, err := ParseDeepSeekFile(p)
			if err != nil || len(ss) != 1 {
				t.Fatalf("ParseDeepSeekFile = (%v, %v), want 1 session", ss, err)
			}
			s := ss[0]
			if s.Kind != tc.wantKind || s.Parent != tc.wantPar {
				t.Errorf("Kind/Parent = %q/%q, want %q/%q", s.Kind, s.Parent, tc.wantKind, tc.wantPar)
			}
			if len(s.Messages) != tc.wantMsgs {
				t.Errorf("len(Messages) = %d, want %d: %+v", len(s.Messages), tc.wantMsgs, s.Messages)
			}
			if !s.Started.Equal(time.UnixMilli(tc.wantStart)) {
				t.Errorf("Started = %v, want %v", s.Started, time.UnixMilli(tc.wantStart))
			}
		})
	}
}
