package syncjob

import (
	"context"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/mutex-solutions/proxcloud/internal/observability/pgmetrics"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

// Readings are the operator metrics of the Proxmox providers the sampler reads, off what it stored: no provider is
// called. The clocks are reported only where the scheduler runs; without it nothing moves them.
func (j *Job) Readings(scheduler bool) []pgmetrics.Reading {
	info := prometheus.NewDesc("proxcloud_provider_info", "A Proxmox provider whose servers are metered; always 1.", []string{"provider_id", "name", "region"}, nil)
	clock := prometheus.NewDesc("proxcloud_provider_metering_clock_timestamp_seconds", "Time up to which the provider's servers are metered. The first failed sample starts it too.", []string{"provider_id"}, nil)
	unproved := prometheus.NewDesc("proxcloud_provider_unproved_oldest_timestamp_seconds", "Oldest metering clock among the enabled projects whose servers the last samples could not prove.", []string{"provider_id"}, nil)
	locked := prometheus.NewDesc("proxcloud_provider_left_locks", "VMs of the provider that are locked while no task is at work on them.", []string{"provider_id"}, nil)
	readings := []pgmetrics.Reading{{Name: "provider_info", Timeout: 5 * time.Second, Read: func(ctx context.Context) ([]prometheus.Metric, error) {
		services, err := j.meteredProviders(ctx)
		if err != nil {
			return nil, err
		}
		var out []prometheus.Metric
		for i := range services {
			es := &services[i]
			out = append(out, prometheus.MustNewConstMetric(info, prometheus.GaugeValue, 1, es.ID, es.Name, es.PVERegion()))
		}
		return out, nil
	}}}
	if !scheduler {
		return readings
	}
	return append(readings, pgmetrics.Reading{Name: "provider_metering", Timeout: 5 * time.Second, Read: func(ctx context.Context) ([]prometheus.Metric, error) {
		services, err := j.meteredProviders(ctx)
		if err != nil {
			return nil, err
		}
		var out []prometheus.Metric
		var projects []project.Project // read once, and only when a project waits
		for i := range services {
			id := services[i].ID
			state, err := j.cloud.MeterState(ctx, id)
			if err != nil {
				return nil, err
			}
			if state == nil {
				continue
			}
			if state.LastOKAt != nil {
				out = append(out, timestamp(clock, *state.LastOKAt, id))
			}
			n := 0
			for vmid := range state.Locks {
				if _, left := state.LeftLock(vmid); left {
					n++
				}
			}
			if n > 0 {
				out = append(out, prometheus.MustNewConstMetric(locked, prometheus.GaugeValue, float64(n), id))
			}
			if len(state.Unproved) == 0 {
				continue
			}
			if projects == nil {
				if projects, err = j.projects.AllEnabled(ctx); err != nil {
					return nil, err
				}
			}
			// meterSampled keeps the waits of projects that left for a last charge; they must not alert.
			var oldest time.Time
			for k := range projects {
				at := state.Unproved[projects[k].ID].LastOKAt
				if !at.IsZero() && (oldest.IsZero() || at.Before(oldest)) && projects[k].HasService(id) {
					oldest = at
				}
			}
			if !oldest.IsZero() {
				out = append(out, timestamp(unproved, oldest, id))
			}
		}
		return out, nil
	}})
}

func timestamp(d *prometheus.Desc, at time.Time, provider string) prometheus.Metric {
	return prometheus.MustNewConstMetric(d, prometheus.GaugeValue, float64(at.UnixMilli())/1000, provider)
}
