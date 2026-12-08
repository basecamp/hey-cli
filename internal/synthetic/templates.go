package synthetic

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"math/rand/v2"
	"strings"
)

// Clean, strictly non-PII procedural vocabulary.
var (
	synthFirstNames = []string{
		"Alex", "Avery", "Blake", "Cameron", "Casey", "Charlie", "Dakota", "Devon",
		"Drew", "Eden", "Elliot", "Emerson", "Finley", "Frankie", "Gray", "Harper",
		"Hayden", "Jamie", "Jordan", "Jules", "Kai", "Kendall", "Kennedy", "Lane",
		"Logan", "Marley", "Morgan", "Nico", "Parker", "Payton", "Peyton", "Phoenix",
		"Quinn", "Reagan", "Reese", "Riley", "River", "Robin", "Rowan", "Ryan",
		"Sage", "Sam", "Sawyer", "Sidney", "Skyler", "Sloane", "Spencer", "Sydney",
		"Tatum", "Taylor", "Teagan", "Toby", "Tyler", "Val", "Wren", "Zion",
	}

	synthLastNames = []string{
		"Alden", "Ashford", "Bainbridge", "Bancroft", "Beaumont", "Bellingham", "Bradshaw", "Caldwell",
		"Callahan", "Carrington", "Castellano", "Chambers", "Clifton", "Corbin", "Cromwell", "Dalton",
		"Davenport", "Delaney", "Donovan", "Ellsworth", "Fairfax", "Faraday", "Fletcher", "Gallagher",
		"Garrison", "Halstead", "Harrington", "Hawthorne", "Holloway", "Kensington", "Kingsley", "Langley",
		"Linden", "Lockwood", "Marlowe", "Mercer", "Montague", "Northcott", "Pendleton", "Prescott",
		"Radcliffe", "Redwood", "Remington", "Rockwell", "Rutherford", "Sinclair", "Stafford", "Sterling",
		"Sutton", "Thatcher", "Thornton", "Vance", "Wakefield", "Waverly", "Whitaker", "Winthrop",
	}

	synthSubdomains = []string{
		"billing-alerts", "parcel-hub", "weekly-brief", "cloud-ops", "calendar-bot",
		"ledger-flow", "build-runner", "transit-desk", "vendor-portal", "docs-sync",
		"workspace-mail", "design-notes", "northstar-co", "fieldwork-hq", "harbor-tech",
		"oakridge-labs", "summit-ops", "beacon-sys", "meridian-app", "cascade-io",
	}

	synthAvatarColors = []string{
		"#5B6AD0", "#2F855A", "#B7791F", "#C53030", "#2B6CB0",
		"#6B46C1", "#2C7A7B", "#9C4221", "#4A5568", "#805AD5",
	}

	synthServiceSenders = []struct {
		Name     string
		Local    string
		Domain   string
		Category string
	}{
		{"LedgerFlow Billing", "notifications", "ledger-flow.example.com", "invoice"},
		{"ParcelHub Tracking", "updates", "parcel-hub.example.org", "shipping"},
		{"Weekly Tech Brief", "digest", "weekly-brief.example.net", "newsletter"},
		{"BuildRunner CI", "builds", "build-runner.example.com", "project"},
		{"CalendarBot", "reminders", "calendar-bot.synthetic.invalid", "calendar"},
		{"CloudOps Alerts", "alerts", "cloud-ops.example.net", "project"},
		{"TransitDesk Receipts", "receipts", "transit-desk.example.org", "invoice"},
		{"HarborTech Updates", "dispatch", "harbor-tech.example.com", "newsletter"},
		{"Oakridge Labs", "team", "oakridge-labs.example.org", "team"},
		{"SummitOps Monitor", "status", "summit-ops.synthetic.invalid", "project"},
		{"BeaconSys Access", "security", "beacon-sys.example.com", "access"},
		{"Meridian Weekly", "editorial", "meridian-app.example.net", "newsletter"},
	}

	synthLabels = []string{
		"Receipts",
		"Finance",
		"Travel",
		"Shipping",
		"Newsletters",
		"Projects",
		"Follow Up",
		"Reference",
	}

	synthTopics = []string{
		"Quarterly Budget", "API Migration", "Warehouse Dispatch", "Release Checklist",
		"Design System Tokens", "Vendor Renewal", "Sprint Retrospective", "Database Indexing",
		"Infrastructure Audit", "Onboarding Packet", "Annual Report", "Travel Itinerary",
		"Order Confirmation", "Monthly Statement", "Performance Review", "Architecture RFC",
		"Telemetry Pipeline", "Security Rotation", "Customer Feedback", "Hardware Order",
		"Workshop Schedule", "Accessibility Pass", "Storage Quota", "Archive Cleanup",
	}

	synthActions = []string{
		"Update", "Summary", "Confirmation", "Review", "Follow-up", "Schedule",
		"Notification", "Proposal", "Receipt", "Notes", "Checklist", "Status",
	}

	synthParagraphs = []string{
		"Please review the updated schedule and confirm that the deliverables align with next week's milestone targets.",
		"All automated verification checks completed on the staging branch without regressions or unexpected latency spikes.",
		"The shipment manifest has been finalized and assigned a carrier tracking reference for Thursday morning delivery.",
		"Our monthly ledger reconciliation shows all pending vendor invoices settled within the standard net-thirty window.",
		"Key highlights from the working session include reduced cold-start overhead, simplified state transitions, and cleaner diagnostics.",
		"Attached you will find the structured breakdown of line items, regional totals, and revised delivery dates for your records.",
		"Let us know before Friday afternoon if any participants need updated calendar invitations or revised room assignments.",
		"The background index rebuild completed in under four seconds and passed all consistency assertions across partitions.",
		"Several sections of the specification were clarified to make edge-case retry behavior deterministic across restarts.",
		"Thank you for confirming receipt of the updated documentation; please reach out if additional figures are required.",
	}

	synthAttachmentTemplates = []struct {
		Filename    string
		ContentType string
		MinBytes    int64
		MaxBytes    int64
	}{
		{"invoice-statement.pdf", "application/pdf", 24000, 380000},
		{"quarterly-metrics.xlsx", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", 18000, 290000},
		{"architecture-diagram.png", "image/png", 45000, 620000},
		{"shipment-manifest.csv", "text/csv", 4200, 84000},
		{"release-notes.txt", "text/plain", 1800, 24000},
		{"contract-summary.docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", 32000, 410000},
		{"receipt-scan.jpg", "image/jpeg", 55000, 480000},
	}
)

// BuildProceduralSubject generates a realistic non-PII subject line targeting ~44 chars avg
// with occasional longer subjects up to ~400 chars.
func BuildProceduralSubject(r *rand.Rand, category string, idx int) string {
	topic := synthTopics[r.IntN(len(synthTopics))]
	action := synthActions[r.IntN(len(synthActions))]
	roll := r.Float64()

	switch {
	case roll < 0.25:
		// Short (~22-30 chars)
		switch category {
		case "invoice":
			return fmt.Sprintf("Invoice #%05d Ready", 10000+(idx%89999))
		case "shipping":
			return fmt.Sprintf("Order #%05d Shipped", 20000+(idx%79999))
		default:
			return fmt.Sprintf("%s %s", topic, action)
		}
	case roll < 0.88:
		// Medium (~36-58 chars)
		switch category {
		case "invoice":
			return fmt.Sprintf("Receipt & Statement #%05d — %s", 10000+(idx%89999), topic)
		case "shipping":
			return fmt.Sprintf("Shipment Update #%05d: %s Scheduled", 20000+(idx%79999), topic)
		case "newsletter":
			return fmt.Sprintf("Issue #%d: %s & %s", 100+(idx%400), topic, synthTopics[(idx+3)%len(synthTopics)])
		case "calendar":
			return fmt.Sprintf("Calendar Notice: %s %s (%d)", topic, action, 1+(idx%28))
		default:
			return fmt.Sprintf("Re: %s — %s (#%d)", topic, action, 100+(idx%900))
		}
	case roll < 0.985:
		// Long (~75-130 chars)
		return fmt.Sprintf("%s %s: Detailed Cross-Team Coordination Notes & Action Items for Milestone #%d", topic, action, 1+(idx%50))
	default:
		// Heavy tail (~180-360 chars)
		return fmt.Sprintf("[Action Required] %s %s — Comprehensive Quarterly Summary, Budget Allocation Breakdown, Vendor Reconciliation Notes, and Follow-Up Checklist (#%05d / %s)",
			topic, action, 10000+(idx%89999), synthTopics[(idx+7)%len(synthTopics)])
	}
}

// RenderEntryContent deterministically materializes (bodyHTML, bodyText) for an EntryMeta.
func RenderEntryContent(em EntryMeta) (string, string) {
	r := rand.New(rand.NewPCG(em.Seed, em.Seed^0x517cc1b727220a95)) //nolint:gosec // deterministic synthetic body PRNG

	var textBuf strings.Builder
	var htmlBuf strings.Builder

	subjEsc := html.EscapeString(em.Record.Subject)
	senderEsc := html.EscapeString(em.Record.SenderName)

	// Build plain text up to TargetText (~3,356 bytes avg).
	targetText := max(em.TargetText, 120)
	textBuf.WriteString(em.Record.Subject)
	textBuf.WriteString("\n\n")

	htmlBuf.WriteString(`<div class="trix-content">`)
	switch em.TemplateKind {
	case "newsletter":
		htmlBuf.WriteString(`<table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="max-width:640px;margin:0 auto;font-family:sans-serif;border-collapse:collapse;">`)
		fmt.Fprintf(&htmlBuf, `<tr><td style="padding:16px 20px;background:#f4f5f7;border-bottom:2px solid #dfe1e6;"><h2 style="margin:0;font-size:18px;">%s</h2><p style="margin:4px 0 0;color:#5e6c84;font-size:13px;">Curated by %s</p></td></tr>`, subjEsc, senderEsc)
	case "invoice":
		htmlBuf.WriteString(`<div style="max-width:600px;font-family:sans-serif;border:1px solid #e2e8f0;padding:16px;border-radius:6px;">`)
		fmt.Fprintf(&htmlBuf, `<h3 style="margin-top:0;">%s</h3><p>Issued by <strong>%s</strong></p>`, subjEsc, senderEsc)
		htmlBuf.WriteString(`<table style="width:100%;border-collapse:collapse;margin:12px 0;"><thead><tr><th align="left">Item</th><th align="right">Qty</th><th align="right">Amount</th></tr></thead><tbody>`)
		for row := 1; row <= 4; row++ {
			amt := 25.0 + float64(r.IntN(400))
			fmt.Fprintf(&htmlBuf, `<tr><td>Service Tier %d</td><td align="right">%d</td><td align="right">$%.2f</td></tr>`, row, 1+r.IntN(5), amt)
			fmt.Fprintf(&textBuf, "Line Item %d: Service Tier %d - $%.2f\n", row, row, amt)
		}
		htmlBuf.WriteString(`</tbody></table>`)
	case "shipping":
		htmlBuf.WriteString(`<div style="max-width:600px;font-family:sans-serif;border-left:4px solid #2b6cb0;padding:12px 16px;">`)
		fmt.Fprintf(&htmlBuf, `<p><strong>%s</strong></p><p>Tracking ID: <code>SYN-%08d</code></p>`, subjEsc, 10000000+r.IntN(89999999))
	default:
		fmt.Fprintf(&htmlBuf, `<p><strong>%s</strong></p>`, subjEsc)
	}

	// Emit paragraphs until text target is satisfied.
	paraIdx := r.IntN(len(synthParagraphs))
	for textBuf.Len() < targetText {
		p := synthParagraphs[paraIdx%len(synthParagraphs)]
		paraIdx++
		textBuf.WriteString(p)
		textBuf.WriteString("\n\n")
		if em.TemplateKind == "newsletter" {
			fmt.Fprintf(&htmlBuf, `<tr><td style="padding:12px 20px;line-height:1.55;color:#172b4d;"><p style="margin:0 0 10px;">%s</p></td></tr>`, html.EscapeString(p))
		} else {
			htmlBuf.WriteString("<p>")
			htmlBuf.WriteString(html.EscapeString(p))
			htmlBuf.WriteString("</p>")
		}
	}

	// Pad HTML with realistic structured newsletter/receipt markup to hit heavy-tail TargetHTML (~14.9KB avg, up to ~500KB).
	if em.TargetHTML > htmlBuf.Len()+128 {
		if em.TemplateKind == "newsletter" {
			section := 1
			for htmlBuf.Len() < em.TargetHTML-128 {
				p := synthParagraphs[(paraIdx+section)%len(synthParagraphs)]
				fmt.Fprintf(&htmlBuf,
					`<tr><td style="padding:10px 20px;border-top:1px solid #ebecf0;background:#ffffff;"><h4 style="margin:0 0 6px;font-size:14px;color:#091e42;">Section %d: %s</h4><p style="margin:0;font-size:13px;line-height:1.5;color:#42526e;">%s</p></td></tr>`,
					section,
					html.EscapeString(synthTopics[(section+int(em.Record.ID))%len(synthTopics)]),
					html.EscapeString(p),
				)
				section++
			}
		} else {
			htmlBuf.WriteString(`<blockquote style="margin:12px 0;padding-left:12px;border-left:2px solid #cbd5e0;color:#4a5568;">`)
			for htmlBuf.Len() < em.TargetHTML-64 {
				p := synthParagraphs[paraIdx%len(synthParagraphs)]
				paraIdx++
				htmlBuf.WriteString("<p>")
				htmlBuf.WriteString(html.EscapeString(p))
				htmlBuf.WriteString("</p>")
			}
			htmlBuf.WriteString(`</blockquote>`)
		}
	}

	// Append attachment tags if present so MailStore::filesForEntry / FilesPage detects them.
	for _, att := range em.Attachments {
		attrs := map[string]any{
			"filename":    att.Filename,
			"contentType": att.ContentType,
			"byteSize":    att.ByteSize,
			"url":         fmt.Sprintf("https://synthetic.invalid/blobs/%s/%s", att.Key, att.Filename),
		}
		b, _ := json.Marshal(attrs)
		fmt.Fprintf(&htmlBuf,
			`<figure data-trix-attachment='%s' data-trix-content-type="%s"><figcaption class="attachment__caption"><span class="attachment__name">%s</span></figcaption></figure>`,
			html.EscapeString(string(b)),
			html.EscapeString(att.ContentType),
			html.EscapeString(att.Filename),
		)
		fmt.Fprintf(&textBuf, "\n[Attachment: %s (%d bytes)]\n", att.Filename, att.ByteSize)
	}

	switch em.TemplateKind {
	case "newsletter":
		htmlBuf.WriteString(`</table>`)
	case "invoice", "shipping":
		htmlBuf.WriteString(`</div>`)
	}
	htmlBuf.WriteString(`</div>`)

	return htmlBuf.String(), strings.TrimSpace(textBuf.String())
}

// RenderAvatarSVG renders a deterministic non-PII SVG avatar (without <text> so
// Qt's AvatarProvider renders the crisp vector icon or geometric badge directly).
func RenderAvatarSVG(initials, bgColor string, seed int64) string {
	if bgColor == "" {
		bgColor = synthAvatarColors[0]
	}
	accent := "#FFFFFF"
	shape := seed % 3
	var motif string
	switch shape {
	case 0:
		motif = fmt.Sprintf(`<circle cx="32" cy="24" r="10" fill="%s" fill-opacity="0.9"/><path d="M16 52c0-9 7-14 16-14s16 5 16 14" fill="%s" fill-opacity="0.9"/>`, accent, accent)
	case 1:
		motif = fmt.Sprintf(`<rect x="18" y="18" width="28" height="28" rx="6" fill="%s" fill-opacity="0.28"/><circle cx="32" cy="32" r="9" fill="%s" fill-opacity="0.9"/>`, accent, accent)
	default:
		motif = fmt.Sprintf(`<polygon points="32,14 48,26 42,46 22,46 16,26" fill="%s" fill-opacity="0.28"/><circle cx="32" cy="32" r="7" fill="%s" fill-opacity="0.9"/>`, accent, accent)
	}
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64" width="64" height="64" data-initials="%s"><rect width="64" height="64" rx="32" fill="%s"/>%s</svg>`,
		html.EscapeString(initials), html.EscapeString(bgColor), motif)
}

func syntheticInitials(name string) string {
	fields := strings.Fields(name)
	if len(fields) == 0 {
		return "SY"
	}
	if len(fields) == 1 {
		r := []rune(fields[0])
		if len(r) >= 2 {
			return strings.ToUpper(string(r[:2]))
		}
		return strings.ToUpper(string(r))
	}
	r1 := []rune(fields[0])
	r2 := []rune(fields[len(fields)-1])
	return strings.ToUpper(string(r1[0]) + string(r2[0]))
}

func avatarSlug(email string) string {
	sum := sha256.Sum256([]byte(email))
	return hex.EncodeToString(sum[:8])
}
