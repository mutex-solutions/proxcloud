// vault-continuity preprovisions an independent continuity row. It cannot
// recreate a genesis, clear a recovery case or enable a provider.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

func main() {
	var dir, domain, installation, cluster, seal string
	flag.StringVar(&dir, "dir", "", "absolute private local continuity mount")
	flag.StringVar(&domain, "domain", "", "independently pinned public domain ID")
	flag.StringVar(&installation, "installation", "", "verified fresh installation ID")
	flag.StringVar(&cluster, "cluster", "", "verified isolated OpenBao cluster ID")
	flag.StringVar(&seal, "seal", "", "verified installation seal generation ID")
	fresh := flag.Bool("confirm-fresh-isolated-site", false, "assert the operator verified fresh isolated storage; never use for recovery")
	fence := flag.String("fence-recovery-case", "", "independently fence this case ID; isolate ingress and jobs before restoring anything")
	flag.Parse()
	if flag.NArg() == 0 && !*fresh && *fence != "" {
		anchor, err := platformlife.OpenFileVaultContinuity(dir, domain)
		if err == nil {
			defer anchor.Close()
			if _, err := anchor.FenceRecovery(context.Background(), installation, cluster, seal, *fence); err == nil {
				fmt.Println("Vault recovery fence recorded; keep ingress isolated and jobs stopped")
				return
			}
		}
		fmt.Fprintln(os.Stderr, "Vault recovery fence not recorded; do not proceed with restore")
		os.Exit(1)
	}
	if !*fresh || *fence != "" || flag.NArg() != 0 || platformlife.PrepareIndependentVaultAnchor(dir, domain, installation, cluster, seal) != nil {
		fmt.Fprintln(os.Stderr, "Vault continuity anchor not prepared; never replace or reinitialize missing recovery evidence")
		os.Exit(1)
	}
	fmt.Println("Vault continuity scope prepared; no access has been enabled")
}
