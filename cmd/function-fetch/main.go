// function-fetch is the trusted non-root init container of a GitHub function build.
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
	if len(os.Args) == 3 {
		data, err := os.ReadFile("/archive/url")
		if err == nil && functionarchive.Fetch(context.Background(), string(data), "/workspace", os.Args[1], os.Args[2]) == nil {
			return
		}
	}
	// The link is itself a short-lived credential. Never log it or an HTTP error.
	fmt.Fprintln(os.Stderr, "unable to stage the source archive")
	os.Exit(1)
}
