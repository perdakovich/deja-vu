package inspect

import (
	"fmt"
	"strings"

	"github.com/vshulcz/deja-vu/internal/cliarg"
)

func parseTarget(raw string) (TargetInfo, error) {
	trimmed := cliarg.CleanSelector(raw)
	if trimmed == "" {
		return TargetInfo{}, fmt.Errorf("target required")
	}
	body := trimmed
	if after, ok := strings.CutPrefix(body, "deja://session/"); ok {
		body = strings.TrimSpace(after)
	} else if after, ok := strings.CutPrefix(body, "deja://"); ok {
		body = strings.TrimSpace(after)
	}
	if body == "" {
		return TargetInfo{Raw: raw}, fmt.Errorf("invalid target %q", raw)
	}
	if idx := strings.IndexByte(body, ':'); idx >= 0 {
		h := strings.TrimSpace(body[:idx])
		id := strings.TrimSpace(body[idx+1:])
		if h == "" || id == "" {
			return TargetInfo{Raw: raw}, fmt.Errorf("invalid target %q", raw)
		}
		return TargetInfo{Raw: raw, Harness: h, ID: id}, nil
	}
	return TargetInfo{Raw: raw, ID: body}, nil
}
