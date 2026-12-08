package synthetic

import (
	"fmt"
	"math"
	"math/rand/v2"
	"sort"
	"strings"
	"time"

	"github.com/basecamp/hey-cli/internal/store"
)

type boxSpec struct {
	ID         int64
	Kind       string
	Name       string
	Share      float64
	Exact10K   int
	SeenRate   float64
	AttachRate float64
	BubbleRate float64
	MutedRate  float64
}

var defaultBoxSpecs = []boxSpec{
	{ID: 101, Kind: "imbox", Name: "Imbox", Share: 0.8687, Exact10K: 8687, SeenRate: 0.975, AttachRate: 0.270, BubbleRate: 0.0009, MutedRate: 0.0021},
	{ID: 102, Kind: "trailbox", Name: "Paper Trail", Share: 0.0986, Exact10K: 986, SeenRate: 0.426, AttachRate: 0.404},
	{ID: 103, Kind: "laterbox", Name: "Reply Later", Share: 0.0184, Exact10K: 184, SeenRate: 1.000, AttachRate: 0.194},
	{ID: 104, Kind: "asidebox", Name: "Set Aside", Share: 0.0108, Exact10K: 108, SeenRate: 1.000, AttachRate: 0.305},
	{ID: 105, Kind: "feedbox", Name: "The Feed", Share: 0.0032, Exact10K: 32, SeenRate: 0.708, AttachRate: 0.042},
	{ID: 106, Kind: "bubblebox", Name: "Bubble Up", Share: 0.0003, Exact10K: 3, SeenRate: 1.000, AttachRate: 0.333},
}

