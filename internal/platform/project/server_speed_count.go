package project

import (
	"context"
	"maps"
	"slices"
	"strconv"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// NetworkServers counts the servers of a flavor with a network speed.
type NetworkServers struct {
	Total   int `json:"total"`
	Pending int `json:"pending"` // not at the wanted speed on every card, or not read yet
	Own     int `json:"own"`
}

// NetworkSpeedServers counts the servers of each flavor in speeds (slug to Mbps) from their rows.
func NetworkSpeedServers(ctx context.Context, db *pgdoc.DB, speeds map[string]int) (map[string]NetworkServers, error) {
	out := make(map[string]NetworkServers, len(speeds))
	if err := db.C("cloudResource").Ensure(ctx); err != nil { // the table appears on the first write
		return nil, err
	}
	if err := speedStore(db).Ensure(ctx); err != nil {
		return nil, err
	}
	rows, err := db.Pool.Query(ctx, `SELECT r.doc->'data'->'server'->'flavor'->>'id', coalesce(r.doc->'data'->>'pveNetworkSpeed',''),
		coalesce(s.doc->>'mbps',''), count(*) FROM "cloudResource" r LEFT JOIN "`+serverSpeedCollection+`" s
		ON s.id = (r.doc->>'serviceId') || '/' || (r.doc->>'externalId')
		AND s.doc->>'serviceId' = r.doc->>'serviceId' AND s.doc->>'projectId' = r.doc->>'projectId'
		AND s.doc->>'vmUuid' = nullif(r.doc->'data'->>'pveUUID', '')
		WHERE r.doc->>'type' = $1 AND r.doc->'data'->'server'->'flavor'->>'id' = ANY($2)
		AND NOT starts_with(coalesce(r.doc->>'externalId',''), $3) GROUP BY 1,2,3`,
		cloud.TypeServer, slices.Collect(maps.Keys(speeds)), cloud.BuildNamePrefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var slug, speed, want string
		var n int
		if err := rows.Scan(&slug, &speed, &want, &n); err != nil {
			return nil, err
		}
		c := out[slug]
		c.Total += n
		if want == "" {
			want = strconv.Itoa(speeds[slug])
		} else {
			c.Own += n
		}
		if speed != "none" && speed != want {
			c.Pending += n
		}
		out[slug] = c
	}
	return out, rows.Err()
}
