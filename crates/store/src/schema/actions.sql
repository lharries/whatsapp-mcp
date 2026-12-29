-- What the bridge did through its API, one row per successful send,
-- reaction, edit or delete (#141), for get_activity_report. chat_jid is the
-- chat the message is stored in; time is in the stored form of messages.

CREATE TABLE IF NOT EXISTS bridge_actions (
	time       TIMESTAMP NOT NULL,
	action     TEXT NOT NULL,
	chat_jid   TEXT NOT NULL,
	message_id TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_bridge_actions_moment
	ON bridge_actions(julianday(time));