// Generate deterministically builds an in-memory Dataset matching the exact
// aggregate shape and distributions of SPEC.md with zero PII.
func Generate(cfg Config) (*Dataset, error) {
	started := time.Now()
	cfg = cfg.withDefaults()

	seedU64 := uint64(cfg.Seed)                                     //nolint:gosec // deterministic non-cryptographic seed conversion
	r := rand.New(rand.NewPCG(seedU64, seedU64^0x9e3779b97f4a7c15)) //nolint:gosec // deterministic synthetic dataset PRNG

	windowEnd := time.Date(2026, 12, 6, 20, 0, 0, 0, time.UTC)
	windowStart := time.Date(2019, 4, 23, 0, 0, 0, 0, time.UTC)
	recentCutoff := windowEnd.Add(-30 * 24 * time.Hour)
	baseURL := strings.TrimRight(cfg.BaseURL, "/")

	userEmail := "jordan.avery@synthetic.invalid"
	userAvatarURL := fmt.Sprintf("%s/avatars/%s.svg", baseURL, avatarSlug(userEmail))
	user := store.ContactRecord{
		ID:                    1000,
		AccountID:             cfg.AccountID,
		Name:                  "Jordan Avery",
		EmailAddress:          userEmail,
		AvatarURL:             userAvatarURL,
		AvatarBackgroundColor: synthAvatarColors[0],
		Initials:              "JA",
		AvatarPath:            store.AvatarFilename(userAvatarURL, "image/svg+xml"),
		UpdatedAt:             windowEnd.Format(time.RFC3339),
	}

	ds := &Dataset{
		Config:          cfg,
		GeneratedAt:     windowEnd,
		WindowStart:     windowStart,
		WindowEnd:       windowEnd,
		User:            user,
		AccountName:     "Personal (Synthetic)",
		PostingFolders:  make(map[int64][]int64),
		MutedPostingIDs: make(map[int64]bool),
		BoxByID:         make(map[int64]store.BoxRecord, len(defaultBoxSpecs)),
		BoxByKind:       make(map[string]store.BoxRecord, len(defaultBoxSpecs)),
		ContactByID:     make(map[int64]store.ContactRecord),
		FolderByID:      make(map[int64]store.FolderRecord, len(synthLabels)),
		PostingByID:     make(map[int64]*store.PostingRecord, cfg.Count),
		PostingByTopic:  make(map[int64]*store.PostingRecord, cfg.Count),
		EntriesByTopic:  make(map[int64][]int, cfg.Count),
	}

	// 1. Boxes (6).
	for _, bs := range defaultBoxSpecs {
		b := store.BoxRecord{
			ID:          bs.ID,
			AccountID:   cfg.AccountID,
			Kind:        bs.Kind,
			Name:        bs.Name,
			FeedSince:   windowEnd.Add(-30 * time.Second).Format("2006-01-02T15:04:05.000Z"),
			FeedVersion: "1",
			FullySynced: true,
			SyncedAt:    windowEnd.Format(time.RFC3339),
		}
		ds.Boxes = append(ds.Boxes, b)
		ds.BoxByID[b.ID] = b
		ds.BoxByKind[b.Kind] = b
	}

	// 2. Folders / Labels (8).
	for i, name := range synthLabels {
		f := store.FolderRecord{
			ID:        int64(201 + i),
			Name:      name,
			CreatedAt: windowStart.Add(time.Duration(i*7) * 24 * time.Hour).Format(time.RFC3339),
			UpdatedAt: windowEnd.Format(time.RFC3339),
		}
		ds.Folders = append(ds.Folders, f)
		ds.FolderByID[f.ID] = f
	}

	// 3. Contacts (~5,700 for 10k, scaled proportionally with minimum floor).
	scale := float64(cfg.Count) / float64(DefaultCount)
	contactTarget := max(60, int(math.Round(5700*scale)))
	distinctSenderTarget := max(20, int(math.Round(2560*scale)))
	if distinctSenderTarget > contactTarget {
		contactTarget = distinctSenderTarget
	}
	if cfg.Count < distinctSenderTarget {
		distinctSenderTarget = cfg.Count
	}

	contacts := make([]store.ContactRecord, 0, contactTarget)
	contactCategories := make([]string, 0, contactTarget)
	usedEmails := make(map[string]bool, contactTarget+32)
	usedEmails[user.EmailAddress] = true

	makeContact := func(id int64, name, email string) store.ContactRecord {
		color := synthAvatarColors[int(id)%len(synthAvatarColors)]
		avatarURL := fmt.Sprintf("%s/avatars/%s.svg", baseURL, avatarSlug(email))
		return store.ContactRecord{
			ID:                    id,
			AccountID:             cfg.AccountID,
			Name:                  name,
			EmailAddress:          email,
			AvatarURL:             avatarURL,
			AvatarBackgroundColor: color,
			Initials:              syntheticInitials(name),
			AvatarPath:            store.AvatarFilename(avatarURL, "image/svg+xml"),
			UpdatedAt:             windowEnd.Format(time.RFC3339),
		}
	}

	// First add curated procedural service senders (ID 1001..).
	nextContactID := int64(1001)
	for _, svc := range synthServiceSenders {
		email := svc.Local + "@" + svc.Domain
		usedEmails[email] = true
		c := makeContact(nextContactID, svc.Name, email)
		contacts = append(contacts, c)
		contactCategories = append(contactCategories, svc.Category)
		ds.ContactByID[c.ID] = c
		nextContactID++
	}

	// Fill remaining contacts with deterministic RFC 2606 human/service contacts.
	for len(contacts) < contactTarget {
		idx := len(contacts)
		fn := synthFirstNames[r.IntN(len(synthFirstNames))]
		ln := synthLastNames[r.IntN(len(synthLastNames))]
		dom := AllowedDomains[idx%len(AllowedDomains)]
		var name, local, cat string
		if idx%7 == 0 {
			sub := synthSubdomains[idx%len(synthSubdomains)]
			name = fmt.Sprintf("%s Desk %d", fn, idx)
			local = fmt.Sprintf("notices-%d", idx)
			dom = sub + "." + AllowedDomains[idx%len(AllowedDomains)]
			cat = "newsletter"
		} else {
			name = fmt.Sprintf("%s %s", fn, ln)
			local = fmt.Sprintf("%s.%s.%d", strings.ToLower(fn), strings.ToLower(ln), idx)
			cat = "team"
		}
		email := local + "@" + dom
		for usedEmails[email] {
			idx++
			email = fmt.Sprintf("%s.%d@%s", local, idx, dom)
		}
		usedEmails[email] = true
		c := makeContact(nextContactID, name, email)
		contacts = append(contacts, c)
		contactCategories = append(contactCategories, cat)
		ds.ContactByID[c.ID] = c
		nextContactID++
	}
	ds.Contacts = contacts

	// 4. Allocate exact box counts.
	boxCounts := allocateBoxCounts(cfg.Count)

	// 5. Build sender indices following Zipf/power-law with top automated sender ~15%.
	senderIndices := buildSenderAssignments(r, cfg.Count, distinctSenderTarget)

	// 6. Determine bundle count (~0.32%, exact 32 for 10,000).
	bundleTarget := int(math.Round(float64(cfg.Count) * 0.0032))
	if cfg.Count >= 1000 && bundleTarget == 0 {
		bundleTarget = 1
	}

	// 7. Generate postings across boxes.
	totalSpan := windowEnd.Sub(windowStart)
	oldSpan := recentCutoff.Sub(windowStart)
	recentSpan := windowEnd.Sub(recentCutoff)

	postings := make([]store.PostingRecord, 0, cfg.Count)
	postingBoxOrder := make([]int, 0, cfg.Count)
	for boxIdx, cnt := range boxCounts {
		for range cnt {
			postingBoxOrder = append(postingBoxOrder, boxIdx)
		}
	}
	// Assign timestamps to each posting (6.5% in recent month, exponential decay backward),
	// then sort postings newest-first within global stream while keeping exact box counts.
	timestamps := make([]time.Time, cfg.Count)
	recentCount := int(math.Round(float64(cfg.Count) * 0.065))
	for i := range cfg.Count {
		if i < recentCount {
			offset := time.Duration(r.Float64() * float64(recentSpan))
			timestamps[i] = windowEnd.Add(-offset)
		} else {
			// Exponential decay backward over 7.6 years: u in (0, 1], skewed toward recent years.
			u := r.Float64()
			// Beta-like power curve: u^2.2 gives heavier density in recent years with tail to 2019-04-23.
			frac := math.Pow(u, 2.2)
			offset := time.Duration(frac * float64(oldSpan))
			t := recentCutoff.Add(-offset)
			if t.Before(windowStart) {
				t = windowStart
			}
			timestamps[i] = t
		}
	}
	_ = totalSpan
	sort.Slice(timestamps, func(i, j int) bool {
		return timestamps[i].After(timestamps[j])
	})

	// Shuffle box assignment across timestamps, biasing feedbox/bubblebox slightly toward recent half.
	r.Shuffle(len(postingBoxOrder), func(i, j int) {
		postingBoxOrder[i], postingBoxOrder[j] = postingBoxOrder[j], postingBoxOrder[i]
	})

	// Compute per-box boolean flags accurately by exact counts per box.
	type boxFlags struct {
		seen    []bool
		attach  []bool
		bubbled []bool
		muted   []bool
	}
	flagsByBox := make([]boxFlags, len(defaultBoxSpecs))
	for bi, bs := range defaultBoxSpecs {
		n := boxCounts[bi]
		bf := boxFlags{
			seen:    makeExactBools(r, n, bs.SeenRate),
			attach:  makeExactBools(r, n, bs.AttachRate),
			bubbled: makeExactBools(r, n, bs.BubbleRate),
			muted:   makeExactBools(r, n, bs.MutedRate),
		}
		flagsByBox[bi] = bf
	}
	boxCursor := make([]int, len(defaultBoxSpecs))

	// Choose which postings are bundles (spread across imbox postings).
	isBundlePosting := make([]bool, cfg.Count)
	bundlesPlaced := 0
	for i := 0; i < cfg.Count && bundlesPlaced < bundleTarget; i++ {
		if defaultBoxSpecs[postingBoxOrder[i]].Kind == "imbox" && i%max(1, cfg.Count/(bundleTarget+1)) == 0 {
			isBundlePosting[i] = true
			bundlesPlaced++
		}
	}
	for i := 0; i < cfg.Count && bundlesPlaced < bundleTarget; i++ {
		if !isBundlePosting[i] && defaultBoxSpecs[postingBoxOrder[i]].Kind == "imbox" {
			isBundlePosting[i] = true
			bundlesPlaced++
		}
	}

	nextPostingID := int64(10001)
	nextTopicID := int64(100001)

	for i := range cfg.Count {
		bi := postingBoxOrder[i]
		bs := defaultBoxSpecs[bi]
		idxInBox := boxCursor[bi]
		boxCursor[bi]++
		bf := flagsByBox[bi]

		senderIdx := senderIndices[i]
		sender := contacts[senderIdx]
		category := contactCategories[senderIdx]
		if bs.Kind == "feedbox" {
			category = "newsletter"
		} else if bs.Kind == "trailbox" && r.Float64() < 0.7 {
			if r.Float64() < 0.55 {
				category = "invoice"
			} else {
				category = "shipping"
			}
		}

		pid := nextPostingID
		nextPostingID++

		kind := "topic"
		var tid int64
		if isBundlePosting[i] {
			kind = "bundle"
		} else {
			tid = nextTopicID
			nextTopicID++
		}

		activeAt := timestamps[i]
		subj := BuildProceduralSubject(r, category, i)
		if kind == "bundle" {
			subj = fmt.Sprintf("%s Bundle (%d updates)", sender.Name, 3+r.IntN(5))
		}
		summary := synthParagraphs[i%len(synthParagraphs)]
		if len(summary) > 120 {
			summary = summary[:117] + "..."
		}

		appURL := fmt.Sprintf("%s/topics/%d", baseURL, tid)
		if kind == "bundle" {
			appURL = fmt.Sprintf("%s/contacts/%d", baseURL, sender.ID)
		}

		p := store.PostingRecord{
			ID:                pid,
			AccountID:         cfg.AccountID,
			BoxID:             bs.ID,
			BoxKind:           bs.Kind,
			TopicID:           tid,
			Kind:              kind,
			Subject:           subj,
			Summary:           summary,
			SenderName:        sender.Name,
			SenderEmail:       sender.EmailAddress,
			SenderContactID:   sender.ID,
			SenderAvatarURL:   sender.AvatarURL,
			SenderAvatarColor: sender.AvatarBackgroundColor,
			SenderAvatarPath:  sender.AvatarPath,
			Seen:              bf.seen[idxInBox],
			BubbledUp:         bf.bubbled[idxInBox],
			ActiveAt:          activeAt.Format(time.RFC3339),
			CreatedAt:         activeAt.Format(time.RFC3339),
			EntryCount:        1,
			HasAttachments:    bf.attach[idxInBox],
			BlockedTrackers:   category == "newsletter" && r.Float64() < 0.65,
			AppURL:            appURL,
			Hydrated:          kind != "bundle",
		}
		if bf.muted[idxInBox] {
			ds.MutedPostingIDs[pid] = true
		}
		postings = append(postings, p)
	}
	ds.Postings = postings
	for i := range ds.Postings {
		p := &ds.Postings[i]
		ds.PostingByID[p.ID] = p
		if p.TopicID > 0 {
			ds.PostingByTopic[p.TopicID] = p
		}
	}

	// 8. Generate Entries for all topic postings matching thread-size & entry-kind distributions.
	topicIndexes := make([]int, 0, cfg.Count)
	for i := range ds.Postings {
		if ds.Postings[i].TopicID > 0 {
			topicIndexes = append(topicIndexes, i)
		}
	}
	threadSizes := buildThreadSizes(r, len(topicIndexes))

	// Estimate total entries to build exact entry-kind schedule.
	totalTopicEntries := 0
	for _, sz := range threadSizes {
		totalTopicEntries += sz
	}

	// Build non-first entry kinds so overall ratios match:
	// message 92.44%, comment 4.75%, access_notice 2.57%, announcement 0.18%, auto_response 0.07%.
	nonFirstTotal := totalTopicEntries - len(topicIndexes)
	extraKinds := buildExtraEntryKinds(r, totalTopicEntries, len(topicIndexes), nonFirstTotal)
	extraKindCursor := 0

	nextEntryID := int64(200001)
	ds.Entries = make([]EntryMeta, 0, totalTopicEntries+20)

	for ti, pIdx := range topicIndexes {
		p := &ds.Postings[pIdx]
		sz := threadSizes[ti]
		p.EntryCount = sz

		activeAt, _ := time.Parse(time.RFC3339, p.ActiveAt)
		firstAt := activeAt
		if sz > 1 {
			spanHours := min(24*30, sz*18)
			firstAt = activeAt.Add(-time.Duration(spanHours) * time.Hour)
			if firstAt.Before(windowStart) {
				firstAt = windowStart
			}
		}
		p.CreatedAt = firstAt.Format(time.RFC3339)

		senderIdx := int(p.SenderContactID - 1001)
		if senderIdx < 0 || senderIdx >= len(contacts) {
			senderIdx = 0
		}
		origSender := contacts[senderIdx]
		cat := contactCategories[senderIdx]
		if p.BoxKind == "feedbox" {
			cat = "newsletter"
		}

		for ei := range sz {
			var entryTime time.Time
			if sz == 1 {
				entryTime = activeAt
			} else if ei == sz-1 {
				entryTime = activeAt
			} else {
				frac := float64(ei) / float64(sz-1)
				entryTime = firstAt.Add(time.Duration(frac * float64(activeAt.Sub(firstAt))))
			}

			kind := "message"
			if ei > 0 && extraKindCursor < len(extraKinds) {
				kind = extraKinds[extraKindCursor]
				extraKindCursor++
			}

			entrySender := origSender
			if ei > 0 {
				if kind == "comment" {
					entrySender = user
				} else if ei%2 == 1 {
					entrySender = user
				} else if sz > 3 && r.Float64() < 0.35 {
					entrySender = contacts[r.IntN(len(contacts))]
				}
			}

			toList := fmt.Sprintf("%s <%s>", user.Name, user.EmailAddress)
			ccList := ""
			if entrySender.ID == user.ID {
				toList = fmt.Sprintf("%s <%s>", origSender.Name, origSender.EmailAddress)
			}
			if sz >= 4 && r.Float64() < 0.25 {
				ccContact := contacts[r.IntN(len(contacts))]
				ccList = fmt.Sprintf("%s <%s>", ccContact.Name, ccContact.EmailAddress)
			}

			targetText, targetHTML := sampleBodySizes(r, cat)
			var atts []AttachmentSpec
			if p.HasAttachments && ei == sz-1 {
				attCount := 1
				if r.Float64() < 0.22 {
					attCount = 2
				}
				for ai := range attCount {
					tmpl := synthAttachmentTemplates[(int(p.ID)+ai)%len(synthAttachmentTemplates)]
					span := tmpl.MaxBytes - tmpl.MinBytes
					szBytes := tmpl.MinBytes + r.Int64N(span+1)
					atts = append(atts, AttachmentSpec{
						Filename:    fmt.Sprintf("%d-%s", p.ID, tmpl.Filename),
						ContentType: tmpl.ContentType,
						ByteSize:    szBytes,
						Key:         fmt.Sprintf("syn-%d-%d", nextEntryID, ai),
					})
				}
			}

			em := EntryMeta{
				Record: store.EntryRecord{
					ID:                nextEntryID,
					TopicID:           p.TopicID,
					AccountID:         cfg.AccountID,
					Kind:              kind,
					SenderName:        entrySender.Name,
					SenderEmail:       entrySender.EmailAddress,
					SenderAvatarURL:   entrySender.AvatarURL,
					SenderAvatarColor: entrySender.AvatarBackgroundColor,
					SenderAvatarPath:  entrySender.AvatarPath,
					ToList:            toList,
					CCList:            ccList,
					Subject:           p.Subject,
					CreatedAt:         entryTime.Format(time.RFC3339),
					HasBody:           true,
				},
				TemplateKind: cat,
				TargetHTML:   targetHTML,
				TargetText:   targetText,
				Seed:         seedU64 ^ uint64(nextEntryID*2654435761), //nolint:gosec // deterministic non-cryptographic per-entry seed
				Attachments:  atts,
			}
			if cfg.PopulateEntryBodies {
				em.Record.BodyHTML, em.Record.BodyText = RenderEntryContent(em)
			}
			idx := len(ds.Entries)
			ds.Entries = append(ds.Entries, em)
			ds.EntriesByTopic[p.TopicID] = append(ds.EntriesByTopic[p.TopicID], idx)
			nextEntryID++
		}
	}

	// 9. Screener Clearances (~15 pending for 10k).
	clearanceTarget := max(1, int(math.Round(15*scale)))
	for ci := range clearanceTarget {
		cid := int64(3001 + ci)
		tid := int64(900001 + ci)
		eid := nextEntryID
		nextEntryID++

		pName := fmt.Sprintf("%s %s", synthFirstNames[(ci*5+3)%len(synthFirstNames)], synthLastNames[(ci*7+2)%len(synthLastNames)])
		pEmail := fmt.Sprintf("screener.petitioner.%d@%s", ci+1, AllowedDomains[ci%len(AllowedDomains)])
		pColor := synthAvatarColors[(ci+2)%len(synthAvatarColors)]
		pAvatarURL := fmt.Sprintf("%s/avatars/%s.svg", baseURL, avatarSlug(pEmail))
		petitioner := store.ContactRecord{
			ID:                    nextContactID,
			AccountID:             cfg.AccountID,
			Name:                  pName,
			EmailAddress:          pEmail,
			AvatarURL:             pAvatarURL,
			AvatarBackgroundColor: pColor,
			Initials:              syntheticInitials(pName),
			AvatarPath:            store.AvatarFilename(pAvatarURL, "image/svg+xml"),
			UpdatedAt:             windowEnd.Format(time.RFC3339),
		}
		nextContactID++

		createdAt := windowEnd.Add(-time.Duration(ci*4+1) * time.Hour).Format(time.RFC3339)
		subj := fmt.Sprintf("Introduction & Partnership Inquiry #%d", ci+1)
		summary := "Hello! Wanted to introduce our synthetic workspace update for your review."

		clr := store.ClearanceRecord{
			ID:                cid,
			AccountID:         cfg.AccountID,
			TopicID:           tid,
			SenderName:        petitioner.Name,
			SenderEmail:       petitioner.EmailAddress,
			SenderAvatarURL:   petitioner.AvatarURL,
			SenderAvatarColor: petitioner.AvatarBackgroundColor,
			SenderAvatarPath:  petitioner.AvatarPath,
			Subject:           subj,
			Summary:           summary,
			CreatedAt:         createdAt,
			SenderContactID:   petitioner.ID,
		}
		ds.Clearances = append(ds.Clearances, ClearanceMeta{
			Record:     clr,
			Petitioner: petitioner,
			EntryKind:  "message",
		})

		em := EntryMeta{
			Record: store.EntryRecord{
				ID:                eid,
				TopicID:           tid,
				AccountID:         cfg.AccountID,
				Kind:              "message",
				SenderName:        petitioner.Name,
				SenderEmail:       petitioner.EmailAddress,
				SenderAvatarURL:   petitioner.AvatarURL,
				SenderAvatarColor: petitioner.AvatarBackgroundColor,
				SenderAvatarPath:  petitioner.AvatarPath,
				ToList:            fmt.Sprintf("%s <%s>", user.Name, user.EmailAddress),
				Subject:           subj,
				CreatedAt:         createdAt,
				HasBody:           true,
			},
			TemplateKind: "team",
			TargetHTML:   1800,
			TargetText:   600,
			Seed:         seedU64 ^ uint64(eid*2654435761), //nolint:gosec // deterministic non-cryptographic per-entry seed
		}
		if cfg.PopulateEntryBodies {
			em.Record.BodyHTML, em.Record.BodyText = RenderEntryContent(em)
		}
		eIdx := len(ds.Entries)
		ds.Entries = append(ds.Entries, em)
		ds.EntriesByTopic[tid] = append(ds.EntriesByTopic[tid], eIdx)
	}

	// 10. Tag ~150 postings across the 8 synthetic labels.
	labeledTarget := min(cfg.Count, max(1, int(math.Round(150*scale))))
	step := max(1, cfg.Count/labeledTarget)
	labeledCount := 0
	for i := 0; i < cfg.Count && labeledCount < labeledTarget; i += step {
		p := ds.Postings[i]
		fid := ds.Folders[labeledCount%len(ds.Folders)].ID
		fids := []int64{fid}
		if labeledCount%5 == 0 && len(ds.Folders) > 1 {
			fid2 := ds.Folders[(labeledCount+3)%len(ds.Folders)].ID
			if fid2 != fid {
				fids = append(fids, fid2)
			}
		}
		ds.PostingFolders[p.ID] = fids
		labeledCount++
	}

	ds.Stats = ds.computeStats(recentCutoff)
	ds.Stats.GenerateDurationMs = time.Since(started).Milliseconds()
	return ds, nil
}

