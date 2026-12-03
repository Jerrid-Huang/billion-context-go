-- Session lane (x-bili-plugin value / session.metadata.pluginAgent): the
-- durable/one-shot carrier classifier is per-lane (src/durable-message-guards.ts
-- durableMessageToolPaths), and a proxy-lane request that lost its plugin
-- header must still resolve the lane the session was created under.
ALTER TABLE summary_scopes ADD COLUMN IF NOT EXISTS lane text NOT NULL DEFAULT '';
