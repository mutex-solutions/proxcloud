-- For a portal database that was just restored from a dump, while every API replica is stopped. See "Going back from
-- 0.20.0" in deploy/charts/proxcloud/README.md.
-- A server create or import that was open in the dump may have ended since, and the API would run it a second time as soon
-- as it starts. Without its record the job of a create ends and does nothing; so does the job of a cancelled import.
-- An import whose server exists already (serverId) has its address, and goes on.
BEGIN;
DELETE FROM "pveServerBuild";
UPDATE "pveMigration" SET doc = doc || '{"state": "cancelled", "reason": "Stopped after a restore of the portal database"}'
 WHERE coalesce(doc->>'serverId', '') = '' AND doc->>'state' IN ('uploading', 'checking', 'copying', 'repairing', 'going-live');
COMMIT;
