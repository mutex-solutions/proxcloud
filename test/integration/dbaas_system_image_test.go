//go:build integration

package integration

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/exec"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// The look UPDATE_SYSTEM_IMAGE takes into a database, against real servers of every major it is for, over TLS as
// CloudNativePG serves it. What passes here gave the same answers after a move between the real images, pgvector included:
// docs/managed-postgresql-version-baseline.md.
const systemImageOK = `
CREATE ROLE app LOGIN PASSWORD 'app-secret';
CREATE EXTENSION citext; CREATE EXTENSION pg_trgm; CREATE EXTENSION hstore; CREATE EXTENSION btree_gist; CREATE EXTENSION btree_gin;
CREATE EXTENSION unaccent; CREATE EXTENSION cube; CREATE EXTENSION earthdistance; -- the last two unused
ALTER ROLE app SET timezone = '-7';
CREATE SCHEMA ok_s; SET search_path = ok_s, public;
CREATE TYPE mood AS ENUM ('sad', 'happy'); CREATE TYPE pair AS (a int, b text); CREATE TYPE ok_range AS RANGE (subtype = numeric);
CREATE DOMAIN email AS citext CONSTRAINT ok_domain CHECK (value ~ '^[^@]+@[^@]+$');
CREATE DOMAIN unused AS text CHECK (value < 'm' COLLATE "en-x-icu"); CREATE TYPE unused_range AS RANGE (subtype = text, collation = "en-x-icu");
CREATE TABLE u (id uuid PRIMARY KEY, t text, e email, m mood, pr pair, h hstore, tags text[], data jsonb, ip inet, price numeric, f float8, i int, j int, st varchar(9),
  ts timestamp, tz timestamptz, gone timestamptz, active bool, icu text COLLATE "en-x-icu",
  CHECK (st IN ('new', 'paid')), CHECK (i > 0 AND length(t) < 99), CHECK (num_nonnulls(i, j) = 1), CHECK (tz <= now()), CHECK (ts <= CURRENT_DATE), CHECK ((data->>'n')::int > 0),
  CHECK (CASE WHEN active THEN gone IS NULL ELSE true END), CHECK (st SIMILAR TO '[a-z]+'), CHECK (price = round(price, 2)),
  CHECK (ts::date = date_trunc('month', ts::date)), CHECK (ts < now() + interval '5 minutes'), CHECK (tz::date > '2000-01-01'), CHECK (t::timestamptz IS NOT NULL),
  EXCLUDE USING gist (i WITH =, tstzrange(tz, gone) WITH &&) WHERE (active),
  total numeric GENERATED ALWAYS AS (price * i) STORED, fts tsvector GENERATED ALWAYS AS (setweight(to_tsvector('english', coalesce(t, '')), 'A')) STORED);
CREATE UNIQUE INDEX ON u (lower(t)) WHERE gone IS NULL;
CREATE INDEX ON u (e, m, pr, tags); CREATE INDEX ON u (t COLLATE "POSIX", t COLLATE "ucs_basic"); CREATE INDEX ON u (least(i, j), greatest(i, j)) INCLUDE (data);
CREATE INDEX ON u (date_trunc('day', ts), (ts::date), extract(epoch FROM ts), (ts + interval '1 day'));
CREATE INDEX ON u (date_trunc('day', tz AT TIME ZONE 'UTC'), ((tz AT TIME ZONE 'utc')::date), (tz AT TIME ZONE interval '7 hours'));
CREATE INDEX ON u USING gin (data jsonb_path_ops, (data->'tags')); CREATE INDEX ON u ((data->>'email'), ((data->>'n')::numeric)) WHERE data ? 'n';
CREATE INDEX ON u USING gin (t gin_trgm_ops, i, h, to_tsvector('english', t || ' ' || st)); CREATE INDEX ON u USING gist (lower(t) gist_trgm_ops, ip inet_ops);
CREATE INDEX ON u USING brin (tz, f); CREATE INDEX ON u USING hash (t); CREATE INDEX ON u (md5(t), regexp_replace(t, '\D', '', 'g'), host(ip), (h->'color'));
CREATE INDEX ON u (((data->>'customer_id')::bigint), tz) INCLUDE (ts) WHERE gone IS NULL; CREATE INDEX ON u (encode(sha256(t::bytea), 'hex')) WHERE t ~ similar_escape('%(a|b)', NULL);
CREATE PUBLICATION ok_pub FOR TABLE u WHERE (i > 3 AND lower(t) = 'x');
CREATE TABLE p (k text, at timestamp) PARTITION BY RANGE (lower(k), date_trunc('month', at)); CREATE TABLE p1 PARTITION OF p FOR VALUES FROM ('a', MINVALUE) TO ('m', MAXVALUE);
CREATE MATERIALIZED VIEW mv AS SELECT t FROM u; CREATE UNIQUE INDEX ON mv (t);
CREATE TEXT SEARCH CONFIGURATION fr (COPY = french); ALTER TEXT SEARCH CONFIGURATION fr ALTER MAPPING FOR word WITH unaccent, french_stem;
CREATE INDEX ON u USING gin (to_tsvector('ok_s.fr', t));
CREATE FUNCTION nobody_stores_it(text) RETURNS boolean LANGUAGE sql AS $$ SELECT $1 < 'm' COLLATE "en-x-icu" $$;
`

