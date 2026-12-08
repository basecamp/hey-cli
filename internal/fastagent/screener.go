package fastagent

import (
	"context"
	"fmt"
	"strings"
	"time"
)

var (
	trailKeywords = []string{
		"invoice", "receipt", "order confirmation", "order #", "shipment",
		"shipping", "tracking", "tracking id", "payment confirmation",
		"statement", "billing", "tax receipt", "itinerary", "booking confirmation",
	}
	feedKeywords = []string{
		"newsletter", "weekly brief", "weekly digest", "digest", "issue #",
		"dispatch", "editorial", "unsubscribe", "view in browser", "roundup",
		"bulletin", "substack",
	}
	denyKeywords = []string{
		"cold outreach", "quick question about your", "15 minutes this week",
		"boost your seo", "backlinks", "sponsored post", "crypto", "airdrop",
		"unclaimed reward", "wire transfer", "act now",
	}
	freeMailDomains = map[string]bool{
		"gmail.com": true, "googlemail.com": true, "yahoo.com": true,
		"outlook.com": true, "hotmail.com": true, "icloud.com": true,
		"me.com": true, "proton.me": true, "protonmail.com": true, "fastmail.com": true,
	}
)

// Screen evaluates waiting Screener clearances using local sender history,
// spoof/domain heuristics, Tier 0 rules, and optional Tier 1 local LLM refinement.
func (a *Agent) Screen(ctx context.Context, req ScreenRequest) ScreenResponse {
	start := time.Now()
	if len(req.Items) == 0 {
		return ScreenResponse{
			OK:        true,
			Tier:      0,
			Summary:   "No Screener items to evaluate.",
			Decisions: []ScreenDecision{},
			LatencyMs: elapsedMs(start),
		}
	}

	decisions := make([]ScreenDecision, 0, len(req.Items))
	var uncertain []ScreenItem
	uncertainIdx := make(map[int64]int)

	for _, item := range req.Items {
		dec := a.classifyScreenerItemTier0(ctx, item, req.Instructions)
		if dec.Decision == "ask_human" {
			uncertainIdx[item.ClearanceID] = len(decisions)
			uncertain = append(uncertain, item)
		}
		decisions = append(decisions, dec)
	}

	usedTier := 0
	if len(uncertain) > 0 && (req.UseTier1 || a.hasActiveTier1(ctx, req.LocalLLMURL)) {
		if t1Decisions, ok := a.tier1Screen(ctx, req, uncertain); ok && len(t1Decisions) > 0 {
			usedTier = 1
			for _, d := range t1Decisions {
				if idx, exists := uncertainIdx[d.ClearanceID]; exists {
					decisions[idx] = d
				}
			}
		}
	}

	counts := map[string]int{}
	for _, d := range decisions {
		counts[d.Decision]++
	}
	summary := fmt.Sprintf("Evaluated %d sender(s): %d Imbox, %d Feed, %d Paper Trail, %d Deny, %d Ask Human.",
		len(decisions), counts["imbox"], counts["feedbox"], counts["trailbox"], counts["deny"], counts["ask_human"])

	return ScreenResponse{
		OK:        true,
		Tier:      usedTier,
		Escalate:  false,
		Summary:   summary,
		Decisions: decisions,
		LatencyMs: elapsedMs(start),
	}
}

