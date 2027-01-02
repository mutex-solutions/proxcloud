-- Puts a VM in the record of a load balancer pair that is on hold after a restore, in place of one that is gone. See "Load
-- balancers after a restore" in docs/portal-database-backup.md. Run it while every API replica is stopped.
-- psql variables: lb (lb-<id>), old (number of the VM that is gone, empty when the record names fewer than two, the same as
-- new when only its address is wrong), new, node and ip (private address) of the VM that runs. It has to print one row. None: the balancer is not on hold, is no pair, or
-- would name more than two VMs.
WITH pair AS (
  SELECT r.id, coalesce((SELECT jsonb_agg(a ORDER BY n) FROM jsonb_array_elements(r.doc#>'{data,loadbalancer,appliances}') WITH ORDINALITY x(a, n)
                          WHERE a->>'serverId' NOT IN (:'old', :'new')), '[]') AS kept
    FROM "cloudResource" r JOIN "shedLock" h ON h.id = 'lb-' || :'lb' AND h.doc->>'lockedBy' = 'restored-dump'
   WHERE r.doc->>'type' = 'LOAD_BALANCER' AND r.doc->>'externalId' = :'lb' AND r.doc#>>'{data,loadbalancer,ha}' = 'true'
)
UPDATE "cloudResource" r SET doc = jsonb_set(r.doc, '{data,loadbalancer}', r.doc#>'{data,loadbalancer}' || jsonb_build_object(
         'serverId', :'new'::text, 'privateIp', :'ip'::text, 'appliances', kept || jsonb_build_array(jsonb_build_object(
           'serverId', :'new'::text, 'node', :'node'::text, 'privateIp', :'ip'::text, 'state', 'building'))))
  FROM pair WHERE r.id = pair.id AND jsonb_array_length(kept) < 2
RETURNING r.doc->>'externalId' AS balancer, r.doc#>'{data,loadbalancer,appliances}' AS vms;