// Orders, and the types and operator classes that hide them.
const systemImageOrders = `
CREATE SCHEMA bad; SET search_path = bad, public;
CREATE COLLATION en_libc (provider = libc, locale = 'en_US.utf8');
CREATE TABLE s (i int, t text, j json, tz timestamptz); CREATE TABLE rt (a text COLLATE "en-x-icu"); CREATE DOMAIN icu AS text COLLATE "en-x-icu";
CREATE INDEX b_icu ON s (t COLLATE "en-x-icu"); CREATE INDEX b_libc ON s (t COLLATE en_libc);
CREATE INDEX b_pred ON s (i) WHERE t COLLATE "en-x-icu" < 'm'; CREATE INDEX b_expr ON s ((lower(t COLLATE en_libc) COLLATE "C"));
CREATE TABLE b_uniq (a text COLLATE "en-x-icu" UNIQUE); CREATE TABLE b_part (k text COLLATE "en-x-icu") PARTITION BY RANGE (k);
CREATE TABLE c (a text CONSTRAINT b_check CHECK (a COLLATE "en-x-icu" < 'm')); CREATE TABLE b_gen (a text, b text GENERATED ALWAYS AS (upper(a COLLATE "en-x-icu")) STORED);
CREATE INDEX b_wholerow ON rt ((rt)); CREATE TABLE h (r rt, d icu[]); CREATE INDEX b_rowtype ON h (r); CREATE INDEX b_domains ON h (d);
CREATE TYPE b_range AS RANGE (subtype = text, collation = "en-x-icu"); CREATE TYPE in_range AS (r b_range[]); CREATE TABLE ranges (c in_range[]);
CREATE FUNCTION cmp(text, text) RETURNS int LANGUAGE sql IMMUTABLE AS $$ SELECT 0 $$; CREATE FUNCTION cmp(json, json) RETURNS int LANGUAGE sql IMMUTABLE AS $$ SELECT 0 $$;
CREATE OPERATOR CLASS own_ops FOR TYPE text USING btree AS OPERATOR 1 <, OPERATOR 2 <=, OPERATOR 3 =, OPERATOR 4 >=, OPERATOR 5 >, FUNCTION 1 cmp(text, text);
CREATE OPERATOR CLASS own_json DEFAULT FOR TYPE json USING btree AS FUNCTION 1 cmp(json, json);
CREATE INDEX b_opclass ON s (t own_ops); CREATE TABLE b_partclass (k text) PARTITION BY RANGE (k own_ops); CREATE TYPE b_rangeclass AS RANGE (subtype = text, subtype_opclass = own_ops); CREATE TABLE classes (r b_rangeclass);
CREATE TYPE jrow AS (i int, j json); CREATE TABLE jt (r jrow); CREATE INDEX b_default ON jt (r);
CREATE DATABASE bad_locale TEMPLATE template0 LOCALE_PROVIDER icu ICU_LOCALE 'en' LOCALE 'C'; CREATE DATABASE bad_closed; ALTER DATABASE bad_closed ALLOW_CONNECTIONS false;
`

