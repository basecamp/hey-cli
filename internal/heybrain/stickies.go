package heybrain

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/basecamp/hey-sdk/go/pkg/generated"

	"github.com/basecamp/hey-cli/internal/apierr"
	"github.com/basecamp/hey-cli/internal/store"
)

const (
	cachedStickiesMetaKey = "cached_stickies"
	defaultStickyLimit    = 100
	maxStickyBodyLength   = 8000
)

func normalizeStickySize(size string, allowEmpty bool) (string, error) {
	s := strings.ToLower(strings.TrimSpace(size))
	if s == "" {
		if allowEmpty {
			return "", nil
		}
		return "small", nil
	}
	switch s {
	case "small", "medium", "large":
		return s, nil
	default:
		return "", apierr.ErrUsage("invalid sticky size: " + size)
	}
}

func validateStickyBody(body string) error {
	if utf8.RuneCountInString(body) > maxStickyBodyLength {
		return apierr.ErrUsage("sticky body exceeds 8000 characters")
	}
	return nil
}

func stickyFromGenerated(s generated.Sticky) StickyDTO {
	size := strings.ToLower(strings.TrimSpace(s.Size))
	if size == "" {
		size = "small"
	}
	dto := StickyDTO{
		ID:   s.Id,
		Body: s.Body,
		Size: size,
	}
	if !s.CreatedAt.IsZero() {
		dto.CreatedAt = s.CreatedAt.UTC().Format(time.RFC3339)
	}
	if !s.UpdatedAt.IsZero() {
		dto.UpdatedAt = s.UpdatedAt.UTC().Format(time.RFC3339)
	}
	return dto
}

func resolveMappedStickyIDTx(ctx context.Context, tx *sql.Tx, id int64) int64 {
	if id >= 0 {
		return id
	}
	var raw string
	key := "sticky_id_map:" + strconv.FormatInt(id, 10)
	if err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&raw); err == nil {
		if parsed, pErr := strconv.ParseInt(strings.TrimSpace(raw), 10, 64); pErr == nil && parsed > 0 {
			return parsed
		}
	}
	return id
}

func loadCachedStickiesTx(ctx context.Context, tx *sql.Tx) []StickyDTO {
	var raw string
	if err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, cachedStickiesMetaKey).Scan(&raw); err != nil || strings.TrimSpace(raw) == "" {
		return []StickyDTO{}
	}
	var items []StickyDTO
	if json.Unmarshal([]byte(raw), &items) != nil || items == nil {
		return []StickyDTO{}
	}
	return items
}

