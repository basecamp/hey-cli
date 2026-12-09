package fastagent

import (
	"context"
	"fmt"
	"strings"
)

var contextStopWords = map[string]bool{
	"a": true, "an": true, "the": true, "and": true, "or": true, "but": true,
	"to": true, "for": true, "of": true, "in": true, "on": true, "at": true,
	"by": true, "with": true, "from": true, "is": true, "are": true, "was": true,
	"were": true, "be": true, "been": true, "do": true, "does": true, "did": true,
	"can": true, "could": true, "would": true, "should": true, "will": true,
	"what": true, "when": true, "where": true, "who": true, "whom": true, "why": true,
	"how": true, "which": true, "this": true, "that": true, "these": true, "those": true,
	"my": true, "me": true, "i": true, "you": true, "we": true, "they": true, "it": true,
	"all": true, "any": true, "some": true, "about": true, "please": true,
	"email": true, "emails": true, "mail": true, "thread": true, "threads": true,
	"message": true, "messages": true, "find": true, "show": true, "tell": true,
}

// BuildEscalationContext pre-fetches top FTS5 matches, matching contact IDs/emails,
// labels, and current thread snippet so Tier 2 frontier agents skip redundant sqlite3 round-trips.
func (a *Agent) BuildEscalationContext(ctx context.Context, prompt string, tctx TurnContext) *PreInjectedContext {
	pre := &PreInjectedContext{
		AvailableLabels: tctx.AvailableLabels,
	}
	if a.readDB == nil {
		return pre
	}

	rawTokens := extractSearchTokens(prompt)
	var keywords []string
	seenTok := make(map[string]bool)
	for _, tok := range rawTokens {
		if len(tok) < 2 || contextStopWords[tok] || seenTok[tok] {
			continue
		}
		seenTok[tok] = true
		keywords = append(keywords, tok)
		if len(keywords) >= 8 {
			break
		}
	}

	// 1. Top FTS5 matches (bounded candidate scan so broad OR queries stay fast).
	if len(keywords) > 0 {
		if orExpr := buildFTSORQuery(keywords); orExpr != "" {
			if rows, err := a.runBoundedFTS(ctx, orExpr, "", nil, 8); err == nil && len(rows) > 0 {
				pre.FTSMatches = rows
			}
		}
	}

	// 2. Matching contacts (contacts table + postings sender_contact_id fallback).
	if len(keywords) > 0 {
		seenContact := make(map[string]bool)
		var contacts []ContactSummary
		for _, kw := range keywords {
			if len(contacts) >= 8 {
				break
			}
			like := "%" + escapeSQLiteLike(kw) + "%"
			rows, err := a.readDB.QueryContext(ctx, `
				SELECT id, name, email_address
				FROM contacts
				WHERE lower(name) LIKE ? ESCAPE '\' OR lower(email_address) LIKE ? ESCAPE '\'
				ORDER BY id ASC
				LIMIT 5
			`, like, like)
			if err == nil {
				for rows.Next() {
					var c ContactSummary
					if rows.Scan(&c.ID, &c.Name, &c.EmailAddress) == nil {
						key := strings.ToLower(c.EmailAddress)
						if !seenContact[key] {
							seenContact[key] = true
							contacts = append(contacts, c)
						}
					}
				}
				_ = rows.Close()
			}
		}
		if len(contacts) < 8 {
			for _, kw := range keywords {
				if len(contacts) >= 8 {
					break
				}
				like := "%" + escapeSQLiteLike(kw) + "%"
				rows, err := a.readDB.QueryContext(ctx, `
					SELECT sender_contact_id, sender_name, sender_email
					FROM postings
					WHERE sender_contact_id > 0
					  AND (lower(sender_name) LIKE ? ESCAPE '\' OR lower(sender_email) LIKE ? ESCAPE '\')
					GROUP BY lower(sender_email)
					ORDER BY MAX(active_at) DESC
					LIMIT 5
				`, like, like)
				if err == nil {
					for rows.Next() {
						var c ContactSummary
						if rows.Scan(&c.ID, &c.Name, &c.EmailAddress) == nil {
							key := strings.ToLower(c.EmailAddress)
							if !seenContact[key] {
								seenContact[key] = true
								contacts = append(contacts, c)
							}
						}
					}
					_ = rows.Close()
				}
			}
		}
		pre.MatchingContacts = contacts
	}

	// 3. Current thread snippet.
	if txt := strings.TrimSpace(tctx.ThreadPlainText); txt != "" {
		pre.SelectedThread = clipStr(txt, 1500)
	} else {
		topicID := tctx.SelectedTopicID
		if topicID <= 0 && tctx.SelectedPostingID > 0 {
			_ = a.readDB.QueryRowContext(ctx, `SELECT topic_id FROM postings WHERE id = ? LIMIT 1`, tctx.SelectedPostingID).Scan(&topicID)
		}
		if topicID > 0 {
			rows, err := a.readDB.QueryContext(ctx, `
				SELECT COALESCE(NULLIF(trim(alternative_sender_name), ''), sender_name), sender_email, created_at, body_text
				FROM entries
				WHERE topic_id = ?
				ORDER BY created_at DESC, id DESC
				LIMIT 3
			`, topicID)
			if err == nil {
				var parts []string
				for rows.Next() {
					var sn, se, ca, bt string
					if rows.Scan(&sn, &se, &ca, &bt) == nil {
						parts = append(parts, fmt.Sprintf("[%s (%s)] %s", nonEmptyStr(sn, se), shortDate(ca), clipStr(bt, 450)))
					}
				}
				_ = rows.Close()
				if len(parts) > 0 {
					pre.SelectedThread = clipStr(strings.Join(parts, "\n"), 1500)
				}
			}
		}
	}

	// 4. Available labels if not already in context.
	if len(pre.AvailableLabels) == 0 {
		rows, err := a.readDB.QueryContext(ctx, `SELECT id, name FROM folders ORDER BY name ASC LIMIT 40`)
		if err == nil {
			for rows.Next() {
				var l LabelRef
				if rows.Scan(&l.ID, &l.Name) == nil {
					pre.AvailableLabels = append(pre.AvailableLabels, l)
				}
			}
			_ = rows.Close()
		}
	}

	return pre
}