var systemImageOrdersNamed = []string{`b_icu (collation "en-x-icu")`, "b_libc (collation bad.en_libc)", `b_pred (collation "en-x-icu")`, "b_expr (collation bad.en_libc)",
	`b_uniq_a_key (collation "en-x-icu")`, `bad.b_part (collation "en-x-icu")`, `b_check on table bad.c (collation "en-x-icu")`, `table bad.b_gen (collation "en-x-icu")`,
	`b_wholerow (collation "en-x-icu")`, `b_rowtype (collation "en-x-icu")`, `b_domains (collation "en-x-icu")`, `b_range (collation "en-x-icu")`, "b_opclass (operator class bad.own_ops",
	"b_partclass (operator class bad.own_ops", "b_rangeclass (operator class bad.own_ops", "b_default (operator class bad.own_json", "the logical database bad_locale", "the logical database bad_closed (it takes no"}

// Functions, operators and types: the customer's own, and those of PostgreSQL and its extensions that are not proven.
const systemImageFunctions = `
CREATE SCHEMA bad; SET search_path = bad, public;
CREATE TABLE z (i int, t text, x xml, lat float8, lon float8, tz timestamptz, tl timestamp);
CREATE FUNCTION f_sql(text) RETURNS text LANGUAGE sql IMMUTABLE AS $$ SELECT $1 $$; CREATE INDEX b_sql ON z (f_sql(t));
CREATE FUNCTION f_body(text) RETURNS text IMMUTABLE RETURN lower($1); CREATE TABLE b_partfn (k text) PARTITION BY LIST (f_body(k));
CREATE FUNCTION f_internal(text) RETURNS int LANGUAGE internal IMMUTABLE AS 'textlen'; CREATE INDEX b_internal ON z (i) WHERE f_internal(t) > 3;
CREATE OPERATOR === (LEFTARG = text, RIGHTARG = text, FUNCTION = texteq); CREATE TABLE o (a text CONSTRAINT b_operator CHECK (a === 'x'));
CREATE TYPE own; CREATE FUNCTION own_in(cstring) RETURNS own LANGUAGE internal IMMUTABLE STRICT AS 'int4in'; CREATE FUNCTION own_out(own) RETURNS cstring LANGUAGE internal IMMUTABLE STRICT AS 'int4out';
CREATE TYPE own (INPUT = own_in, OUTPUT = own_out, LIKE = int4); CREATE CAST (own AS int4) WITHOUT FUNCTION AS IMPLICIT; CREATE TABLE ot (a own); CREATE INDEX b_type ON ot (a);
CREATE INDEX b_age ON z (age(tz, '2020-01-01Z')); CREATE TABLE b_stored (tl timestamp, ts timestamptz GENERATED ALWAYS AS (tl AT TIME ZONE 'America/Edmonton') STORED);
CREATE INDEX b_atan ON z (atan2(lat, lon), (lat ^ 2)); CREATE INDEX b_xpath ON z (xpath_exists('/a', x));
CREATE INDEX b_distance ON z ((point(lon, lat) <@> point(1, 2))); CREATE INDEX b_earth ON z USING gist (ll_to_earth(lat, lon));
ALTER TABLE z ADD CONSTRAINT b_live CHECK (tz::date > '2000-01-01' AND atan(lat) < 1), ADD CONSTRAINT b_node CHECK ((i, t) < (1, 'b'));
CREATE TEXT SEARCH DICTIONARY syn (TEMPLATE = synonym, SYNONYMS = synonym_sample); CREATE TEXT SEARCH CONFIGURATION own_ts (COPY = english); ALTER TEXT SEARCH CONFIGURATION own_ts ALTER MAPPING FOR asciiword WITH syn;
CREATE INDEX b_config ON z USING gin (to_tsvector('bad.own_ts', t)); CREATE TABLE b_fts (t text, s tsvector GENERATED ALWAYS AS (to_tsvector('bad.own_ts', t)) STORED); CREATE TABLE l (t text, c regconfig); CREATE INDEX b_configs ON l USING gin (to_tsvector(c, t));
ALTER DATABASE postgres SET timezone = 'Asia/Calcutta'; ALTER ROLE app SET timezone = 'EST5EDT';
`