func allocateBoxCounts(total int) []int {
	counts := make([]int, len(defaultBoxSpecs))
	if total == DefaultCount {
		for i, bs := range defaultBoxSpecs {
			counts[i] = bs.Exact10K
		}
		return counts
	}
	assigned := 0
	for i, bs := range defaultBoxSpecs {
		c := int(math.Round(float64(total) * bs.Share))
		if i > 0 && c == 0 && total >= 100 && bs.Share >= 0.003 {
			c = 1
		}
		counts[i] = c
		assigned += c
	}
	counts[0] += total - assigned
	if counts[0] < 0 {
		counts[0] = 0
	}
	return counts
}

func buildSenderAssignments(r *rand.Rand, total, distinctSenders int) []int {
	out := make([]int, total)
	if total == 0 || distinctSenders <= 0 {
		return out
	}

	// Top automated sender gets ~15% of postings.
	topCount := int(math.Round(float64(total) * 0.15))
	pos := 0
	for pos < topCount && pos < total {
		out[pos] = 0
		pos++
	}

	// Guarantee every remaining active sender appears at least once when budget allows.
	maxDistinct := min(distinctSenders, total-pos+1)
	for s := 1; s < maxDistinct && pos < total; s++ {
		out[pos] = s
		pos++
	}

	// Remaining slots use Zipf power-law over [1, maxDistinct).
	if maxDistinct > 2 && pos < total {
		z := rand.NewZipf(r, 1.15, 1.5, uint64(maxDistinct-2))
		for pos < total {
			rank := int(z.Uint64()) + 1 //nolint:gosec // bounded by maxDistinct-2 above
			if rank >= maxDistinct {
				rank = maxDistinct - 1
			}
			out[pos] = rank
			pos++
		}
	}

	r.Shuffle(len(out), func(i, j int) {
		out[i], out[j] = out[j], out[i]
	})
	return out
}

