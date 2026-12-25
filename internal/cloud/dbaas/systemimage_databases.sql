-- Every logical database: whether it sorts by byte, and whether it can be looked into. The template that initdb closes
-- holds nothing. Then each TimeZone setting of a database or a role, unless it is an offset or a name that the new image has
-- too ($1: the names it leaves out, each with its present name; it has none under posix/). PostgreSQL would go on in UTC with a warning.
SELECT datname, datallowconn AND datconnlimit <> -2 AS open,
  datlocprovider IN ('b', 'c') AND datcollate IN ('C', 'POSIX') AND datctype IN ('C', 'POSIX') AS byte_order, -- text search and pg_trgm read datctype
  current_setting('server_version_num')::int / 10000 AS major, NULL AS setting
FROM pg_database WHERE NOT (datname = 'template0' AND NOT datallowconn)
UNION ALL
SELECT '', true, true, current_setting('server_version_num')::int / 10000, 'the setting TimeZone' || coalesce(' of the role ' || rolname, '') ||
  coalesce(' in the logical database ' || datname, '') || ' (time zone ' || zone || coalesce(', use ' || present, '') || ')'
FROM pg_db_role_setting LEFT JOIN pg_roles r ON r.oid = setrole LEFT JOIN pg_database d ON d.oid = setdatabase, unnest(setconfig) c,
  LATERAL (SELECT substr(c, 10) AS zone, regexp_replace(substr(c, 10), '^posix/', '', 'i') AS plain) z
  LEFT JOIN LATERAL (SELECT split_part(line, ' ', 2) AS present FROM string_to_table($1::text, E'\n') line WHERE lower(split_part(line, ' ', 1)) = lower(plain)
    UNION ALL SELECT name FROM pg_timezone_names WHERE lower(name) = lower(plain) LIMIT 1) n ON true
WHERE lower(c) LIKE 'timezone=%' AND zone !~ '^(<[^>]+>)?[+-]?[0-9.:]+$' AND lower(zone) IS DISTINCT FROM lower(present)
ORDER BY 1, 5
