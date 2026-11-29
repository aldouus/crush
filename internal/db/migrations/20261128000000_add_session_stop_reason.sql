-- +goose Up
-- +goose StatementBegin

-- Why the session's most recent turn ended: '' (no turn yet), 'running'
-- (a turn is in progress; left behind if the server died mid-turn),
-- 'completed', 'user_canceled', 'error', or 'interrupted' (a 'running'
-- marker found at startup).
ALTER TABLE sessions ADD COLUMN stop_reason TEXT NOT NULL DEFAULT '';

-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin

-- Leave the column in place on down; see add_session_model_ref.

-- +goose StatementEnd