func makeExactBools(r *rand.Rand, n int, rate float64) []bool {
	out := make([]bool, n)
	if n == 0 || rate <= 0 {
		return out
	}
	trueCount := min(n, max(0, int(math.Round(float64(n)*rate))))
	for i := range trueCount {
		out[i] = true
	}
	r.Shuffle(n, func(i, j int) {
		out[i], out[j] = out[j], out[i]
	})
	return out
}

func buildThreadSizes(r *rand.Rand, topicCount int) []int {
	out := make([]int, topicCount)
	if topicCount == 0 {
		return out
	}
	// Exact bucket shares: 1: 64.26%, 2: 12.40%, 3-5: 14.29%, 6-10: 5.80%, 11+: 3.25%.
	n1 := int(math.Round(float64(topicCount) * 0.6426))
	n2 := int(math.Round(float64(topicCount) * 0.1240))
	n35 := int(math.Round(float64(topicCount) * 0.1429))
	n610 := int(math.Round(float64(topicCount) * 0.0580))
	n11 := topicCount - n1 - n2 - n35 - n610
	if n11 < 0 {
		n1 += n11
		n11 = 0
	}

	pos := 0
	for range n1 {
		out[pos] = 1
		pos++
	}
	for range n2 {
		out[pos] = 2
		pos++
	}
	for range n35 {
		// Mean ~3.8 entries
		roll := r.Float64()
		switch {
		case roll < 0.45:
			out[pos] = 3
		case roll < 0.80:
			out[pos] = 4
		default:
			out[pos] = 5
		}
		pos++
	}
	for range n610 {
		// Mean ~7.5 entries
		out[pos] = 6 + r.IntN(5)
		pos++
	}
	for i := range n11 {
		if i == 0 && topicCount >= 1000 {
			out[pos] = 86 // observed max thread size
		} else {
			// Skewed tail in [11, 59] with mean ~18.0 so overall avg is ~2.44 (~24,400 entries).
			u := r.Float64()
			sz := 11 + int(math.Pow(u, 3.8)*48)
			out[pos] = sz
		}
		pos++
	}

	r.Shuffle(len(out), func(i, j int) {
		out[i], out[j] = out[j], out[i]
	})
	return out
}

