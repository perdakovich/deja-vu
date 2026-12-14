package main

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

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
	batchSurfaceMCP         = "mcp"
	batchSurfaceCLI         = "cli"
	maxBatchSubqueryWorkers = 4
)

func runBatchSubQuery(dir, cwd, activation, clientName string, window int, sub *batchSubQuery) error {
	if sub.ops.HasOps && sub.ops.Session != "" && strings.TrimSpace(sub.effectiveQ) == "" {
		if text, id, ok := contextByIDWithActivationFor(dir, sub.ops.Session, clientName, activation, sub.harness); ok {
			sub.sessionID = id.session
			sub.directText = text
			sub.directSize = id.size
			sub.total = 1
		}
		return nil
	}
	r, err := rankRecallInWithActivationFor(dir, cwd, sub.raw, sub.harness, sub.project, clientName, activation, window)
	if err != nil {
		return err
	}
	attachLifecycles(dir, r.hits)
	demoteRejected(r.hits)
	sub.ranked = r
	sub.total = len(r.hits) + r.unread
	return nil
}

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

	window := offset + perLimit
	if len(subs) == 1 {
		if err := runBatchSubQuery(dir, cwd, activation, clientName, window, &subs[0]); err != nil {
			return "", err
		}
	} else if len(subs) > 1 {
		workers := min(len(subs), maxBatchSubqueryWorkers)
		sem := make(chan struct{}, workers)
		errs := make([]error, len(subs))
		var wg sync.WaitGroup
		for i := range subs {
			wg.Add(1)
			sem <- struct{}{}
			go func(idx int) {
				defer wg.Done()
				defer func() { <-sem }()
				errs[idx] = runBatchSubQuery(dir, cwd, activation, clientName, window, &subs[idx])
			}(i)
		}
		wg.Wait()
		for _, subErr := range errs {
			if subErr != nil {
				return "", subErr
			}
		}
	}
	twins := twinSessionsForClient(dir, clientName)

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
		servedIDs := rec.ids
		if offset > 0 {
			servedIDs = nil
		}
		usage.RecordServedQueryFromInto(dir, usage.KindRecall, rec.query, rec.text, connID, rec.sessions, rec.rawBytes, servedIDs, rec.projects, polDesc)
	}
	return framed, nil
}

type batchUsageRecord struct {
	query    string
	text     string
	sessions int
	rawBytes int64
	ids      []string
	projects []string
}

func batchRank1SnippetCap(remRoom, otherHits int) int {
	if remRoom <= 80 {
		return max(80, remRoom)
	}
	otherReserve := min(otherHits*120, remRoom/2)
	const tocReserve = 64
	avail := remRoom - tocReserve - otherReserve
	if avail < 160 && remRoom > 220 {
		avail = min(remRoom-tocReserve, 240)
	}
	capBytes := max(120, min(520, avail))
	if capBytes > remRoom {
		capBytes = remRoom
	}
	return capBytes
}

