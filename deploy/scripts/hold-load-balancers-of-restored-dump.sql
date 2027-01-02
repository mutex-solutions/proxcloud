-- For a portal database that was just restored from an older copy, while every API replica is stopped. See "Load
-- balancers after a restore" in docs/portal-database-backup.md.
-- The portal removes the VMs of a balancer that its record does not name, and builds the ones that are missing. A record
-- of before a replacement names the wrong VMs. This takes the locks under which the portal changes a balancer, in its own
-- lock table, so that no sync and no cluster's controller changes one before an operator has compared it.
-- It prints the VMs and the private addresses that the records name. Safe to run again: it also holds again what was released.
BEGIN;
-- The portal makes a table when it first needs it, and could not use one that belongs to the superuser who runs this.
DO $$ BEGIN
  EXECUTE format('SET LOCAL ROLE %I', (SELECT pg_get_userbyid(relowner) FROM pg_class WHERE oid = '"cloudResource"'::regclass));
END $$;
CREATE TABLE IF NOT EXISTS "shedLock" (id text PRIMARY KEY, doc jsonb NOT NULL);
CREATE TABLE IF NOT EXISTS "lbGatewayCredential" (id text PRIMARY KEY, doc jsonb NOT NULL);
WITH cluster AS ( -- a cluster's balancer has the same id each time it is made
  SELECT id, 'lb-' || left(encode(sha256(convert_to('k8s:' || id, 'UTF8')), 'hex'), 12) AS balancer, doc->>'projectId' AS project
    FROM "lbGatewayCredential" WHERE doc->>'revokedAt' IS NULL
), lock AS (
  SELECT prefix || (r.doc->>'externalId') AS name, r.doc->>'externalId' AS balancer, r.doc->>'projectId' AS project, c.id AS cluster
    FROM "cloudResource" r CROSS JOIN unnest(ARRAY['lb-', 'lb-build-']) prefix LEFT JOIN cluster c ON c.balancer = r.doc->>'externalId'
   WHERE r.doc->>'type' = 'LOAD_BALANCER' AND r.doc->>'externalId' = 'lb-' || (r.doc#>>'{data,loadbalancer,id}')
  UNION
  SELECT 'lbc-' || id, balancer, project, id FROM cluster
)
INSERT INTO "shedLock" (id, doc)
SELECT name, jsonb_build_object('lockUntil', now() + interval '10 years', 'lockedAt', now(), 'lockedBy', 'restored-dump',
       'balancer', balancer, 'project', project, 'cluster', cluster) FROM lock
ON CONFLICT (id) DO UPDATE SET doc = EXCLUDED.doc;
COMMIT;
SELECT DISTINCT h.doc->>'balancer' AS balancer, h.doc->>'project' AS project, h.doc->>'cluster' AS cluster,
       CASE WHEN r.id IS NULL THEN 'no record' WHEN r.doc#>>'{data,loadbalancer,jobId}' <> '' THEN 'being built'
            WHEN r.doc#>>'{data,loadbalancer,ha}' = 'true' THEN 'pair' ELSE 'one VM' END AS kind,
       coalesce((SELECT string_agg(concat_ws(' ', a->>'serverId', a->>'privateIp'), ', ' ORDER BY a->>'serverId') FROM jsonb_array_elements(r.doc#>'{data,loadbalancer,appliances}') a),
                concat_ws(' ', r.doc#>>'{data,loadbalancer,serverId}', r.doc#>>'{data,loadbalancer,privateIp}')) AS vms
  FROM "shedLock" h LEFT JOIN "cloudResource" r ON r.doc->>'type' = 'LOAD_BALANCER' AND r.doc->>'externalId' = h.doc->>'balancer'
 WHERE h.doc->>'lockedBy' = 'restored-dump' ORDER BY 2, 1;
