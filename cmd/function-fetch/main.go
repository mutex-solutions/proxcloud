// function-fetch is the trusted non-root helper of a GitHub function build: it stages the source and,
// for Buildpacks, checks the image layout before the push container may read it.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/functionarchive"
)

func main() {
	if len(os.Args) == 6 && os.Args[1] == "check-build-isolation" {
		var targets functionarchive.CanarySet
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if json.Unmarshal([]byte(os.Args[2]), &targets) == nil && targets.Isolated(ctx, os.Args[3], os.Args[4]) == nil &&
			os.WriteFile("/dev/termination-log", []byte("function-build-probe-v1:"+os.Args[5]), 0600) == nil {
			return
		}
		fmt.Fprintln(os.Stderr, "function build isolation unconfirmed")
		os.Exit(1)
	}
	if len(os.Args) == 2 && os.Args[1] == "prepare-buildpacks-output" {
		if prepareOutput("/out", maxOutputEntries) == nil {
			return
		}
		fmt.Fprintln(os.Stderr, "invalid build output")
		os.Exit(1)
	}
	// Only a Buildpacks Pod mounts /platform. Elsewhere the same words name a directory and a Dockerfile.
	if st, err := os.Stat("/platform"); err == nil && st.IsDir() && len(os.Args) == 3 && os.Args[1] == "stage-buildpacks" {
		data, err := os.ReadFile("/archive/url")
		if err == nil && functionarchive.FetchBuildpacks(context.Background(), string(data), "/workspace", os.Args[2]) == nil &&
			writePlatform("/", os.Args[2]) == nil {
			return
		}
	} else if len(os.Args) == 3 {
		data, err := os.ReadFile("/archive/url")
		if err == nil && functionarchive.Fetch(context.Background(), string(data), "/workspace", os.Args[1], os.Args[2]) == nil {
			return
		}
	}
	// The link is itself a short-lived credential. Never log it or an HTTP error.
	fmt.Fprintln(os.Stderr, "unable to stage the source archive")
	os.Exit(1)
}
