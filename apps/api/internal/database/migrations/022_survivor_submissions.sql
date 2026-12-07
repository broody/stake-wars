-- Submitted runs wait here until the background verifier replays them. A run
-- that verifies moves to survivor_runs and its row here is deleted. Two kinds
-- of run stay here with their replay for a while:
-- - 'invalid': the simulation rejected the replay.
-- - 'unverified': the verifier timed out or crashed on every attempt. Such a
--   run can be requeued once the cause is fixed.
--
-- round_id is set only when the run arrived before its round's deadline. That
-- arrival time, not the verification time, decides whether it counts for the
-- daily prize.
CREATE TABLE survivor_submissions (
    ticket_hash BLOB PRIMARY KEY,
    network TEXT NOT NULL,
    player TEXT NOT NULL,
    wallet_id TEXT NOT NULL DEFAULT '',
    round_id INTEGER REFERENCES survivor_rounds(id),
    seed INTEGER NOT NULL,
    started_ms INTEGER NOT NULL,
    received_ms INTEGER NOT NULL,
    ticks INTEGER NOT NULL CHECK (ticks > 0),
    replay BLOB NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('queued', 'invalid', 'unverified')),
    attempts INTEGER NOT NULL DEFAULT 0,
    next_attempt_ms INTEGER NOT NULL,
    failed_ms INTEGER,
    error TEXT
);

CREATE INDEX survivor_submission_queue ON survivor_submissions(status, next_attempt_ms, received_ms);
CREATE INDEX survivor_submission_player ON survivor_submissions(network, player, status);
CREATE INDEX survivor_submission_round ON survivor_submissions(round_id) WHERE status = 'queued';