func buildExtraEntryKinds(r *rand.Rand, totalEntries, firstCount, nonFirstCount int) []string {
	out := make([]string, nonFirstCount)
	if nonFirstCount <= 0 {
		return out
	}
	// Target counts across totalEntries:
	// comment: 4.75%, access_notice: 2.57%, announcement: 0.18%, auto_response: 0.07%
	// All non-message kinds live in non-first positions (or up to nonFirstCount).
	nComment := min(nonFirstCount, int(math.Round(float64(totalEntries)*0.0475)))
	rem := nonFirstCount - nComment
	nAccess := min(rem, int(math.Round(float64(totalEntries)*0.0257)))
	rem -= nAccess
	nAnnounce := min(rem, int(math.Round(float64(totalEntries)*0.0018)))
	rem -= nAnnounce
	nAuto := min(rem, int(math.Round(float64(totalEntries)*0.0007)))
	_ = firstCount

	pos := 0
	for range nComment {
		out[pos] = "comment"
		pos++
	}
	for range nAccess {
		out[pos] = "access_notice"
		pos++
	}
	for range nAnnounce {
		out[pos] = "announcement"
		pos++
	}
	for range nAuto {
		out[pos] = "auto_response"
		pos++
	}
	for pos < nonFirstCount {
		out[pos] = "message"
		pos++
	}
	r.Shuffle(len(out), func(i, j int) {
		out[i], out[j] = out[j], out[i]
	})
	return out
}

