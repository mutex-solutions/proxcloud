//go:build integration

package project

import "time"

// SetGitHubWorkloadForTest points the verifier at the integration test's fake issuer.
func (h *Handler) SetGitHubWorkloadForTest(issuer, keyURL string, now func() time.Time) {
	h.githubIssuer, h.githubJWKSURL, h.githubNow = issuer, keyURL, now
}
