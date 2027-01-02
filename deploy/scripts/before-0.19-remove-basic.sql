-- Not a way back to 0.19.1 by itself: that version does not start on a database that 0.20 has used. First restore the dump
-- from before the upgrade ("Going back from 0.20.0" in deploy/charts/proxcloud/README.md). If access grants were ever
-- enabled, then run this on the restored database, while all API replicas are stopped.
BEGIN;

DO $cleanup$
DECLARE
    membership_ids text[] := ARRAY[]::text[];
    membership_count bigint := 0;
    grant_count bigint := 0;
    group_member_count bigint := 0;
    invitation_count bigint := 0;
BEGIN
    IF to_regclass('organization_members') IS NOT NULL THEN
        WITH removed AS (
            DELETE FROM "organization_members" WHERE doc->'roles' = '["Basic"]'::jsonb
            RETURNING id
        )
        SELECT coalesce(array_agg(id), ARRAY[]::text[]), count(*)
          INTO membership_ids, membership_count FROM removed;
    END IF;

    IF to_regclass('access_grants') IS NOT NULL THEN
        DELETE FROM "access_grants" WHERE doc->>'membershipId' = ANY(membership_ids);
        GET DIAGNOSTICS grant_count = ROW_COUNT;
    END IF;
    IF to_regclass('access_group_members') IS NOT NULL THEN
        DELETE FROM "access_group_members" WHERE doc->>'membershipId' = ANY(membership_ids);
        GET DIAGNOSTICS group_member_count = ROW_COUNT;
    END IF;
    IF to_regclass('"organizationInvite"') IS NOT NULL THEN
        DELETE FROM "organizationInvite" WHERE doc->'role' = '"Basic"'::jsonb;
        GET DIAGNOSTICS invitation_count = ROW_COUNT;
    END IF;

    RAISE NOTICE 'Removed % Basic memberships, % grants, % group memberships, % invitations',
        membership_count, grant_count, group_member_count, invitation_count;
END;
$cleanup$;

COMMIT;
