package memory

import (
	"context"
	"database/sql"
	"encoding/binary"
	"math"
	"sort"
	"strings"
)

const (
	recallMinSimilarity = 0.30
	searchMinSimilarity = 0.32
)

func encodeEmbedding(vec []float32) []byte {
	if len(vec) == 0 {
		return nil
	}
	buf := make([]byte, 4*len(vec))
	for i, v := range vec {
		binary.LittleEndian.PutUint32(buf[i*4:], math.Float32bits(v))
	}
	return buf
}

func decodeEmbedding(raw []byte) []float32 {
	if len(raw) == 0 || len(raw)%4 != 0 {
		return nil
	}
	vec := make([]float32, len(raw)/4)
	for i := range vec {
		vec[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4:]))
	}
	return vec
}

func cosineSimilarity(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, normA, normB float64
	for i := range a {
		fa, fb := float64(a[i]), float64(b[i])
		if math.IsNaN(fa) || math.IsNaN(fb) || math.IsInf(fa, 0) || math.IsInf(fb, 0) {
			return 0
		}
		dot += fa * fb
		normA += fa * fa
		normB += fb * fb
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return dot / (math.Sqrt(normA) * math.Sqrt(normB))
}

func (s *Store) SetEmbedding(ctx context.Context, memoryID int64, model string, vec []float32) error {
	model = strings.TrimSpace(model)
	if model == "" || len(vec) == 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE memories SET embedding = ?, embedding_model = ? WHERE id = ?`,
		encodeEmbedding(vec), model, memoryID)
	return err
}

func (s *Store) MissingEmbeddings(ctx context.Context, model string, limit int) ([]Memory, error) {
	model = strings.TrimSpace(model)
	if model == "" || limit < 1 {
		return nil, nil
	}
	now := s.now().UTC().Unix()
	rows, err := s.db.QueryContext(ctx, `SELECT `+columns+` FROM memories
		WHERE `+active+` AND (embedding IS NULL OR embedding_model != ?)
		ORDER BY updated_at DESC, id DESC LIMIT ?`, now, model, limit)
	if err != nil {
		return nil, err
	}
	return scanRows(rows, nil, nil)
}

type embeddedMemory struct {
	memory Memory
	sim    float64
	score  float64
}

func (s *Store) ftsMatches(ctx context.Context, chatID, userID int64, query string, now int64, excludePinned bool, limit int) ([]Memory, error) {
	expression := ftsExpression(query)
	if expression == "" || limit < 1 {
		return nil, nil
	}
	extra := ""
	if excludePinned {
		extra = " AND m.kind != 'pinned'"
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+prefixedColumns("m.")+`
		FROM memories_fts AS f
		JOIN memories AS m ON m.id = f.rowid
		WHERE memories_fts MATCH ? AND m.chat_id = ? AND m.user_id = ?`+extra+`
			AND (m.expires_at IS NULL OR m.expires_at > ?)
		ORDER BY bm25(memories_fts), m.updated_at DESC
		LIMIT ?`, expression, chatID, userID, now, limit)
	if err != nil {
		return nil, err
	}
	return scanRows(rows, nil, nil)
}

func (s *Store) likeMatches(ctx context.Context, chatID, userID int64, query string, now int64, limit int) ([]Memory, error) {
	needle := normalize(query)
	if needle == "" || limit < 1 {
		return nil, nil
	}
	escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(needle)
	rows, err := s.db.QueryContext(ctx, `SELECT `+columns+` FROM memories
		WHERE chat_id = ? AND user_id = ? AND content LIKE ? ESCAPE '\' AND `+active+`
		ORDER BY updated_at DESC, id DESC LIMIT ?`, chatID, userID, "%"+escaped+"%", now, limit)
	if err != nil {
		return nil, err
	}
	return scanRows(rows, nil, nil)
}

func (s *Store) loadEmbeddedScope(ctx context.Context, chatID, userID int64, now int64, excludePinned bool, queryVec []float32, model string, minSim float64) (map[int64]embeddedMemory, []int64, error) {
	extra := ""
	if excludePinned {
		extra = " AND kind != 'pinned'"
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+columns+`, embedding, embedding_model
		FROM memories WHERE chat_id = ? AND user_id = ?`+extra+` AND `+active, chatID, userID, now)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	byID := make(map[int64]embeddedMemory)
	var vecHits []embeddedMemory
	for rows.Next() {
		var item Memory
		var kind string
		var expiresAt sql.NullInt64
		var createdAt, updatedAt, lastUsedAt int64
		var rawVec []byte
		var vecModel string
		if err := rows.Scan(&item.ID, &item.ChatID, &item.UserID, &item.AddedBy, &item.UserName, &item.Content,
			&kind, &expiresAt, &createdAt, &updatedAt, &lastUsedAt, &item.UseCount, &rawVec, &vecModel); err != nil {
			return nil, nil, err
		}
		item.Kind = Kind(kind)
		if expiresAt.Valid {
			item.ExpiresAt = timeFromUnix(expiresAt.Int64)
		}
		item.CreatedAt = timeFromUnix(createdAt)
		item.UpdatedAt = timeFromUnix(updatedAt)
		if lastUsedAt > 0 {
			item.LastUsedAt = timeFromUnix(lastUsedAt)
		}
		entry := embeddedMemory{memory: item}
		if vecModel == model && len(rawVec) > 0 {
			vec := decodeEmbedding(rawVec)
			if len(vec) == len(queryVec) {
				sim := cosineSimilarity(queryVec, vec)
				if sim >= minSim {
					entry.sim = sim
					vecHits = append(vecHits, entry)
				}
			}
		}
		byID[item.ID] = entry
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	sort.Slice(vecHits, func(i, j int) bool {
		if vecHits[i].sim != vecHits[j].sim {
			return vecHits[i].sim > vecHits[j].sim
		}
		if !vecHits[i].memory.UpdatedAt.Equal(vecHits[j].memory.UpdatedAt) {
			return vecHits[i].memory.UpdatedAt.After(vecHits[j].memory.UpdatedAt)
		}
		return vecHits[i].memory.ID > vecHits[j].memory.ID
	})
	rankedIDs := make([]int64, len(vecHits))
	for i, hit := range vecHits {
		rankedIDs[i] = hit.memory.ID
		e := byID[hit.memory.ID]
		e.sim = hit.sim
		byID[hit.memory.ID] = e
	}
	return byID, rankedIDs, nil
}

// RecallSemantic returns every active pinned memory followed by up to limit
// non-pinned memories, combining FTS5 and cosine vector similarity when
// queryVec and model are supplied.
func (s *Store) RecallSemantic(ctx context.Context, chatID, userID int64, query string, queryVec []float32, model string, limit int) ([]Memory, error) {
	now := s.now().UTC().Unix()
	seen := make(map[int64]bool)
	rows, err := s.db.QueryContext(ctx, `SELECT `+columns+` FROM memories
		WHERE chat_id = ? AND user_id = ? AND kind = 'pinned' AND `+active+`
		ORDER BY updated_at DESC, id DESC LIMIT ?`, chatID, userID, now, MaxPinnedPerScope)
	if err != nil {
		return nil, err
	}
	result, err := scanRows(rows, nil, seen)
	if err != nil {
		return nil, err
	}
	pinned := len(result)
	model = strings.TrimSpace(model)
	if limit > 0 {
		if len(queryVec) == 0 || model == "" {
			fts, err := s.ftsMatches(ctx, chatID, userID, query, now, true, limit)
			if err != nil {
				return nil, err
			}
			for _, item := range fts {
				if !seen[item.ID] {
					seen[item.ID] = true
					result = append(result, item)
				}
			}
		} else {
			fts, err := s.ftsMatches(ctx, chatID, userID, query, now, true, max(limit*4, 20))
			if err != nil {
				return nil, err
			}
			ftsRank := make(map[int64]int, len(fts))
			for i, item := range fts {
				ftsRank[item.ID] = i
			}
			byID, vecRanked, err := s.loadEmbeddedScope(ctx, chatID, userID, now, true, queryVec, model, recallMinSimilarity)
			if err != nil {
				return nil, err
			}
			vecRank := make(map[int64]int, len(vecRanked))
			for i, id := range vecRanked {
				vecRank[id] = i
			}
			candidates := make(map[int64]embeddedMemory)
			for _, item := range fts {
				entry := byID[item.ID]
				if entry.memory.ID == 0 {
					entry.memory = item
				}
				candidates[item.ID] = entry
			}
			for _, id := range vecRanked {
				candidates[id] = byID[id]
			}
			ranked := make([]embeddedMemory, 0, len(candidates))
			for id, entry := range candidates {
				var score float64
				if r, ok := ftsRank[id]; ok {
					score += 1.0 / (10.0 + float64(r))
				}
				if vr, ok := vecRank[id]; ok {
					score += entry.sim / (10.0 + float64(vr))
				}
				entry.score = score
				ranked = append(ranked, entry)
			}
			sort.Slice(ranked, func(i, j int) bool {
				if ranked[i].score != ranked[j].score {
					return ranked[i].score > ranked[j].score
				}
				if !ranked[i].memory.UpdatedAt.Equal(ranked[j].memory.UpdatedAt) {
					return ranked[i].memory.UpdatedAt.After(ranked[j].memory.UpdatedAt)
				}
				return ranked[i].memory.ID > ranked[j].memory.ID
			})
			for _, entry := range ranked {
				if len(result)-pinned >= limit {
					break
				}
				if !seen[entry.memory.ID] {
					seen[entry.memory.ID] = true
					result = append(result, entry.memory)
				}
			}
		}
		if len(result)-pinned < limit {
			rows, err := s.db.QueryContext(ctx, `SELECT `+columns+` FROM memories
				WHERE chat_id = ? AND user_id = ? AND kind != 'pinned' AND `+active+`
				ORDER BY max(updated_at, last_used_at) DESC, id DESC LIMIT ?`, chatID, userID, now, limit)
			if err != nil {
				return nil, err
			}
			if result, err = scanRows(rows, result, seen); err != nil {
				return nil, err
			}
		}
		if len(result) > pinned+limit {
			result = result[:pinned+limit]
		}
	}
	if err := s.touch(ctx, result[pinned:]); err != nil {
		return nil, err
	}
	return result, nil
}

// SearchSemantic finds active memories in one scope using FTS5, substring
// fallback, and optional vector similarity.
func (s *Store) SearchSemantic(ctx context.Context, chatID, userID int64, query string, queryVec []float32, model string, limit int) ([]Memory, error) {
	if limit < 1 {
		return nil, nil
	}
	now := s.now().UTC().Unix()
	model = strings.TrimSpace(model)
	if len(queryVec) == 0 || model == "" {
		seen := make(map[int64]bool)
		var result []Memory
		fts, err := s.ftsMatches(ctx, chatID, userID, query, now, false, limit)
		if err != nil {
			return nil, err
		}
		for _, item := range fts {
			if !seen[item.ID] {
				seen[item.ID] = true
				result = append(result, item)
			}
		}
		if len(result) < limit {
			likes, err := s.likeMatches(ctx, chatID, userID, query, now, limit)
			if err != nil {
				return nil, err
			}
			for _, item := range likes {
				if !seen[item.ID] {
					seen[item.ID] = true
					result = append(result, item)
				}
			}
		}
		if len(result) > limit {
			result = result[:limit]
		}
		return result, nil
	}

	searchPool := max(limit*4, 20)
	fts, err := s.ftsMatches(ctx, chatID, userID, query, now, false, searchPool)
	if err != nil {
		return nil, err
	}
	likes, err := s.likeMatches(ctx, chatID, userID, query, now, searchPool)
	if err != nil {
		return nil, err
	}
	byID, vecRanked, err := s.loadEmbeddedScope(ctx, chatID, userID, now, false, queryVec, model, searchMinSimilarity)
	if err != nil {
		return nil, err
	}
	ftsRank := make(map[int64]int, len(fts))
	for i, item := range fts {
		ftsRank[item.ID] = i
	}
	likeRank := make(map[int64]int, len(likes))
	for i, item := range likes {
		likeRank[item.ID] = i
	}
	vecRank := make(map[int64]int, len(vecRanked))
	for i, id := range vecRanked {
		vecRank[id] = i
	}

	candidates := make(map[int64]embeddedMemory)
	for _, list := range [][]Memory{fts, likes} {
		for _, item := range list {
			entry := byID[item.ID]
			if entry.memory.ID == 0 {
				entry.memory = item
			}
			candidates[item.ID] = entry
		}
	}
	for _, id := range vecRanked {
		candidates[id] = byID[id]
	}
	ranked := make([]embeddedMemory, 0, len(candidates))
	for id, entry := range candidates {
		var score float64
		if r, ok := ftsRank[id]; ok {
			score += 1.0 / (10.0 + float64(r))
		}
		if lr, ok := likeRank[id]; ok {
			score += 0.5 / (10.0 + float64(lr))
		}
		if vr, ok := vecRank[id]; ok {
			score += entry.sim / (10.0 + float64(vr))
		}
		entry.score = score
		ranked = append(ranked, entry)
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		if !ranked[i].memory.UpdatedAt.Equal(ranked[j].memory.UpdatedAt) {
			return ranked[i].memory.UpdatedAt.After(ranked[j].memory.UpdatedAt)
		}
		return ranked[i].memory.ID > ranked[j].memory.ID
	})
	if len(ranked) > limit {
		ranked = ranked[:limit]
	}
	result := make([]Memory, len(ranked))
	for i, entry := range ranked {
		result[i] = entry.memory
	}
	return result, nil
}