var systemImageFunctionsNamed = []string{"b_sql (function bad.f_sql(text))", "b_partfn (function bad.f_body(text))", "b_internal (function bad.f_internal(text))", "b_operator on table bad.o (operator bad.===(text,text))", "b_type (type bad.own)",
	"b_age (function age(", "table bad.b_stored (function timezone(", "b_atan (function atan2(double precision,double precision), operator ^(", "b_xpath (function xpath_exists(",
	"b_distance (operator public.<@>(", "b_earth (function public.ll_to_earth(", "b_live on table bad.z (function atan(double precision))",
	"b_node on table bad.z (expression ROWCOMPAREEXPR)", "b_config (text search configuration own_ts)", "table bad.b_fts (text search configuration own_ts)", "b_configs (text search configuration own_ts)",
	"the setting TimeZone in the logical database postgres (time zone Asia/Calcutta, use Asia/Kolkata)", "the setting TimeZone of the role app (time zone EST5EDT, use America/New_York)"}

// What a list of names, or of what the customer can add to, would let through.
const systemImageDisguised = `
CREATE SCHEMA bad; SET search_path = bad, public;
CREATE DOMAIN angle AS float8; CREATE CAST (angle AS float8) WITH FUNCTION atan(float8); -- ignored with a warning, and in pg_cast
CREATE TABLE z (t text, x float8, tz timestamptz); CREATE INDEX b_cast ON z (atan(x));
CREATE FUNCTION lower(float8) RETURNS float8 LANGUAGE internal IMMUTABLE AS 'datan'; CREATE INDEX b_name ON z (bad.lower(x));
CREATE TEXT SEARCH TEMPLATE simple (INIT = dsynonym_init, LEXIZE = dsynonym_lexize); CREATE TEXT SEARCH DICTIONARY syn (TEMPLATE = bad.simple, SYNONYMS = synonym_sample);
CREATE TEXT SEARCH CONFIGURATION own_ts (COPY = english); ALTER TEXT SEARCH CONFIGURATION own_ts ALTER MAPPING FOR asciiword WITH syn; CREATE INDEX b_template ON z USING gin (to_tsvector('bad.own_ts', t));
CREATE TABLE places (p earth); ALTER DOMAIN earth ADD CONSTRAINT b_west CHECK (atan(value -> 1) < 1);
CREATE PUBLICATION b_pub FOR TABLE z WHERE ((tz AT TIME ZONE 'America/Edmonton')::date = '2026-11-01');
ALTER ROLE postgres SET timezone = 'CET-1CEST'; ALTER DATABASE postgres SET timezone = 'Asia/Tokyo'; ALTER ROLE app SET timezone = 'Asia/Calcutta';
SET allow_system_table_mods = on; UPDATE pg_db_role_setting SET setconfig = replace(setconfig::text, 'Asia/', 'Posix/Asia/')::text[]; -- this image has no posix/
`

