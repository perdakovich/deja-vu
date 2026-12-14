package digest

import (
	"strings"
	"testing"
)

func TestExtractWebChatSourcesAndStripArtifacts(t *testing.T) {
	raw := "<details><summary>Deep Research thinking process</summary>\ninternal scratchpad reasoning\n</details>\n\n" +
		"b;placeholder1b;_5YIea-yQHML_7_UP3puR2Ao_170;571;\n" +
		"0;100;0;5e;\n" +
		"Upstream systemd 259 added experimental musl support via `-Dlibc=musl`.\n\n" +
		"Sources:\n" +
		"- [make systemd more musl friendly · Issue #37779 - GitHub](https://github.com/systemd/systemd/issues/37779) `(github.com)` — richfelker commented...\n" +
		"- [musl - The Void Linux Handbook](https://docs.voidlinux.org/installation/musl.html) `(docs.voidlinux.org)` — musl is a libc...\n" +
		"- [make systemd more musl friendly](https://github.com/systemd/systemd/issues/37779)\n" +
		"- https://catfox.life/2024/09/05/porting-systemd-to-musl-libc-powered-linux/\n"

	refs := ExtractWebChatSources(raw)
	if len(refs) != 3 {
		t.Fatalf("ExtractWebChatSources returned %d refs, want 3: %#v", len(refs), refs)
	}
	if refs[0].URL != "https://github.com/systemd/systemd/issues/37779" || refs[0].Domain != "github.com" {
		t.Errorf("refs[0] = %#v, want systemd issue on github.com", refs[0])
	}
	if refs[1].Domain != "docs.voidlinux.org" || !strings.Contains(refs[1].Title, "Void Linux Handbook") {
		t.Errorf("refs[1] = %#v, want docs.voidlinux.org handbook", refs[1])
	}
	if refs[2].URL != "https://catfox.life/2024/09/05/porting-systemd-to-musl-libc-powered-linux/" || refs[2].Domain != "catfox.life" {
		t.Errorf("refs[2] = %#v, want bare catfox.life url", refs[2])
	}

	cleaned := StripWebChatArtifacts(raw)
	if !strings.Contains(cleaned, "Upstream systemd 259 added experimental musl support") {
		t.Fatalf("cleaned text lost substantive answer:\n%s", cleaned)
	}
	for _, bad := range []string{
		"internal scratchpad reasoning",
		"placeholder1b",
		"0;100;0;5e;",
		"Sources:",
		"richfelker commented",
	} {
		if strings.Contains(cleaned, bad) {
			t.Errorf("cleaned text leaked %q:\n%s", bad, cleaned)
		}
	}
}