func saveCachedStickiesTx(ctx context.Context, tx *sql.Tx, items []StickyDTO) error {
	if items == nil {
		items = []StickyDTO{}
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT OR REPLACE INTO meta(key, value) VALUES(?, ?)`, cachedStickiesMetaKey, string(raw))
	return err
}

func applyStickyMutationToList(items []StickyDTO, kind string, p store.OutboxPayload) []StickyDTO {
	out := make([]StickyDTO, len(items))
	copy(out, items)

	switch kind {
	case "sticky_create":
		id := p.TempStickyID
		if id == 0 {
			id = p.StickyID
		}
		if id == 0 {
			return out
		}
		size := p.StickySize
		if size == "" {
			size = "small"
		}
		for i := range out {
			if out[i].ID == id {
				if p.StickyBody != "" {
					out[i].Body = p.StickyBody
				}
				out[i].Size = size
				if p.CreatedAt != "" {
					out[i].UpdatedAt = p.CreatedAt
				}
				return out
			}
		}
		created := StickyDTO{
			ID:        id,
			Body:      p.StickyBody,
			Size:      size,
			CreatedAt: p.CreatedAt,
			UpdatedAt: p.CreatedAt,
		}
		return append([]StickyDTO{created}, out...)

	case "sticky_update":
		for i := range out {
			if out[i].ID == p.StickyID {
				if p.StickyBody != "" {
					out[i].Body = p.StickyBody
				}
				if p.StickySize != "" {
					out[i].Size = p.StickySize
				}
				if p.CreatedAt != "" {
					out[i].UpdatedAt = p.CreatedAt
				}
				break
			}
		}
		return out

	case "sticky_delete":
		filtered := out[:0]
		for _, item := range out {
			if item.ID != p.StickyID {
				filtered = append(filtered, item)
			}
		}
		return filtered

	case "sticky_move":
		if p.StickyPosition == nil {
			return out
		}
		fromIdx := -1
		for i := range out {
			if out[i].ID == p.StickyID {
				fromIdx = i
				break
			}
		}
		if fromIdx < 0 {
			return out
		}
		moved := out[fromIdx]
		without := append(out[:fromIdx], out[fromIdx+1:]...)
		target := *p.StickyPosition
		if target < 0 {
			target = 0
		}
		if target > len(without) {
			target = len(without)
		}
		res := make([]StickyDTO, 0, len(without)+1)
		res = append(res, without[:target]...)
		res = append(res, moved)
		res = append(res, without[target:]...)
		return res
	}
	return out
}

func overlayPendingStickiesTx(ctx context.Context, tx *sql.Tx, items []StickyDTO) []StickyDTO {
	rows, err := tx.QueryContext(ctx, `
		SELECT kind, payload_json
		FROM pending_mutations
		WHERE status IN ('pending', 'in_flight')
		  AND kind IN ('sticky_create', 'sticky_update', 'sticky_delete', 'sticky_move')
		ORDER BY id ASC
	`)
	if err != nil {
		return items
	}
	defer func() { _ = rows.Close() }()

	out := items
	for rows.Next() {
		var kind, raw string
		if scanErr := rows.Scan(&kind, &raw); scanErr != nil {
			break
		}
		var p store.OutboxPayload
		if json.Unmarshal([]byte(raw), &p) == nil {
			out = applyStickyMutationToList(out, kind, p)
		}
	}
	return out
}

func sliceStickies(items []StickyDTO, limit int) []StickyDTO {
	if limit > 0 && len(items) > limit {
		return items[:limit]
	}
	return items
}

func (e *Engine) ListStickies(ctx context.Context, limit int) ([]StickyDTO, error) {
	if !e.identityVerified.Load() {
		return nil, apierr.ErrAuth("verifying account identity")
	}
	if limit <= 0 || limit > defaultStickyLimit {
		limit = defaultStickyLimit
	}
	epoch := e.currentIdentityEpoch()

	if sdk := e.sdk(); sdk != nil {
		if listed, err := sdk.Stickies().List(ctx, defaultStickyLimit); err == nil && listed != nil {
			serverItems := make([]StickyDTO, len(*listed))
			for i, s := range *listed {
				serverItems[i] = stickyFromGenerated(s)
			}
			if e.store != nil {
				var merged []StickyDTO
				txErr := e.store.WithWriteTx(ctx, func(tx *sql.Tx) error {
					if !e.identityVerified.Load() || e.currentIdentityEpoch() != epoch {
						return apierr.ErrAuth("verifying account identity")
					}
					merged = overlayPendingStickiesTx(ctx, tx, serverItems)
					return saveCachedStickiesTx(ctx, tx, merged)
				})
				if txErr != nil {
					return nil, txErr
				}
				return sliceStickies(merged, limit), nil
			}
			if !e.identityVerified.Load() || e.currentIdentityEpoch() != epoch {
				return nil, apierr.ErrAuth("verifying account identity")
			}
			return sliceStickies(serverItems, limit), nil
		}
	}

	if !e.identityVerified.Load() || e.currentIdentityEpoch() != epoch {
		return nil, apierr.ErrAuth("verifying account identity")
	}
	if e.store != nil {
		if raw, err := e.store.GetMeta(ctx, cachedStickiesMetaKey); err == nil && raw != "" {
			var cached []StickyDTO
			if json.Unmarshal([]byte(raw), &cached) == nil {
				return sliceStickies(cached, limit), nil
			}
		}
	}
	return []StickyDTO{}, nil
}