func (a *Agent) classifyScreenerItemTier0(ctx context.Context, item ScreenItem, instructions string) ScreenDecision {
	if item.SpoofDomain {
		return ScreenDecision{
			ClearanceID: item.ClearanceID,
			Decision:    "deny",
			Confidence:  "high",
			Reason:      "Sender domain mismatch / possible spoofing.",
		}
	}

	emailLower := strings.ToLower(strings.TrimSpace(item.SenderEmail))
	domain := strings.ToLower(strings.TrimSpace(item.EmailDomain))
	if domain == "" {
		if at := strings.LastIndex(emailLower, "@"); at >= 0 && at+1 < len(emailLower) {
			domain = emailLower[at+1:]
		}
	}

	// 1. Check local mailbox history for exact sender or non-freemail domain.
	if histBox, conf, reason := a.lookupSenderBoxHistory(ctx, emailLower, domain); histBox != "" {
		return ScreenDecision{
			ClearanceID: item.ClearanceID,
			Decision:    histBox,
			Confidence:  conf,
			Reason:      reason,
		}
	}

	blob := strings.ToLower(item.SenderName + " " + emailLower + " " + item.Subject + " " + item.Summary + " " + clipStr(item.Body, 800))

	// 2. Check deny / cold-sales heuristics.
	for _, kw := range denyKeywords {
		if strings.Contains(blob, kw) {
			return ScreenDecision{
				ClearanceID: item.ClearanceID,
				Decision:    "deny",
				Confidence:  "high",
				Reason:      "Matches unsolicited outreach/spam pattern.",
			}
		}
	}

	// 3. Check Paper Trail heuristics (receipts/invoices/shipping).
	if strings.HasPrefix(emailLower, "receipts@") || strings.HasPrefix(emailLower, "billing@") ||
		strings.HasPrefix(emailLower, "invoices@") || strings.HasPrefix(emailLower, "orders@") {
		return ScreenDecision{
			ClearanceID: item.ClearanceID,
			Decision:    "trailbox",
			Confidence:  "high",
			Reason:      "Billing/order sender address belongs in Paper Trail.",
		}
	}
	for _, kw := range trailKeywords {
		if strings.Contains(blob, kw) {
			return ScreenDecision{
				ClearanceID: item.ClearanceID,
				Decision:    "trailbox",
				Confidence:  "high",
				Reason:      fmt.Sprintf("Receipt/transaction notice (%s) for Paper Trail.", kw),
			}
		}
	}

	// 4. Check The Feed heuristics (newsletters/digests/updates).
	if strings.HasPrefix(emailLower, "newsletter@") || strings.HasPrefix(emailLower, "digest@") ||
		strings.HasPrefix(emailLower, "dispatch@") || strings.HasPrefix(emailLower, "editorial@") {
		return ScreenDecision{
			ClearanceID: item.ClearanceID,
			Decision:    "feedbox",
			Confidence:  "high",
			Reason:      "Newsletter/digest sender belongs in The Feed.",
		}
	}
	for _, kw := range feedKeywords {
		if strings.Contains(blob, kw) {
			return ScreenDecision{
				ClearanceID: item.ClearanceID,
				Decision:    "feedbox",
				Confidence:  "medium",
				Reason:      fmt.Sprintf("Newsletter/digest content (%s) for The Feed.", kw),
			}
		}
	}

	// 5. Personal / direct human heuristic (reply subject or personal free-mail domain + conversational body).
	subjLower := strings.ToLower(strings.TrimSpace(item.Subject))
	if strings.HasPrefix(subjLower, "re:") || strings.Contains(blob, "calendar notice") || strings.Contains(blob, "invitation") {
		return ScreenDecision{
			ClearanceID: item.ClearanceID,
			Decision:    "imbox",
			Confidence:  "medium",
			Reason:      "Direct thread/calendar notice belongs in Imbox.",
		}
	}
	if freeMailDomains[domain] && !strings.Contains(blob, "unsubscribe") && item.SenderName != "" {
		return ScreenDecision{
			ClearanceID: item.ClearanceID,
			Decision:    "imbox",
			Confidence:  "medium",
			Reason:      "Personal sender address with direct message.",
		}
	}

	_ = instructions
	return ScreenDecision{
		ClearanceID: item.ClearanceID,
		Decision:    "ask_human",
		Confidence:  "low",
		Reason:      "Unfamiliar sender without clear newsletter, receipt, or personal signals.",
	}
}

func (a *Agent) lookupSenderBoxHistory(ctx context.Context, emailLower, domain string) (string, string, string) {
	if a.readDB == nil {
		return "", "", ""
	}
	if emailLower != "" {
		var box string
		var cnt int
		err := a.readDB.QueryRowContext(ctx, `
			SELECT box_kind, COUNT(*) AS c
			FROM postings
			WHERE lower(sender_email) = ?
			  AND box_kind IN ('imbox', 'feedbox', 'trailbox')
			GROUP BY box_kind
			ORDER BY c DESC
			LIMIT 1
		`, emailLower).Scan(&box, &cnt)
		if err == nil && cnt > 0 && box != "" {
			return box, "high", fmt.Sprintf("Previous emails from %s are in %s.", emailLower, HumanBoxName(box))
		}
	}
	if domain != "" && !freeMailDomains[domain] {
		var box string
		var cnt int
		err := a.readDB.QueryRowContext(ctx, `
			SELECT box_kind, COUNT(*) AS c
			FROM postings
			WHERE lower(sender_email) LIKE ?
			  AND box_kind IN ('imbox', 'feedbox', 'trailbox')
			GROUP BY box_kind
			ORDER BY c DESC
			LIMIT 1
		`, "%@"+domain).Scan(&box, &cnt)
		if err == nil && cnt >= 2 && box != "" {
			return box, "medium", fmt.Sprintf("Domain @%s has prior history in %s.", domain, HumanBoxName(box))
		}
	}
	return "", "", ""
}

func clipStr(s string, maxLen int) string {
	t := strings.TrimSpace(s)
	if len(t) <= maxLen {
		return t
	}
	return t[:maxLen]
}