func sampleBodySizes(r *rand.Rand, category string) (textBytes, htmlBytes int) {
	roll := r.Float64()
	if category == "newsletter" && roll < 0.70 {
		// Newsletters skew heavier
		roll = 0.75 + r.Float64()*0.25
	}
	switch {
	case roll < 0.80:
		textBytes = 900 + r.IntN(1600)
		htmlBytes = 1600 + r.IntN(3200)
	case roll < 0.94:
		textBytes = 2800 + r.IntN(3200)
		htmlBytes = 9000 + r.IntN(12000)
	case roll < 0.99:
		textBytes = 7000 + r.IntN(6000)
		htmlBytes = 36000 + r.IntN(64000)
	default:
		textBytes = 10000 + r.IntN(10000)
		htmlBytes = 180000 + r.IntN(260000)
	}
	return textBytes, htmlBytes
}

func (ds *Dataset) computeStats(recentCutoff time.Time) Stats {
	st := Stats{
		Seed:              ds.Config.Seed,
		PostingCount:      len(ds.Postings),
		EntryCount:        len(ds.Entries),
		ContactCount:      len(ds.Contacts),
		ClearanceCount:    len(ds.Clearances),
		FolderCount:       len(ds.Folders),
		LabeledPostings:   len(ds.PostingFolders),
		BoxCounts:         make(map[string]int, len(defaultBoxSpecs)),
		BoxSeenCounts:     make(map[string]int, len(defaultBoxSpecs)),
		BoxAttachCounts:   make(map[string]int, len(defaultBoxSpecs)),
		BoxBubbledCounts:  make(map[string]int, len(defaultBoxSpecs)),
		BoxMutedCounts:    make(map[string]int, len(defaultBoxSpecs)),
		ThreadSizeBuckets: map[string]int{"1": 0, "2": 0, "3-5": 0, "6-10": 0, "11+": 0},
		EntryKindCounts:   make(map[string]int),
	}

	senderCounts := make(map[string]int)
	var subjSum int64
	var recentCount int
	var topicEntrySum int

	for _, p := range ds.Postings {
		st.BoxCounts[p.BoxKind]++
		if p.Seen {
			st.BoxSeenCounts[p.BoxKind]++
		}
		if p.HasAttachments {
			st.BoxAttachCounts[p.BoxKind]++
		}
		if p.BubbledUp {
			st.BoxBubbledCounts[p.BoxKind]++
		}
		if ds.MutedPostingIDs[p.ID] {
			st.BoxMutedCounts[p.BoxKind]++
		}
		if p.Kind == "bundle" {
			st.BundleCount++
		} else {
			st.TopicCount++
			topicEntrySum += p.EntryCount
			switch {
			case p.EntryCount == 1:
				st.ThreadSizeBuckets["1"]++
			case p.EntryCount == 2:
				st.ThreadSizeBuckets["2"]++
			case p.EntryCount <= 5:
				st.ThreadSizeBuckets["3-5"]++
			case p.EntryCount <= 10:
				st.ThreadSizeBuckets["6-10"]++
			default:
				st.ThreadSizeBuckets["11+"]++
			}
			if p.EntryCount > st.MaxThreadEntries {
				st.MaxThreadEntries = p.EntryCount
			}
		}

		senderCounts[p.SenderEmail]++
		subjLen := len(p.Subject)
		subjSum += int64(subjLen)
		if subjLen > st.MaxSubjectChars {
			st.MaxSubjectChars = subjLen
		}

		if st.EarliestActiveAt == "" || p.ActiveAt < st.EarliestActiveAt {
			st.EarliestActiveAt = p.ActiveAt
		}
		if st.LatestActiveAt == "" || p.ActiveAt > st.LatestActiveAt {
			st.LatestActiveAt = p.ActiveAt
		}
		if t, err := time.Parse(time.RFC3339, p.ActiveAt); err == nil && !t.Before(recentCutoff) {
			recentCount++
		}
	}

	st.DistinctSenders = len(senderCounts)
	for _, cnt := range senderCounts {
		if cnt > st.TopSenderCount {
			st.TopSenderCount = cnt
		}
	}
	if st.PostingCount > 0 {
		st.TopSenderShare = float64(st.TopSenderCount) / float64(st.PostingCount)
		st.AvgSubjectChars = float64(subjSum) / float64(st.PostingCount)
		st.RecentMonthRatio = float64(recentCount) / float64(st.PostingCount)
	}
	if st.TopicCount > 0 {
		st.AvgEntriesPerTopic = float64(topicEntrySum) / float64(st.TopicCount)
	}

	var textSum, htmlSum int64
	for _, em := range ds.Entries {
		st.EntryKindCounts[em.Record.Kind]++
		tLen := len(em.Record.BodyText)
		if tLen == 0 {
			tLen = em.TargetText
		}
		hLen := len(em.Record.BodyHTML)
		if hLen == 0 {
			hLen = em.TargetHTML
		}
		textSum += int64(tLen)
		htmlSum += int64(hLen)
		if hLen > st.MaxBodyHTMLBytes {
			st.MaxBodyHTMLBytes = hLen
		}
	}
	if st.EntryCount > 0 {
		st.AvgBodyTextBytes = float64(textSum) / float64(st.EntryCount)
		st.AvgBodyHTMLBytes = float64(htmlSum) / float64(st.EntryCount)
	}

	return st
}