var systemImageDisguisedNamed = []string{"b_cast (function atan(double precision))", "b_name (function bad.lower(double precision))", "b_template (text search configuration own_ts)",
	"b_west on the domain public.earth (function atan(", "not_3d on the domain public.earth (", "not_point on the domain public.earth (", "on_surface on the domain public.earth (",
	"table bad.z in publication b_pub (function timezone(", "the logical database postgres (time zone Posix/Asia/Tokyo, use Asia/Tokyo)",
	"the role app (time zone Posix/Asia/Calcutta, use Asia/Kolkata)", "the role postgres (time zone CET-1CEST)"}

// Indexes that the job must be able to create again, with its own search path.
const systemImageTried = `
CREATE SCHEMA bad; SET search_path = bad, public;
CREATE FUNCTION clean(text) RETURNS text LANGUAGE sql IMMUTABLE AS $$ SELECT lower($1) $$;
CREATE FUNCTION words(text) RETURNS tsvector LANGUAGE plpgsql IMMUTABLE AS $$ BEGIN RETURN array_to_tsvector(string_to_array(clean($1), ' ')); END $$;
CREATE FUNCTION strict_sql(text) RETURNS text LANGUAGE sql IMMUTABLE STRICT AS $$ SELECT clean($1) $$;
CREATE FUNCTION number(text) RETURNS int LANGUAGE plpgsql IMMUTABLE AS $$ BEGIN RETURN $1::int; END $$;
CREATE FUNCTION no_null(text) RETURNS text LANGUAGE plpgsql IMMUTABLE AS $$ BEGIN IF $1 IS NULL THEN RAISE 'null'; END IF; RETURN $1; END $$;
CREATE FUNCTION long_text(text) RETURNS int LANGUAGE internal IMMUTABLE AS 'textlen'; -- a null would end the server
CREATE TABLE empty (t text);
CREATE TABLE filled (t text); CREATE INDEX b_rows ON filled USING gin (words(t)); CREATE INDEX b_pred ON filled (t) WHERE words(t) IS NULL; INSERT INTO filled VALUES ('Red blue');
CREATE TABLE late (t text); CREATE INDEX b_late ON late USING gin (words(t)) WHERE t < 'b'; INSERT INTO late SELECT 'x' FROM generate_series(1, 5000); INSERT INTO late VALUES ('a');
CREATE TABLE fine (t text NOT NULL); CREATE INDEX ok_partial ON fine (number(t)) WHERE t ~ '^[0-9]+$'; CREATE INDEX ok_null ON fine (no_null(t), long_text(t)); INSERT INTO fine VALUES ('Red blue'), ('7');
CREATE INDEX ok_empty ON fine (no_null(t)) WHERE t = '0';
CREATE FUNCTION cmp(text, text) RETURNS int LANGUAGE sql IMMUTABLE AS $$ SELECT 0 $$;
CREATE OPERATOR CLASS own_ops FOR TYPE text USING btree AS OPERATOR 1 <, OPERATOR 2 <=, OPERATOR 3 =, OPERATOR 4 >=, OPERATOR 5 >, FUNCTION 1 cmp(text, text);
CREATE INDEX b_opclass ON filled (t own_ops);
`

// Both came with a later major.
const systemImageCtype = `CREATE DATABASE bad_ctype TEMPLATE template0 LOCALE_PROVIDER builtin BUILTIN_LOCALE 'C.UTF-8' LC_CTYPE 'en_US.utf8';`
const systemImageVirtual = `CREATE TABLE bad.b_virtual (a float8, b float8 GENERATED ALWAYS AS (atan(a)) VIRTUAL);`

type systemImageAPI struct {
	dbaas.K8sAPI
	app     map[string]any
	secrets map[string]map[string][]byte
	host    string
	applied map[string]any
}

