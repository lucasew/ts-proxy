-- name: GetState :one
SELECT value FROM ts_proxy_state WHERE server = $1 AND key = $2;

-- name: UpsertState :exec
INSERT INTO ts_proxy_state (server, key, value)
VALUES ($1, $2, $3)
ON CONFLICT (server, key) DO UPDATE
SET value = EXCLUDED.value, updated_at = now();

-- name: DeleteState :exec
DELETE FROM ts_proxy_state WHERE server = $1 AND key = $2;
