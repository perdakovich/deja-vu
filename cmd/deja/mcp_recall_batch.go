package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/vshulcz/deja-vu/internal/policy"
	"github.com/vshulcz/deja-vu/internal/search"
	"github.com/vshulcz/deja-vu/internal/usage"
)

type batchSubQuery struct {
	raw        string
	effectiveQ string
	ops        search.QueryOps
	harness    string
	project    string
	ranked     rankedRecall
	total      int
	sessionID  string
	directText string
	directSize int64
}

// callMCPRecallBatch executes multiple recall sub-queries (`qs[]`) in one
// framed 4 KB response, supporting independent inline operators per sub-query,
// deduplicating shared sessions across sub-queries, enforcing #6071 client
// project access per sub-query, and recording usage per sub-query so every
// usage event stays strictly within usage.EventRoom.
func callMCPRecallBatch(dir string, queries []string, a mcpRecallArgs, served *int) (string, error) {
	return callMCPRecallBatchFor(dir, queries, a, served, mcpActiveClientName(), mcpConnID())
}

const (
	batchSurfaceMCP = "mcp"
	batchSurfaceCLI = "cli"
)

func callMCPRecallBatchFor(dir string, queries []string, a mcpRecallArgs, served *int, clientName, connID string) (string, error) {
	return callRecallBatchInFor(dir, howCwd(), batchSurfaceMCP, policy.ActivationMCP, queries, a, served, clientName, connID)
}

