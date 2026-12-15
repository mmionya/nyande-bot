package memory

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type SleepSettings struct {
	ChatID        int64
	Enabled       bool
	LastMessageID int
	LastRunAt     time.Time
}

func (s *Store) GetSleepSettings(ctx context.Context, chatID int64) (SleepSettings, error) {
	var enabled int
	var lastMsgID int
	var lastRunUnix int64
	err := s.db.QueryRowContext(ctx, `SELECT enabled, last_message_id, last_run_at
		FROM sleep_settings WHERE chat_id = ?`, chatID).Scan(&enabled, &lastMsgID, &lastRunUnix)
	if errors.Is(err, sql.ErrNoRows) {
		return SleepSettings{ChatID: chatID}, nil
	}
	if err != nil {
		return SleepSettings{}, err
	}
	settings := SleepSettings{
		ChatID:        chatID,
		Enabled:       enabled != 0,
		LastMessageID: lastMsgID,
	}
	if lastRunUnix > 0 {
		settings.LastRunAt = timeFromUnix(lastRunUnix)
	}
	return settings, nil
}

func (s *Store) SetSleepEnabled(ctx context.Context, chatID int64, enabled bool, startMessageID int) error {
	flag := 0
	if enabled {
		flag = 1
	}
	if enabled {
		_, err := s.db.ExecContext(ctx, `INSERT INTO sleep_settings(chat_id, enabled, last_message_id, last_run_at)
			VALUES (?, 1, ?, 0)
			ON CONFLICT(chat_id) DO UPDATE SET
				enabled = 1,
				last_message_id = max(sleep_settings.last_message_id, excluded.last_message_id)`,
			chatID, startMessageID)
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO sleep_settings(chat_id, enabled, last_message_id, last_run_at)
		VALUES (?, ?, ?, 0)
		ON CONFLICT(chat_id) DO UPDATE SET enabled = excluded.enabled`,
		chatID, flag, startMessageID)
	return err
}

func (s *Store) MarkSleepRan(ctx context.Context, chatID int64, lastMessageID int, ranAt time.Time) error {
	if ranAt.IsZero() {
		ranAt = s.now()
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO sleep_settings(chat_id, enabled, last_message_id, last_run_at)
		VALUES (?, 0, ?, ?)
		ON CONFLICT(chat_id) DO UPDATE SET
			last_message_id = max(sleep_settings.last_message_id, excluded.last_message_id),
			last_run_at = excluded.last_run_at`,
		chatID, lastMessageID, ranAt.UTC().Unix())
	return err
}

func (s *Store) ListSleepEnabledChats(ctx context.Context) ([]SleepSettings, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT chat_id, enabled, last_message_id, last_run_at
		FROM sleep_settings WHERE enabled != 0 ORDER BY chat_id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []SleepSettings
	for rows.Next() {
		var item SleepSettings
		var enabled int
		var lastRunUnix int64
		if err := rows.Scan(&item.ChatID, &enabled, &item.LastMessageID, &lastRunUnix); err != nil {
			return nil, err
		}
		item.Enabled = enabled != 0
		if lastRunUnix > 0 {
			item.LastRunAt = timeFromUnix(lastRunUnix)
		}
		result = append(result, item)
	}
	return result, rows.Err()
}