func renderBatchSection(dir string, qNum int, sub batchSubQuery, perLimit, offset, secBudget int, seen map[string]int, twins map[string][]string) (string, batchUsageRecord) {
	var b strings.Builder
	label := clampEcho(sub.raw)
	topicTag := ""
	if sub.ops.Topic != "" {
		topicTag = " [topic:" + sub.ops.Topic + "]"
	}
	recQuery := strings.TrimSpace(sub.effectiveQ)
	if recQuery == "" && sub.ops.Topic != "" {
		recQuery = sub.ops.Topic
	}
	if recQuery == "" && sub.ops.Session != "" {
		recQuery = sub.ops.Session
	}

	if sub.directText != "" {
		key := sub.harness + ":" + sub.sessionID
		if prevQ, dup := seen[key]; dup {
			fmt.Fprintf(&b, "### Q%d: %q%s (session %s already shown under Q%d)\n", qNum, label, topicTag, recallListingLine(sub.sessionID), prevQ)
			return strings.TrimRight(b.String(), "\n"), batchUsageRecord{query: recQuery, text: b.String()}
		}
		seen[key] = qNum
		fmt.Fprintf(&b, "### Q%d: %q%s (1 session)\n", qNum, label, topicTag)
		room := secBudget - b.Len()
		if room > 40 {
			b.WriteString(fitContextDigest(sub.directText, sub.ops.Session, sub.sessionID, room))
		}
		out := strings.TrimRight(b.String(), "\n")
		return out, batchUsageRecord{
			query:    recQuery,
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
			return out, batchUsageRecord{query: recQuery, text: out}
		}
		hits = hits[offset:]
	}
	if len(hits) == 0 {
		fmt.Fprintf(&b, "### Q%d: %q%s (0 matches)\n", qNum, label, topicTag)
		out := strings.TrimRight(b.String(), "\n")
		return out, batchUsageRecord{query: recQuery, text: out}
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
		h.Snippets = slices.Clone(h.Snippets)
		h.Session.UserRules = slices.Clone(h.Session.UserRules)
		fresh = append(fresh, h)
		if len(fresh) >= perLimit {
			break
		}
	}
	if len(fresh) == 0 {
		fmt.Fprintf(&b, "### Q%d: %q%s (%d matched — all already shown above: %s)\n", qNum, label, topicTag, sub.total, strings.Join(dupIDs, ", "))
		out := strings.TrimRight(b.String(), "\n")
		return out, batchUsageRecord{query: recQuery, text: out}
	}

	tocQ := sub.effectiveQ
	if strings.TrimSpace(tocQ) == "" && sub.ops.Topic != "" {
		tocQ = "topic:" + sub.ops.Topic
	}

	result := sub.ranked.result
	qRel := quoteLoosenedQuery(tocQ, result.Tier)
	strictShown := 0
	for _, h := range fresh {
		if h.Strict {
			strictShown++
		}
	}
	namesTheAsked := result.Tier == search.TierRelevance && len(fresh) > 0 &&
		sessionNamesTheAsked(fresh[0].Session, qRel, result.TermIDF)
	absent := namedSomethingAbsent(result.Variants)
	if absent {
		namesTheAsked = false
	}
	lone := result.LoneWord && absent
	if lone && len(fresh) > loneWordPageHits {
		fresh = fresh[:loneWordPageHits]
	}
	lead, skipped := leadHits(fresh, sub.ranked.added)
	cover := bestCoverage(lead, qRel, result.TermIDF)
	if skipped >= 0 && cover.at >= skipped {
		cover.at++
	}
	covered := result.Tier == search.TierRelevance && strictShown == 0 && result.Directory == "" &&
		!namesTheAsked && cover.aboutIt()

	var lb strings.Builder
	namesTheAsked, nothing := writeRecallLead(&lb, result, lead, qRel, strictShown, absent, namesTheAsked, cover, covered)

	// Gate 0-lexical [semantic] rank-#1 results consistently with nothing-leads
	// so unrelated semantic noise is never presented as a confident match.
	semanticUnverified := false
	if !nothing && len(fresh) > 0 && fresh[0].Tier == search.TierSemantic && fresh[0].Count == 0 && strictShown == 0 {
		if !sessionNamesTheAsked(fresh[0].Session, qRel, result.TermIDF) && !cover.aboutIt() {
			semanticUnverified = true
			if lb.Len() == 0 {
				fmt.Fprintln(&lb, "No lexical match; nearest by semantic similarity below — verify before acting.")
			}
		}
	}
	leadsOnly := nothing || semanticUnverified

	search.RenderSnippets(fresh, sub.ranked.o, -1)
	if !leadsOnly {
		decorateRecallHits(dir, fresh)
	} else if len(fresh) > 0 {
		for i := range fresh {
			markRecallHits(dir, fresh[i:i+1])
			if hitHasLeadExcerpt(fresh[i]) {
				break
			}
		}
		fresh = filterNothingLeads(fresh, cover.terms, sub.ranked.added)
	}

	dedupSuffix := ""
	if dupCount > 0 {
		dedupSuffix = fmt.Sprintf(", %d deduped", dupCount)
	}
	switch {
	case nothing:
		fmt.Fprintf(&b, "### Q%d: %q%s (%d ranked, none about it%s)\n", qNum, label, topicTag, sub.total, dedupSuffix)
	case semanticUnverified:
		fmt.Fprintf(&b, "### Q%d: %q%s (nearest by semantic similarity%s)\n", qNum, label, topicTag, dedupSuffix)
	case result.Tier == search.TierRelevance && strictShown == 0 && namesTheAsked:
		fmt.Fprintf(&b, "### Q%d: %q%s (%d ranked by wording%s)\n", qNum, label, topicTag, sub.total, dedupSuffix)
	default:
		fmt.Fprintf(&b, "### Q%d: %q%s (%d matched%s)\n", qNum, label, topicTag, sub.total, dedupSuffix)
	}
	if lb.Len() > 0 {
		b.WriteString(lb.String())
	}

	served := 0
	for i, h := range fresh {
		var hb strings.Builder
		roomLeft := secBudget - b.Len()
		switch {
		case leadsOnly:
			writeLeadLine(&hb, h, i, cover.terms)
		case lone:
			writeLoneWordHit(&hb, h, i)
		case i == 0 && roomLeft >= 240:
			writeRecallHitLine(&hb, h, i)
			if line := lifecycleLine(h); line != "" {
				fmt.Fprintf(&hb, "%s\n", line)
			}
			writeRecallHitMeta(&hb, h, twins)
			snipCap := batchRank1SnippetCap(roomLeft-hb.Len(), len(fresh)-1)
			writeRecallHitSnippets(&hb, h.Snippets, snipCap, true)
			if toc := recallHitTurnTOC(dir, tocQ, h, sub.ranked.o); toc != "" && b.Len()+hb.Len()+len(toc) <= secBudget {
				hb.WriteString(toc)
			}
		default:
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
		query:    recQuery,
		text:     out,
		sessions: served,
		rawBytes: raw,
		ids:      ids,
		projects: projects,
	}
}
