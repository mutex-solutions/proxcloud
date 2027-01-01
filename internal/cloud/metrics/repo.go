package metrics

import (
	"context"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// Repo backs the `usageMetrics` collection (the monthly usage records the rating cron
// charges from).
type Repo struct {
	col *pgdoc.Store
}

func NewRepo(db *pgdoc.DB) *Repo {
	return &Repo{col: db.C("usageMetrics")}
}

// FindForCurrentMonth returns only the requested cycle. A delayed close may find
// next month's traffic already recorded but no row at all for the closing month.
func (r *Repo) FindForCurrentMonth(ctx context.Context, resourceID string, cycleStart time.Time) (*UsageMetrics, error) {
	var m UsageMetrics
	found, err := r.col.FindOne(ctx, pgdoc.M{
		"resourceId":             resourceID,
		"billingCycle.startDate": cycleStart,
	}, &m)
	if err != nil || !found {
		return nil, err
	}
	return &m, nil
}

// keepPayers splits a month's totals between the profiles that paid for the server while they were metered. On each write of
// the totals it notes the current payer, and when that is another one than at the write before, that one's part ends at the
// totals as they stood. A trigger, because a portal of an older version replaces the whole document, and moves a project without
// a word. It holds the project's row: a change of payer (billingjob settleMove) writes that row before it rates the profile
// left, so a sample is either in that charge or belongs to the profile joined, the first sample of a month too.
//
// The rows of the last two months are filled in once. Their only trace of an earlier move is the traffic on the bill of another
// profile: an older version billed each profile the whole total as it stood.
const keepPayers = `
DO $$ BEGIN
 PERFORM pg_advisory_xact_lock(hashtext('usage-metrics-payer'));
 IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgrelid = '"usageMetrics"'::regclass AND tgname = 'usage_metrics_payer') THEN
  CREATE OR REPLACE FUNCTION usage_metrics_payer() RETURNS trigger LANGUAGE plpgsql AS $fn$
  DECLARE
   project_id text;
   payer text;
   payers jsonb;
  BEGIN
   SELECT doc->>'projectId' INTO project_id FROM "cloudResource" WHERE id = NEW.doc->>'resourceId';
   PERFORM 1 FROM project WHERE id = project_id FOR SHARE;
   SELECT COALESCE(NULLIF(p.doc->>'billingProfileId', ''), o.doc->>'billingProfileId', '') INTO payer
    FROM project p LEFT JOIN organization o ON o.id = p.doc->>'organizationId' WHERE p.id = project_id;
   IF TG_OP = 'UPDATE' THEN
    payer := COALESCE(payer, OLD.doc->>'payerId');
    payers := OLD.doc->'payers';
    IF payer <> OLD.doc->>'payerId' THEN
     payers := COALESCE(payers, '[]') || jsonb_build_array(jsonb_build_object('payerId', OLD.doc->'payerId', 'until', OLD.doc->'details'));
    END IF;
   END IF;
   NEW.doc := NEW.doc - 'payerId' - 'payers' || jsonb_strip_nulls(jsonb_build_object('payerId', payer, 'payers', payers));
   RETURN NEW;
  END $fn$;
  LOCK TABLE "usageMetrics" IN SHARE ROW EXCLUSIVE MODE;
  WITH recent AS (
   SELECT id, doc->>'resourceId' AS resource, (doc->'billingCycle'->>'startDate')::timestamptz AS cycle FROM "usageMetrics"
    WHERE (doc->'billingCycle'->>'startDate')::timestamptz >=
     (SELECT max((doc->'billingCycle'->>'startDate')::timestamptz) - interval '1 month' FROM "usageMetrics")
  ), server AS (
   SELECT id, doc->>'projectId' AS project_id FROM "cloudResource"
   UNION ALL SELECT doc->>'cloudResourceId', doc->>'projectId' FROM "cloudResourceHistory"
  ), owned AS (
   SELECT DISTINCT ON (r.id) r.*, COALESCE(NULLIF(p.doc->>'billingProfileId', ''), o.doc->>'billingProfileId', '') AS payer
    FROM recent r JOIN server s ON s.id = r.resource JOIN project p ON p.id = s.project_id
    LEFT JOIN organization o ON o.id = p.doc->>'organizationId' ORDER BY r.id
  ), billed AS (
   SELECT b.doc->>'billingProfileId' AS payer, (b.doc->'billingCycle'->>'startDate')::timestamptz AS cycle,
     item->>'resourceId' AS resource, item->'metadata' AS m
    FROM bill b CROSS JOIN LATERAL jsonb_array_elements(CASE jsonb_typeof(b.doc->'items') WHEN 'array' THEN b.doc->'items' ELSE '[]' END) item
    WHERE item->>'resourceType' = 'instance_traffic' AND (b.doc->'billingCycle'->>'startDate')::timestamptz >= (SELECT min(cycle) FROM recent)
  ), split AS (
   SELECT w.id, jsonb_agg(jsonb_build_object('payerId', b.payer, 'until', jsonb_build_object(
      'incomingPublicTrafficMb', COALESCE(b.m->>'incoming_public_traffic_mb', '0'),
      'incomingPrivateTrafficMb', COALESCE(b.m->>'incoming_private_traffic_mb', '0'),
      'outgoingPublicTrafficMb', COALESCE(b.m->>'outgoing_public_traffic_mb', '0'),
      'outgoingPrivateTrafficMb', COALESCE(b.m->>'outgoing_private_traffic_mb', '0'),
      'totalPublicTrafficMb', COALESCE(b.m->>'total_public_traffic_mb', '0'),
      'totalPrivateTrafficMb', COALESCE(b.m->>'total_private_traffic_mb', '0'),
      'totalTrafficMb', COALESCE(b.m->>'total_traffic_mb', '0')))
      ORDER BY COALESCE(b.m->>'total_traffic_mb', '0')::numeric) AS payers
    FROM owned w JOIN billed b ON b.resource = 'instance_traffic-' || w.resource AND b.cycle = w.cycle AND b.payer <> w.payer
    GROUP BY w.id
  )
  UPDATE "usageMetrics" u SET doc = u.doc || jsonb_strip_nulls(jsonb_build_object('payerId', w.payer, 'payers', s.payers))
   FROM owned w LEFT JOIN split s ON s.id = w.id WHERE u.id = w.id;
  CREATE TRIGGER usage_metrics_payer BEFORE INSERT OR UPDATE OF doc ON "usageMetrics" FOR EACH ROW EXECUTE FUNCTION usage_metrics_payer();
 END IF;
END $$;`

// EnsurePayers installs keepPayers. The tables it reads exist (billingjob Prepare).
func (r *Repo) EnsurePayers(ctx context.Context) error {
	db := r.col.DB()
	return db.WithTx(ctx, func(ctx context.Context) error {
		tx, err := db.Tx(ctx)
		if err == nil {
			_, err = tx.Exec(ctx, keepPayers)
		}
		return err
	})
}

// Save inserts a new doc (assigning _id) or replaces the existing one by _id.
func (r *Repo) Save(ctx context.Context, m *UsageMetrics) (*UsageMetrics, error) {
	if m.ID == "" {
		id, err := r.col.InsertOne(ctx, m)
		if err != nil {
			return nil, err
		}
		m.ID = id
		return m, nil
	}
	if _, err := r.col.Replace(ctx, m.ID, m); err != nil {
		return nil, err
	}
	return m, nil
}

// GetMetric is the find-or-create for the current cycle: returns the
// existing month doc or creates a zero-initialised one (details zeroed).
func (r *Repo) GetMetric(ctx context.Context, cr *cloud.CloudResource, startAt, endAt time.Time) (*UsageMetrics, error) {
	m, err := r.FindForCurrentMonth(ctx, cr.ID, startAt)
	if err != nil {
		return nil, err
	}
	if m != nil {
		return m, nil
	}
	s, e := startAt, endAt
	return r.Save(ctx, &UsageMetrics{
		ResourceType: cr.Type,
		ResourceID:   cr.ID,
		BillingCycle: &BillBillingCycle{StartDate: &s, EndDate: &e},
		Details:      zeroDetails(),
	})
}
