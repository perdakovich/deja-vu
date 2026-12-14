package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/vshulcz/deja-vu/internal/index"
)

func TestFilterToolExperienceItemsSkipsGenericStopwordsUnlessFileMatched(t *testing.T) {
	items := []index.ExperienceItem{
		{Kind: index.ExperienceAbandoned, Subject: "ALL", Why: "do not pass ALL", SessionID: "s1", ShortID: "s1"},
		{Kind: index.ExperienceAbandoned, Subject: "git", Why: "avoid raw git", SessionID: "s2", ShortID: "s2"},
		{Kind: index.ExperienceAbandoned, Subject: "live", Why: "live reload flaky", SessionID: "s3", ShortID: "s3"},
		{Kind: index.ExperienceAbandoned, Subject: "timeout", Why: "timeout too low", Files: []string{"internal/net/dial.go"}, SessionID: "s4", ShortID: "s4"},
		{Kind: index.ExperienceAbandoned, Subject: "inspect", Why: "inspect output huge", SessionID: "s5", ShortID: "s5"},
		{Kind: index.ExperienceAbandoned, Subject: "bullmq", Replacement: "pg_outbox", Why: "Redis OOM", SessionID: "s6", ShortID: "s6"},
		{Kind: index.ExperienceAbandoned, Subject: "std::sync::RwLock", Replacement: "tokio::sync::RwLock", Why: "blocks executor", SessionID: "s7", ShortID: "s7"},
		{Kind: index.ExperienceSettled, Subject: "custom timeout policy", Why: "use 5s dial timeout", SessionID: "s8", ShortID: "s8"},
	}

	// On an unrelated command, only specific/multi-word subjects survive.
	cmdKept := filterToolExperienceItems(items, "", "go test ./... && timeout 30 ./run")
	gotSubjects := make([]string, 0, len(cmdKept))
	for _, it := range cmdKept {
		gotSubjects = append(gotSubjects, it.Subject)
	}
	for _, banned := range []string{"ALL", "git", "live", "timeout", "inspect"} {
		for _, got := range gotSubjects {
			if strings.EqualFold(got, banned) {
				t.Fatalf("generic stopword %q should be skipped on unrelated command, got %v", banned, gotSubjects)
			}
		}
	}
	if len(gotSubjects) != 3 {
		t.Fatalf("expected 3 specific subjects (bullmq, std::sync::RwLock, custom timeout policy), got %v", gotSubjects)
	}

	// When editing the exact file attached to "timeout", it is allowed.
	fileKept := filterToolExperienceItems(items, "/repo/internal/net/dial.go", "")
	foundTimeout := false
	for _, it := range fileKept {
		if it.Subject == "timeout" {
			foundTimeout = true
		}
		if it.Subject == "ALL" || it.Subject == "git" || it.Subject == "live" || it.Subject == "inspect" {
			t.Fatalf("unrelated generic stopword %q leaked on file match", it.Subject)
		}
	}
	if !foundTimeout {
		t.Fatalf("file-matched experience item 'timeout' should be kept when editing internal/net/dial.go")
	}

	// When a command explicitly touches the file attached to "timeout", it is allowed.
	cmdFileKept := filterToolExperienceItems(items, "", "go test internal/net/dial.go")
	foundCmdTimeout := false
	for _, it := range cmdFileKept {
		if it.Subject == "timeout" {
			foundCmdTimeout = true
		}
	}
	if !foundCmdTimeout {
		t.Fatalf("file-matched experience item 'timeout' should be kept when command names internal/net/dial.go")
	}
}

func TestIsGenericToolExperienceSubject(t *testing.T) {
	for _, generic := range []string{
		"all", "ALL", "git", "live", "timeout", "inspect", "test", "run",
		"build", "check", "status", "diff", "log", "main", "init",
		"config", "cache", "index", "search", "read", "write", "edit", "go",
	} {
		if !isGenericToolExperienceSubject(generic) {
			t.Errorf("isGenericToolExperienceSubject(%q) = false, want true", generic)
		}
	}
	for _, specific := range []string{
		"bullmq", "pgbouncer", "httpretry_v1", "std::sync::RwLock",
		"mergiraf", "index.db.hookcache", "custom timeout", "全局锁",
	} {
		if isGenericToolExperienceSubject(specific) {
			t.Errorf("isGenericToolExperienceSubject(%q) = true, want false", specific)
		}
	}
}

func TestClaimToolExperienceCardStatusDeduplicatesByExperienceIDInHookseen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "index.db")
	firstItem := index.ExperienceItem{
		Kind:      index.ExperienceAbandoned,
		Subject:   "bullmq",
		Why:       "Redis OOM on batch",
		SessionID: "sess-exp-abc12345",
		ShortID:   "sess-exp",
	}
	secondSameSession := index.ExperienceItem{
		Kind:      index.ExperienceAbandoned,
		Subject:   "ioredis_cluster",
		Why:       "same session secondary note",
		SessionID: "sess-exp-abc12345",
		ShortID:   "sess-exp",
	}
	thirdOtherSession := index.ExperienceItem{
		Kind:      index.ExperienceSettled,
		Subject:   "pg_outbox",
		Why:       "use Postgres transactional outbox",
		SessionID: "sess-exp-def67890",
		ShortID:   "sess-def",
	}

	card1, skipped1 := claimToolExperienceCardStatus(dir, "live-sess-1", []index.ExperienceItem{firstItem}, nil)
	if card1 == "" || skipped1 || !strings.Contains(card1, "bullmq") {
		t.Fatalf("first claim = (%q, %v), want bullmq card", card1, skipped1)
	}

	// Same experience session ID must be suppressed within the same live session.
	card2, skipped2 := claimToolExperienceCardStatus(dir, "live-sess-1", []index.ExperienceItem{secondSameSession}, nil)
	if card2 != "" || !skipped2 {
		t.Fatalf("same experience SessionID should be deduped via .hookseen, got (%q, %v)", card2, skipped2)
	}

	// Distinct experience session ID still fires once.
	card3, skipped3 := claimToolExperienceCardStatus(dir, "live-sess-1", []index.ExperienceItem{thirdOtherSession}, nil)
	if card3 == "" || skipped3 || !strings.Contains(card3, "pg_outbox") {
		t.Fatalf("distinct experience SessionID should fire, got (%q, %v)", card3, skipped3)
	}

	// Re-checking in a different live session still works.
	cardOther, _ := claimToolExperienceCardStatus(dir, "live-sess-2", []index.ExperienceItem{firstItem}, nil)
	if cardOther == "" || !strings.Contains(cardOther, "bullmq") {
		t.Fatalf("different live session should receive bullmq card, got %q", cardOther)
	}
}
