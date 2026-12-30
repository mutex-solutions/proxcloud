// function-fetch is the trusted non-root init container of a GitHub function build.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/mutex-solutions/proxcloud/internal/functionarchive"
)

func main() {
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
