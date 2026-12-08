-- Offline archival changes terminal facts only. The caller holds the actual
-- daemon data-directory lock and verifies the reviewed raw-row digest in the
-- same transaction. Revision/runtime CAS still refuses an unexpected writer.
-- name: CompareAndSwapMaintenanceSessionState :execrows
UPDATE sessions
SET is_terminated = sqlc.arg(is_terminated),
    activity_state = sqlc.arg(activity_state),
    activity_last_at = sqlc.arg(activity_last_at),
    updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id)
  AND project_id = sqlc.arg(project_id)
  AND revision = sqlc.arg(expected_revision)
  AND is_terminated = sqlc.arg(expected_is_terminated)
  AND runtime_launch_id = sqlc.arg(expected_runtime_launch_id);

-- Include reviewer-owned conversations as well as a worker's own queue.
-- name: ListMaintenancePendingTurns :many
SELECT conversation_turns.*
FROM conversation_turns
WHERE state IN ('queued', 'running')
  AND (
      handled_by_session_id = sqlc.arg(session_id)
      OR handled_by_review_id IN (SELECT id FROM review WHERE session_id = sqlc.arg(session_id))
      OR conversation_id IN (
          SELECT id FROM conversations
          WHERE session_id = sqlc.arg(session_id)
             OR current_session_id = sqlc.arg(session_id)
             OR review_id IN (SELECT id FROM review WHERE session_id = sqlc.arg(session_id))
             OR current_review_id IN (SELECT id FROM review WHERE session_id = sqlc.arg(session_id))
      )
  )
ORDER BY requested_at, id;

-- Read all retained input rows, including cancelled rows. The maintenance
-- operation rejects ambiguity and never manufactures an assistant response.
-- name: ListMaintenanceTurnMessages :many
SELECT * FROM conversation_messages
WHERE conversation_id = sqlc.arg(conversation_id)
  AND turn_id = sqlc.arg(turn_id)
ORDER BY sequence, id;

-- name: GetMaintenanceSession :one
SELECT * FROM sessions WHERE id = ?;

-- name: ListMaintenanceSessionIDs :many
SELECT id FROM sessions WHERE is_terminated = 0 ORDER BY id;


-- The native retention trigger sets terminated_at using CURRENT_TIMESTAMP.
-- Preserve that trigger and its audit semantics, then set the durable intent's
-- exact timestamp (or the rollback's original timestamp) in the same transaction.
-- name: FinalizeMaintenanceTerminatedAt :execrows
UPDATE sessions
SET terminated_at = sqlc.narg(terminated_at)
WHERE id = sqlc.arg(id)
  AND project_id = sqlc.arg(project_id)
  AND revision = sqlc.arg(expected_revision)
  AND is_terminated = sqlc.arg(expected_is_terminated)
  AND runtime_launch_id = sqlc.arg(expected_runtime_launch_id);
