package main

import (
	"slices"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/platform/scheduler"
)

// Certificates are renewed and delivered on every site, so both loops are maintenance jobs: the scheduled jobs are off after an
// install.
func TestMaintenanceDeliversCertificates(t *testing.T) {
	if !slices.ContainsFunc(maintenanceJobs(nil, nil, nil, nil, nil, nil, nil, nil), func(j scheduler.Job) bool {
		return j.Name == "certificatePlaces" && j.Spec == scheduler.CertificatePlacesSpec && j.Fn != nil
	}) {
		t.Fatal("no maintenance job delivers certificates")
	}
	if !slices.ContainsFunc(maintenanceJobs(nil, nil, nil, nil, nil, nil, nil, nil), func(j scheduler.Job) bool {
		return j.Name == "certificates" && j.Spec == scheduler.CertificatesSpec && j.Fn != nil
	}) {
		t.Fatal("no maintenance job renews certificates")
	}
}