func callRecallBatchInFor(dir, cwd, surface, activation string, queries []string, a mcpRecallArgs, served *int, clientName, connID string) (string, error) {
	isCLI := surface == batchSurfaceCLI
	if activation == "" {
		if isCLI {
			activation = policy.ActivationSearch
		} else {
			activation = policy.ActivationMCP
		}
	}
	if cwd == "" && !isCLI {
		cwd = howCwd()
	}
	now := search.Options{}.Clock()
	topHarness := strings.TrimSpace(a.Harness)
	topProject := strings.TrimSpace(a.Project)

	subs := make([]batchSubQuery, 0, len(queries))
	for _, rawQ := range queries {
		ops := search.ParseQueryOps(rawQ, now)
		effHarness := topHarness
		if effHarness == "" {
			effHarness = ops.Harness
		}
		if err := checkHarness(&effHarness); err != nil {
			if isCLI {
				return "", err
			}
			return "", asArgError(err)
		}
		effProject := topProject
		if effProject == "" {
			if ops.AllProjects {
				effProject = "*"
			} else if ops.Project != "" {
				effProject = ops.Project
			}
		} else if search.IsGlobalProject(effProject) {
			effProject = "*"
		}
		// #6071: enforce client-project access for every sub-query's effective project.
		if effProject != "" {
			if isCLI {
				if err := checkCLIAccess(dir, "read", effProject); err != nil {
					return "", err
				}
			} else if effProject != topProject {
				if err := checkMCPAccessAs(dir, clientName, "read", effProject); err != nil {
					return "", err
				}
			}
		}
		effQ := rawQ
		if ops.HasOps {
			effQ = ops.Query
		}
		if ops.HasOps && strings.TrimSpace(effQ) == "" && ops.Session == "" && ops.Topic == "" {
			if isCLI {
				return "", errors.New("query required")
			}
			return "", argErrorf("query required")
		}
		subs = append(subs, batchSubQuery{
			raw:        rawQ,
			effectiveQ: effQ,
			ops:        ops,
			harness:    effHarness,
			project:    effProject,
		})
	}
	if line := buildingNowForAgent(dir); line != "" {
		return frameRecall(line), nil
	}

	perLimit := int(a.Limit)
	if perLimit <= 0 {
		perLimit = max(2, min(5, 10/len(subs)))
	}
	offset := int(a.Offset)

	twins := twinSessionsForClient(dir, clientName)
	for i := range subs {
		sub := &subs[i]
		if sub.ops.HasOps && sub.ops.Session != "" && strings.TrimSpace(sub.effectiveQ) == "" {
			if text, id, ok := contextByIDWithActivationFor(dir, sub.ops.Session, clientName, activation, sub.harness); ok {
				sub.sessionID = id.session
				sub.directText = text
				sub.directSize = id.size
				sub.total = 1
			}
			continue
		}
		r, err := rankRecallInWithActivationFor(dir, cwd, sub.raw, sub.harness, sub.project, clientName, activation, offset+perLimit)
		if err != nil {
			return "", err
		}
		attachLifecycles(dir, r.hits)
		demoteRejected(r.hits)
		sub.ranked = r
		sub.total = len(r.hits) + r.unread
	}

	var env string
	deliverEnv := func() {}
	if !isCLI {
		env, deliverEnv = environmentOnce(dir)
	}
	dated := ""
	if line := manualIndexLine(dir); line != "" {
		dated = line + "\n\n"
	}

	renderBatch := func(frameOver int) (string, string, int, []batchUsageRecord) {
		bodyBudget := max(recallMCPBudget-frameOver-len(env)-len(dated), 200)
		var out strings.Builder
		seen := make(map[string]int, len(subs)*perLimit)
		records := make([]batchUsageRecord, 0, len(subs))
		totalServed := 0

		for qi, sub := range subs {
			remainingQueries := len(subs) - qi
			roomLeft := bodyBudget - out.Len()
			if qi > 0 {
				roomLeft -= 2 // "\n\n"
			}
			if roomLeft <= 64 {
				note := fmt.Sprintf("\n(%d more batch queries omitted — page full.)", remainingQueries)
				if out.Len()+len(note) <= bodyBudget {
					out.WriteString(note)
				}
				break
			}
			// Fair share of remaining budget; earlier small sections automatically
			// leave their unused bytes for later queries.
			secBudget := roomLeft / remainingQueries
			if secBudget < 220 && roomLeft >= 220 {
				secBudget = min(roomLeft, 220)
			}
			if remainingQueries == 1 {
				secBudget = roomLeft
			}

			sec, rec := renderBatchSection(dir, qi+1, sub, perLimit, offset, secBudget, seen, twins)
			if qi > 0 && out.Len() > 0 {
				out.WriteString("\n\n")
			}
			if out.Len()+len(sec) > bodyBudget {
				avail := bodyBudget - out.Len()
				if avail > len(cutMarker) {
					sec = markCut(trimUTF8(sec, avail-len(cutMarker)))
				} else {
					sec = trimUTF8(sec, avail)
				}
			}
			out.WriteString(sec)
			totalServed += rec.sessions
			records = append(records, rec)
		}

		body := out.String()
		envUse := env
		if strings.TrimSpace(body) == "" {
			envUse = strings.TrimLeft(envUse, "\n")
		}
		inner := body + envUse
		return inner, dated + frameRecall(inner), totalServed, records
	}

	inner, framed, totalServed, records := renderBatch(recallPlainFrameOverhead)
	if recallFrameOverheadFor(inner) > recallPlainFrameOverhead && len(framed) > recallMCPBudget {
		_, framed, totalServed, records = renderBatch(recallFrameOverhead)
	}
	deliverEnv()
	if served != nil {
		*served = totalServed
	}
	polDesc := policy.Load().Describe(activation)
	for _, rec := range records {
		usage.RecordServedFromInto(dir, usage.KindRecall, rec.text, connID, rec.sessions, rec.rawBytes, rec.ids, rec.projects, polDesc)
	}
	return framed, nil
}

type batchUsageRecord struct {
	text     string
	sessions int
	rawBytes int64
	ids      []string
	projects []string
}