func (a *systemImageAPI) GetApplication(_ context.Context, _, name string) (map[string]any, error) {
	if meta, _ := a.app["metadata"].(map[string]any); meta["name"] != name {
		return nil, nil
	}
	raw, err := json.Marshal(a.app)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	return out, json.Unmarshal(raw, &out)
}
func (a *systemImageAPI) ListPods(context.Context, string, string) ([]map[string]any, error) {
	return nil, nil
}
func (a *systemImageAPI) GetSecretData(_ context.Context, _, name string) (map[string][]byte, error) {
	return a.secrets[name], nil
}
func (a *systemImageAPI) GetService(context.Context, string, string) (map[string]any, error) {
	return map[string]any{"status": map[string]any{"loadBalancer": map[string]any{"ingress": []any{map[string]any{"ip": a.host}}}}}, nil
}
func (a *systemImageAPI) ListCRs(context.Context, string, string, string, string, string) ([]map[string]any, error) {
	return []map[string]any{{"metadata": map[string]any{"name": a.app["metadata"].(map[string]any)["name"]},
		"status": map[string]any{"phase": "Cluster in healthy state", "readyInstances": 1.0}}}, nil
}
func (a *systemImageAPI) ApplyApplication(_ context.Context, app map[string]any) error {
	a.applied = app
	return nil
}
func (a *systemImageAPI) MergePatchCR(ctx context.Context, _, _, _, ns, name string, patch map[string]any) (map[string]any, error) {
	app, err := a.GetApplication(ctx, ns, name)
	if err != nil {
		return nil, err
	}
	applyMergePatch(app, patch)
	a.applied = app
	return app, nil
}

