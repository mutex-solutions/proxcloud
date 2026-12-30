package registry

import (
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"time"
)

// ImageReportPath is served by registry-front for an exact, portal-only pull scope.
const ImageReportPath = "/image-report"

const ImageReportMaxAge = 24 * time.Hour
const imageReportMaxBytes = 16 << 10

var imageReportDigest = regexp.MustCompile(`^(?:sha256:[0-9a-f]{64}|sha512:[0-9a-f]{128})$`)

// ValidImageReportDigest accepts canonical OCI digests, not tags or abbreviated digests.
func ValidImageReportDigest(digest string) bool { return imageReportDigest.MatchString(digest) }

// ImageReport is the allowlisted summary of an existing result exported by the registry provider.
// Counts are mandatory, including zeros. Unknown fields are never passed through.
type ImageReport struct {
	Version    int                `json:"version"`
	Repository string             `json:"repository"`
	Digest     string             `json:"digest"`
	ReportedAt time.Time          `json:"reportedAt"`
	Counts     *ImageReportCounts `json:"counts"`
}

type ImageReportCounts struct {
	Critical *uint32 `json:"critical"`
	High     *uint32 `json:"high"`
	Medium   *uint32 `json:"medium"`
	Low      *uint32 `json:"low"`
	Unknown  *uint32 `json:"unknown"`
}

// ReadImageReport checks the source's exact repository and digest again, independently of how the export was selected.
// An invalid export is not a report with zero findings, and its body or parse errors must not reach clients or logs.
func ReadImageReport(r io.Reader, repository, digest string, now time.Time) (ImageReport, error) {
	invalid := errors.New("invalid registry image report")
	data, err := io.ReadAll(io.LimitReader(r, imageReportMaxBytes+1))
	if err != nil || len(data) > imageReportMaxBytes {
		return ImageReport{}, invalid
	}
	var report ImageReport
	if json.Unmarshal(data, &report) != nil || report.Version != 1 || report.Repository != repository || report.Digest != digest ||
		report.ReportedAt.IsZero() || report.ReportedAt.After(now.Add(5*time.Minute)) || report.Counts == nil {
		return ImageReport{}, invalid
	}
	c := report.Counts
	if c.Critical == nil || c.High == nil || c.Medium == nil || c.Low == nil || c.Unknown == nil {
		return ImageReport{}, invalid
	}
	return report, nil
}
