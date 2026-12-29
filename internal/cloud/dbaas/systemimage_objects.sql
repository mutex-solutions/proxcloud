-- What one logical database stores that is not proven to come out the same on another Debian release, and the time of the
-- look. PostgreSQL 15 to 18. ALLOW LISTS: whatever is not on one is named, so a thing forgotten here costs a refusal and not
-- a wrong answer. An object counts as PostgreSQL's by its number (below 16384), as an extension's by its membership, never by
-- its name. Looked at: indexes, partition keys (a bound is a constant of the key's type and order), CHECK, EXCLUDE, generated
-- columns (virtual ones too: a CHECK can read them), row filters of publications, and the ranges and domains that columns hold.
WITH RECURSIVE proven AS ( -- objects of the extensions that store by byte or number, and round nothing
  SELECT d.classid AS cls, d.objid AS obj FROM pg_depend d JOIN pg_extension e ON e.oid = d.refobjid
  WHERE d.refclassid = 'pg_extension'::regclass AND d.deptype = 'e'
    AND e.extname IN ('btree_gin', 'btree_gist', 'citext', 'hstore', 'pg_trgm', 'unaccent', 'vector')
), held AS ( -- types of columns, and the types inside them
  SELECT refobjid AS id FROM pg_depend WHERE classid = 'pg_class'::regclass AND objsubid > 0 AND refclassid = 'pg_type'::regclass
  UNION SELECT v.id FROM held JOIN pg_type t ON t.oid = held.id LEFT JOIN pg_range ON t.oid IN (rngtypid, rngmultitypid),
    LATERAL (VALUES (typelem), (typbasetype), (rngtypid), (rngsubtype)) v (id)
), tree AS ( -- stored expressions, without the calls of timezone('UTC', …)
  SELECT cls, obj, regexp_replace(body, ':funcid (1159|2069) [^{}]*:args \(\{CONST [^{}]*:constvalue 7 \[ 28 0 0 0 (85|117) (84|116) (67|99) \]', '', 'g') AS body
  FROM (
    SELECT 'pg_class'::regclass::oid AS cls, indexrelid AS obj, concat(indexprs, ' ', indpred) AS body FROM pg_index
    UNION ALL SELECT 'pg_class'::regclass, partrelid, partexprs::text FROM pg_partitioned_table
    UNION ALL SELECT 'pg_constraint'::regclass, oid, conbin::text FROM pg_constraint WHERE contypid = 0 OR contypid IN (SELECT id FROM held)
    UNION ALL SELECT 'pg_publication_rel'::regclass, oid, prqual::text FROM pg_publication_rel
    UNION ALL SELECT 'pg_attrdef'::regclass, d.oid, d.adbin::text FROM pg_attrdef d
      JOIN pg_attribute a ON a.attrelid = d.adrelid AND a.attnum = d.adnum AND a.attgenerated <> '') stored
), keyed AS ( -- indexes and partitioned tables
  SELECT indexrelid AS obj, indclass::oid[] AS classes, indcollation::oid[] AS orders, NULL::int2[] AS cols FROM pg_index
  UNION ALL SELECT partrelid, partclass::oid[], partcollation::oid[], partattrs::int2[] FROM pg_partitioned_table
), uses AS ( -- obj uses id, an object of the catalog ref
  SELECT cls, obj, ref::oid AS ref, id FROM (
    SELECT 'pg_class'::regclass::oid AS cls, obj, v.* FROM keyed, LATERAL (
      SELECT 'pg_opclass'::regclass AS ref, unnest(classes) AS id UNION ALL SELECT 'pg_collation'::regclass, unnest(orders)
      UNION ALL SELECT 'pg_type'::regclass, atttypid FROM pg_attribute WHERE attrelid = obj AND (cols IS NULL OR attnum = ANY (cols))) v
    UNION ALL SELECT 'pg_constraint'::regclass, c.oid, 'pg_operator'::regclass, o FROM pg_constraint c, unnest(conexclop) o WHERE o >= 16384
    UNION ALL SELECT 'pg_type'::regclass, rngtypid, 'pg_type'::regclass, rngtypid FROM pg_range WHERE rngtypid IN (SELECT id FROM held)
    UNION ALL SELECT cls, obj, CASE WHEN f LIKE 'funcid %' THEN 'pg_proc'::regclass WHEN f LIKE 'opno %' THEN 'pg_operator'::regclass
        WHEN f ~ '^\w*coll(id|Oid|ation) ' THEN 'pg_collation'::regclass ELSE 'pg_type'::regclass END, rtrim(split_part(f, ' ', 2), '})')::oid
      FROM tree, string_to_table(body, ' :') f WHERE f ~ '^(funcid|opno|\w*coll(id|Oid|ation)|\w*type(id|Id)?) \d') direct
  UNION
  SELECT u.cls, u.obj, n.ref, n.id FROM uses u JOIN pg_type t ON u.ref = 'pg_type'::regclass AND t.oid = u.id, LATERAL (
    -- what a type compares by; a range's subtype_diff only shapes an index
    SELECT 'pg_type'::regclass::oid AS ref, unnest(ARRAY[t.typelem, t.typbasetype]) AS id
    UNION ALL SELECT 'pg_collation'::regclass, t.typcollation
    UNION ALL SELECT 'pg_opclass'::regclass, oid FROM pg_opclass WHERE opcintype = t.oid AND opcdefault AND opcmethod IN (403, 405) -- btree, hash
    UNION ALL SELECT v.ref, v.id FROM pg_attribute a, LATERAL (VALUES ('pg_type'::regclass, a.atttypid), ('pg_collation'::regclass, a.attcollation)) v (ref, id)
      WHERE a.attrelid = t.typrelid AND a.attnum > 0 AND NOT a.attisdropped
    UNION ALL SELECT v.ref, v.id FROM pg_range r, LATERAL (VALUES ('pg_type'::regclass, r.rngsubtype), ('pg_collation'::regclass, r.rngcollation),
        ('pg_opclass'::regclass, r.rngsubopc), ('pg_proc'::regclass, CASE WHEN r.rngcanonical >= 16384 THEN r.rngcanonical::oid END)) v (ref, id)
      WHERE t.oid IN (r.rngtypid, r.rngmultitypid)) n
), used AS ( -- own: neither PostgreSQL's nor a proven extension's
  SELECT DISTINCT ref, id, id >= 16384 AND (ref, id) NOT IN (SELECT cls, obj FROM proven) AS own FROM uses
), unproven AS ( -- live: worked out anew each time, see named
  SELECT ref, id, false AS live FROM used LEFT JOIN pg_type t ON ref = 'pg_type'::regclass AND t.oid = id
    WHERE own AND ref <> 'pg_collation'::regclass
      AND (typtype IN ('c', 'd', 'e', 'm', 'r') OR typinput = 'pg_catalog.array_in'::regproc) IS NOT TRUE -- those are judged by what is inside
  UNION ALL SELECT ref, id, false FROM used JOIN pg_collation c ON ref = 'pg_collation'::regclass AND c.oid = id
    WHERE collprovider NOT IN ('b', 'd') -- PostgreSQL's own, and the database's (systemimage_databases.sql)
      AND NOT (collprovider = 'c' AND collcollate IN ('C', 'POSIX') AND collctype IN ('C', 'POSIX'))
  UNION ALL SELECT ref, id, provolatile <> 'i' FROM used JOIN pg_operator o ON NOT own AND ref = 'pg_operator'::regclass AND o.oid = id JOIN pg_proc p ON p.oid = oprcode
    WHERE provolatile <> 'i' OR EXISTS (SELECT FROM pg_type WHERE pg_type.oid IN (oprleft, oprright) AND typcategory = 'G') -- geometry rounds
      OR NOT (oprresult = 'bool'::regtype OR oprname IN ('+', '-', '%', '||', '->', '->>', '#>', '#>>', '#-', '&', '|', '#', '~', '<<', '>>')
        OR oprname IN ('*', '/') AND (SELECT bool_and(typcategory = 'N') FROM pg_type WHERE pg_type.oid IN (oprleft, oprright)))
  UNION ALL SELECT ref, id, provolatile <> 'i' FROM used JOIN pg_proc p ON NOT own AND ref = 'pg_proc'::regclass AND p.oid = id
    WHERE provolatile <> 'i' OR prosrc ~ '(_zone|^timestamptz_age)$' -- time zones
      OR NOT (proname IN (
          -- text and bytes: by the collation, which is judged, or by byte
          'btrim', 'char_length', 'character_length', 'encode', 'initcap', 'left', 'length', 'like_escape', 'lower', 'lpad', 'ltrim', 'md5',
          'octet_length', 'position', 'regexp_like', 'regexp_match', 'regexp_replace', 'replace', 'reverse', 'right', 'rpad', 'rtrim', 'sha256',
          'similar_escape', 'similar_to_escape', 'split_part', 'starts_with', 'string_to_array', 'strpos', 'substr', 'substring', 'translate', 'upper',
          -- numbers: exact, or rounded the one way IEEE 754 allows
          'abs', 'ceil', 'ceiling', 'div', 'floor', 'mod', 'num_nonnulls', 'num_nulls', 'point', 'round', 'sign', 'trunc',
          -- time, without the rules of a zone
          'age', 'date_bin', 'date_part', 'date_trunc', 'extract', 'make_date', 'timezone', 'to_timestamp',
          -- json, arrays, ranges, addresses, vectors (no distance: it rounds)
          'jsonb_array_length', 'jsonb_extract_path', 'jsonb_extract_path_text', 'jsonb_path_exists', 'jsonb_path_query_array',
          'jsonb_path_query_first', 'jsonb_typeof', 'array_length', 'array_position', 'array_remove', 'cardinality', 'daterange', 'int4range',
          'int8range', 'numrange', 'tsrange', 'tstzrange', 'isempty', 'host', 'binary_quantize', 'subvector', 'vector_dims',
          -- text search, whose configurations are judged below
          'jsonb_to_tsvector', 'setweight', 'to_tsvector')
        OR EXISTS (SELECT FROM pg_cast c JOIN pg_type s ON s.oid = castsource WHERE castfunc = p.oid AND typcategory <> 'G'
          AND (c.oid < 16384 OR ('pg_cast'::regclass, c.oid) IN (SELECT cls, obj FROM proven))))
), named AS (
  -- PostgreSQL takes what is not IMMUTABLE only in a CHECK, which stores nothing, and the planner never reasons with such a condition.
  SELECT cls, obj, pg_describe_object(ref, id, 0) AS why FROM uses JOIN unproven USING (ref, id) WHERE NOT (live AND cls = 'pg_constraint'::regclass)
  UNION SELECT cls, obj, 'expression ' || m[1] FROM tree, regexp_matches(body, '\{(\w+)', 'g') m
    WHERE m[1] !~ '^(VAR|CONST|(FUNC|OP|DISTINCT|NULLIF|SCALARARRAYOP|BOOL|ARRAYCOERCE|CONVERTROWTYPE|COLLATE|CASETEST)EXPR|(CASE|ARRAY|ROW|COALESCE|MINMAX)(EXPR)?|(CASE)?WHEN|RELABELTYPE|COERCEVIAIO|(NULL|BOOLEAN)TEST|COERCETODOMAIN(VALUE)?|SUBSCRIPTINGREF|FIELDSELECT|SQLVALUEFUNCTION)$'
  UNION SELECT cls, obj, 'text search configuration ' || cfgname FROM tree JOIN pg_ts_config c
      ON body ~ ':(?!const)\w*type(id)? 3734 ' -- taken from a column; a constant is in pg_depend, or pinned
        OR body LIKE '%:consttype 3734 %' AND (c.oid < 12000 OR EXISTS (SELECT FROM pg_depend
          WHERE classid = cls AND objid = obj AND refclassid = 'pg_ts_config'::regclass AND refobjid = c.oid))
    WHERE cfgparser >= 16384 OR EXISTS (SELECT FROM pg_ts_config_map JOIN pg_ts_dict d ON d.oid = mapdict JOIN pg_ts_template l ON l.oid = dicttemplate
      WHERE mapcfg = c.oid AND NOT (l.oid < 16384 AND tmplname IN ('simple', 'snowball') OR ('pg_ts_template'::regclass, l.oid) IN (SELECT cls, obj FROM proven)))
), found AS (
  SELECT pg_describe_object(cls, obj, 0) || coalesce(' on the domain ' || (SELECT contypid::regtype FROM pg_constraint WHERE cls = tableoid AND oid = obj AND contypid <> 0), '') || ' (' || string_agg(why, ', ' ORDER BY why) || ')' AS object, CASE WHEN cls = 'pg_class'::regclass THEN obj END AS idx FROM named GROUP BY cls, obj
  UNION ALL SELECT 'an index that another session is building on ' || relation::regclass || ' (wait for it)', NULL FROM pg_locks
    WHERE locktype = 'relation' AND mode = 'ShareLock' AND pid IS DISTINCT FROM pg_backend_pid()
      AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
  UNION ALL SELECT 'an index that another session is building on ' || coalesce(relid::regclass::text, 'a table') || ' (wait for it)', NULL
    FROM pg_stat_progress_create_index WHERE datname = current_database() AND pid <> pg_backend_pid()
)
SELECT object, date_trunc('second', clock_timestamp()) + interval '1 second',
       CASE WHEN ix.eligible AND ix.valid THEN to_jsonb(ix) END
FROM (SELECT NULL AS object, NULL::oid AS idx UNION ALL SELECT object, idx FROM found) o
LEFT JOIN (/* index metadata */) ix ON ix.oid = o.idx::bigint
ORDER BY object