func TestSystemImageCheckReadsEveryMajor(t *testing.T) {
	const id = "pc-d-abc12345"
	ca, caKey := certificate(t, &x509.Certificate{IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}, nil, nil)
	leaf, leafKey := certificate(t, &x509.Certificate{DNSNames: []string{id + "-rw"}}, ca, caKey)
	otherCA, _ := certificate(t, &x509.Certificate{IsCA: true, BasicConstraintsValid: true}, nil, nil)
	der, err := x509.MarshalECPrivateKey(leafKey)
	if err != nil {
		t.Fatal(err)
	}
	for _, major := range []string{"15", "16", "17", "18"} {
		t.Run(major, func(t *testing.T) {
			t.Parallel()
			ctx, image := t.Context(), "postgres:"+major+"-alpine"
			pullImage(t, image)
			c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
				ContainerRequest: testcontainers.ContainerRequest{
					Image: image,
					Env: map[string]string{"POSTGRES_PASSWORD": "super-secret", "POSTGRES_INITDB_ARGS": "--locale=C --encoding=UTF8",
						"CRT": certPEM(leaf), "KEY": string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der}))},
					Entrypoint: []string{"sh", "-c", `echo "$CRT" >/tmp/tls.crt; echo "$KEY" >/tmp/tls.key; chown postgres /tmp/tls.*; chmod 600 /tmp/tls.key
exec docker-entrypoint.sh postgres -c ssl=on -c ssl_cert_file=/tmp/tls.crt -c ssl_key_file=/tmp/tls.key`},
					ExposedPorts: []string{"5432/tcp"},
					WaitingFor:   wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(2 * time.Minute),
				},
				Started: true,
			})
			testcontainers.CleanupContainer(t, c)
			if err != nil {
				t.Fatal(err)
			}
			psql := func(sql string) {
				t.Helper()
				if err := c.CopyToContainer(ctx, []byte("SET client_min_messages = error;"+sql), "/tmp/in.sql", 0o644); err != nil {
					t.Fatal(err)
				}
				code, out, err := c.Exec(ctx, []string{"psql", "-U", "postgres", "-qXv", "ON_ERROR_STOP=1", "-f", "/tmp/in.sql"}, exec.Multiplexed())
				if err != nil {
					t.Fatal(err)
				}
				if code != 0 {
					text := make([]byte, 2000)
					n, _ := out.Read(text)
					t.Fatalf("psql: %s", text[:n])
				}
			}
			psql(systemImageOK)
			orders, functions := systemImageOrders, systemImageFunctions
			ordersNamed, functionsNamed := systemImageOrdersNamed, systemImageFunctionsNamed
			if major >= "17" {
				orders, ordersNamed = orders+systemImageCtype, append(slices.Clone(ordersNamed), "the logical database bad_ctype")
			}
			if major >= "18" {
				functions, functionsNamed = functions+systemImageVirtual, append(slices.Clone(functionsNamed), "table bad.b_virtual (function atan(")
			}
			psql(orders)

			cfg := dbaas.Config{ArgoNamespace: "argocd", ChartVersion: "0.5.3"}
			spec := dbaas.DatabaseSpec{ID: id, ProjectID: "p1", Engine: dbaas.EnginePostgreSQL, Version: major, Replicas: 1, CPU: 1, MemoryGiB: 1, StorageGiB: 1}
			app := dbaas.BuildApplication(cfg, spec, "svc", "", dbaas.BuildValues(cfg, spec))
			source := app["spec"].(map[string]any)["source"]
			app["status"] = map[string]any{"health": map[string]any{"status": "Healthy"},
				"sync": map[string]any{"status": "Synced", "comparedTo": map[string]any{"source": source}}}
			api := &systemImageAPI{app: app, secrets: map[string]map[string][]byte{
				id + "-superuser": {"username": []byte("postgres"), "password": []byte("super-secret")},
				id + "-ca":        {"ca.crt": []byte(certPEM(otherCA))},
			}}
			if api.host, err = c.ContainerIP(ctx); err != nil {
				t.Fatal(err)
			}
			cfg.ChartVersion = "0.6.2"
			svc := dbaas.NewWithAPI(api, cfg, "svc")
			refused := func(want string) string {
				t.Helper()
				err := svc.UpdateSystemImage(ctx, "p1", id)
				if err == nil || !strings.Contains(err.Error(), want) || api.applied != nil {
					t.Fatalf("got %v, applied %v, want %q", err, api.applied, want)
				}
				text := err.Error()
				if e, ok := err.(*httpx.HTTPError); ok && e.Details != nil {
					raw, _ := json.Marshal(e.Details)
					var details struct {
						Indexes []struct {
							Name, Reason string
							NoRows       bool
						}
					}
					if err := json.Unmarshal(raw, &details); err != nil {
						t.Fatal(err)
					}
					for _, ix := range details.Indexes {
						if ix.Name == "bad.ok_empty" && !ix.NoRows {
							t.Error("empty sample was not reported")
						}
						text += "; " + ix.Reason
					}
				}
				return text
			}
			refused("could not look into this database") // a server the CA of this database did not sign
			api.secrets[id+"-ca"]["ca.crt"] = []byte(certPEM(ca))

			named := func(bad []string) {
				t.Helper()
				text := refused("Nothing was changed")
				for _, name := range bad {
					if !strings.Contains(text, name) {
						t.Errorf("%s is not named", name)
					}
				}
				if n := strings.Count(text, "; ") + 1; n != len(bad) {
					t.Errorf("%d objects named, want %d: %s", n, len(bad), text)
				}
			}
			named(ordersNamed)
			psql("DROP SCHEMA bad CASCADE; DROP DATABASE bad_locale; DROP DATABASE IF EXISTS bad_ctype; ALTER DATABASE bad_closed ALLOW_CONNECTIONS true;" + functions)
			named(functionsNamed)
			psql("DROP SCHEMA bad CASCADE;" + systemImageDisguised)
			named(systemImageDisguisedNamed)

			// An index that only the search path of the customer's own sessions can build is not one to drop. Nothing is
			// wrong with a predicate that skips what the expression refuses, or with a function that takes no null.
			psql("DROP SCHEMA bad CASCADE; ALTER DOMAIN earth DROP CONSTRAINT IF EXISTS b_west; ALTER DATABASE postgres RESET timezone; ALTER ROLE app RESET timezone; ALTER ROLE postgres RESET timezone;" + systemImageTried)
			tried := []string{"b_rows", "b_pred", "b_late", "b_opclass"}
			if major < "17" { // later ones refuse to create it
				psql("SET search_path = bad, public; CREATE INDEX b_strict ON empty (strict_sql(t))")
				tried = append(tried, "b_strict")
			}
			if major == "16" {
				// All matching rows are past block 1000. The unqualified call in words fails with the job's search path.
				psql(`SET search_path = bad, public; CREATE TABLE threads (t text, open boolean);
					INSERT INTO threads SELECT repeat('red blue ', 20)||'x', i > 190000 FROM generate_series(1,200000) i;
					CREATE INDEX b_tail ON threads USING gin (words(t)) WHERE open`)
				tried = append(tried, "b_tail")
			}
			text := refused("system image")
			for _, name := range tried {
				if !regexp.MustCompile(name + ` \([^;]*in postgres`).MatchString(strings.Split(text, ". Drop the indexes")[0]) {
					t.Errorf("%s is no blocker: %s", name, text)
				}
			}
			for _, name := range []string{"ok_partial", "ok_null", "ok_empty"} {
				if !regexp.MustCompile(`; index bad\.` + name).MatchString(strings.Split(text, "uses collation C")[1]) {
					t.Errorf("%s cannot be rebuilt: %s", name, text)
				}
			}

			// Clean, but another session has not finished the build of an index.
			psql("DROP SCHEMA bad CASCADE")
			go func() {
				_, _, _ = c.Exec(ctx, []string{"psql", "-U", "postgres", "-qXc", `BEGIN; CREATE INDEX ON ok_s.u (icu); SELECT pg_sleep(600)`})
			}()
			psql(`DO $$ BEGIN WHILE NOT EXISTS (SELECT FROM pg_stat_activity WHERE wait_event = 'PgSleep' AND query LIKE 'BEGIN; CREATE%') LOOP
				PERFORM pg_stat_clear_snapshot(), pg_sleep(0.1); END LOOP; END $$`)
			named([]string{"an index that another session is building on ok_s.u"})
			psql("SELECT pg_terminate_backend(pid, 10000) FROM pg_stat_activity WHERE query LIKE 'BEGIN; CREATE%'")

			// Clean, and with the plain account of a database made without superuser access.
			delete(api.secrets, id+"-superuser")
			api.secrets[id+"-app"] = map[string][]byte{"username": []byte("app"), "password": []byte("app-secret"), "dbname": []byte("app")}
			before := time.Now()
			if err := svc.UpdateSystemImage(ctx, "p1", id); err != nil {
				t.Fatal(err)
			}
			annotations := api.applied["metadata"].(map[string]any)["annotations"].(map[string]any)
			since, err := time.Parse(time.RFC3339, annotations["proxcloud.io/os-base-since"].(string))
			if err != nil || since.Before(before) || since.After(time.Now().Add(2*time.Second)) {
				t.Errorf("since %v, %v, asked at %v", since, err, before)
			}
		})
	}
}

func certPEM(c *x509.Certificate) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw}))
}

// certificate signs template with parent, or with its own key when parent is nil.
func certificate(t *testing.T, template, parent *x509.Certificate, parentKey *ecdsa.PrivateKey) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template.SerialNumber, template.Subject = big.NewInt(time.Now().UnixNano()), pkix.Name{CommonName: "test"}
	template.NotBefore, template.NotAfter = time.Now().Add(-time.Hour), time.Now().Add(time.Hour)
	if parent == nil {
		parent, parentKey = template, k
	}
	der, err := x509.CreateCertificate(rand.Reader, template, parent, k.Public(), parentKey)
	if err != nil {
		t.Fatal(err)
	}
	c, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return c, k
}
