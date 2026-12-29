-- Also read just before DROP and after CREATE. Leave validity separate: a failed
-- concurrent operation can leave an invalid index that the job must remove. An operator class
-- of the customer's own is not eligible: its functions run only in a build, so nothing can try them before the drop.
SELECT c.oid::bigint AS oid, d.oid::bigint AS dboid, t.oid::bigint AS tableoid, n.nspname AS schema, c.relname AS relation,
       current_user AS owner,
       format('%I.%I', n.nspname, c.relname) AS name, format('%I.%I', n.nspname, t.relname) AS "table",
       pg_relation_size(c.oid) AS size, pg_get_indexdef(c.oid) AS definition,
       c.reloptions AS options, obj_description(c.oid, 'pg_class') AS comment,
       ARRAY(SELECT coalesce(a.attstattarget, -1) FROM pg_attribute a
             WHERE a.attrelid = c.oid AND a.attnum > 0 ORDER BY a.attnum) AS statistics,
       i.indisvalid AND i.indisready AND i.indislive AS valid,
       c.relkind = 'i' AND NOT c.relispartition AND t.relkind <> 'p' AND NOT t.relispartition
       AND c.reltablespace = 0 AND c.relpersistence <> 't' AND pg_get_userbyid(c.relowner) = current_user
       AND NOT (i.indisunique OR i.indisprimary OR i.indisexclusion OR i.indisreplident OR i.indisclustered)
       AND NOT EXISTS (SELECT FROM pg_constraint WHERE conindid = c.oid)
       AND NOT EXISTS (SELECT FROM pg_depend WHERE refclassid = 'pg_class'::regclass AND refobjid = c.oid)
       AND NOT EXISTS (SELECT FROM pg_depend WHERE classid = 'pg_class'::regclass AND objid = c.oid AND deptype = 'e')
       AND NOT EXISTS (SELECT FROM unnest(i.indclass::oid[]) o WHERE o >= 16384
         AND NOT EXISTS (SELECT FROM pg_depend WHERE classid = 'pg_opclass'::regclass AND objid = o AND deptype = 'e')) AS eligible,
       EXISTS (SELECT FROM pg_stat_progress_create_index WHERE datid = d.oid AND index_relid = c.oid) AS building
FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid JOIN pg_class t ON t.oid = i.indrelid
JOIN pg_namespace n ON n.oid = c.relnamespace JOIN pg_database d ON d.datname = current_database()