func renderBatchSection(dir string, qNum int, sub batchSubQuery, perLimit, offset, secBudget int, seen map[string]int, twins map[string][]string) (string, batchUsageRecord) {
	var b strings.Builder
	label := clampEcho(sub.raw)
	topicTag := ""
	if sub.ops.Topic != "" {
		topicTag = " [topic:" + sub.ops.Topic + "]"
	}

	if sub.directText != "" {
		key := sub.harness + ":" + sub.sessionID
		if prevQ, dup := seen[key]; dup {
			fmt.Fprintf(&b, "### Q%d: %q%s (session %s already shown under Q%d)\n", qNum, label, topicTag, recallListingLine(sub.sessionID), prevQ)
			return strings.TrimRight(b.String(), "\n"), batchUsageRecord{text: b.String()}
		}
		seen[key] = qNum
		fmt.Fprintf(&b, "### Q%d: %q%s (1 session)\n", qNum, label, topicTag)
		room := secBudget - b.Len()
		if room > 40 {
			b.WriteString(fitContextDigest(sub.directText, sub.ops.Session, sub.sessionID, room))
		}
		out := strings.TrimRight(b.String(), "\n")
		return out, batchUsageRecord{
			text:     out,
			sessions: 1,
			rawBytes: sub.directSize,
			ids:      []string{sub.sessionID},
		}
	}

	hits := sub.ranked.hits
	if offset > 0 {
		if offset >= len(hits) {
			fmt.Fprintf(&b, "### Q%d: %q%s (no more matches at offset=%d; %d total)\n", qNum, label, topicTag, offset, sub.total)
			out := strings.TrimRight(b.String(), "\n")
			return out, batchUsageRecord{text: out}
		}
		hits = hits[offset:]
	}
	if len(hits) == 0 {
		fmt.Fprintf(&b, "### Q%d: %q%s (0 matches)\n", qNum, label, topicTag)
		out := strings.TrimRight(b.String(), "\n")
		return out, batchUsageRecord{text: out}
	}

	fresh := make([]search.Hit, 0, min(len(hits), perLimit))
	var dupIDs []string
	dupCount := 0
	for _, h := range hits {
		if _, dup := seen[h.Session.Key()]; dup {
			dupCount++
			if len(dupIDs) < 3 {
				dupIDs = append(dupIDs, recallListingLine(h.Session.ID))
			}
			continue
		}
		fresh = append(fresh, h)
		if len(fresh) >= perLimit {
			break
		}
	}
	if len(fresh) == 0 {
		fmt.Fprintf(&b, "### Q%d: %q%s (%d matched — all already shown above: %s)\n", qNum, label, topicTag, sub.total, strings.Join(dupIDs, ", "))
		out := strings.TrimRight(b.String(), "\n")
		return out, batchUsageRecord{text: out}
	}

	search.RenderSnippets(fresh, sub.ranked.o, -1)
	decorateRecallHits(dir, fresh)
	if dupCount > 0 {
		fmt.Fprintf(&b, "### Q%d: %q%s (%d matched, %d deduped)\n", qNum, label, topicTag, sub.total, dupCount)
	} else {
		fmt.Fprintf(&b, "### Q%d: %q%s (%d matched)\n", qNum, label, topicTag, sub.total)
	}

	tocQ := sub.effectiveQ
	if strings.TrimSpace(tocQ) == "" && sub.ops.Topic != "" {
		tocQ = "topic:" + sub.ops.Topic
	}

	served := 0
	for i, h := range fresh {
		var hb strings.Builder
		roomLeft := secBudget - b.Len()
		if i == 0 && roomLeft >= 240 {
			writeRecallHitLine(&hb, h, i)
			if line := lifecycleLine(h); line != "" {
				fmt.Fprintf(&hb, "%s\n", line)
			}
			writeRecallHitMeta(&hb, h, twins)
			snipCap := max(80, min(260, roomLeft-hb.Len()-90))
			writeRecallHitSnippets(&hb, h.Snippets, snipCap, true)
			if toc := recallHitTurnTOC(dir, tocQ, h, sub.ranked.o); toc != "" && b.Len()+hb.Len()+len(toc) <= secBudget {
				hb.WriteString(toc)
			}
		} else {
			writeRecallConciseHit(&hb, h, i+2, roomLeft, twins)
			// Restore 1-based hit index within this sub-query section.
			s := strings.TrimPrefix(hb.String(), "\n")
			oldPre := fmt.Sprintf("%d. [", i+3)
			newPre := fmt.Sprintf("%d. [", i+1)
			hb.Reset()
			hb.WriteString(strings.Replace(s, oldPre, newPre, 1))
		}
		chunk := hb.String()
		if served > 0 && b.Len()+len(chunk) > secBudget {
			break
		}
		if b.Len()+len(chunk) > secBudget {
			avail := secBudget - b.Len()
			if avail > len(cutMarker) {
				chunk = markCut(trimUTF8(chunk, avail-len(cutMarker)))
			} else {
				chunk = trimUTF8(chunk, avail)
			}
		}
		b.WriteString(chunk)
		seen[h.Session.Key()] = qNum
		served++
	}

	raw, ids, projects := recallServedFacts(fresh, served)
	out := strings.TrimRight(b.String(), "\n")
	return out, batchUsageRecord{
		text:     out,
		sessions: served,
		rawBytes: raw,
		ids:      ids,
		projects: projects,
	}
}
