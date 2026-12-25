package platformlife

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

const (
	// databaseKubeletFor bounds one machine's answer, so one that hangs does not take the time of the others.
	databaseKubeletFor = 8 * time.Second
	// databaseSampleFor is how old a kubelet's figure may be. It measures every minute, and repeats the last figure of a
	// volume that it cannot look at any more.
	databaseSampleFor = 10 * time.Minute
)

// DatabaseVolumes is how full the volumes on the database machines of an installation are, as their kubelets measure it.
// It reads only, with the credential that a run and the plan use: the platform cluster needs no new right for it, and
// installs nothing. The error of a machine that does not answer comes with the volumes of the others.
func (s *Store) DatabaseVolumes(ctx context.Context, installationID string) (dbaas.Volumes, error) {
	in, err := s.Get(ctx, installationID)
	if err != nil {
		return nil, err
	}
	sec, err := s.Secrets(ctx, installationID)
	if err != nil {
		return nil, err
	}
	_, workload := RollClients(ctx, in, sec)
	if workload == nil {
		return nil, errors.New("the platform cluster cannot be opened: its seed does not answer, or holds no kubeconfig of it")
	}
	return databaseVolumes(ctx, workload, databaseKubeletFor)
}

func databaseVolumes(ctx context.Context, workload *kamajik8s.Client, perMachine time.Duration) (dbaas.Volumes, error) {
	nodes, err := workload.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	var mu sync.Mutex
	var errs []error
	out := dbaas.Volumes{}
	var g errgroup.Group
	g.SetLimit(8)
	for _, n := range nodes {
		if str(n, "metadata", "labels", GroupLabel) != GroupDBaaS {
			continue
		}
		g.Go(func() error {
			ctx, cancel := context.WithTimeout(ctx, perMachine)
			defer cancel()
			name := str(n, "metadata", "name")
			claims, err := workload.NodeClaims(ctx, name)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				errs = append(errs, fmt.Errorf("machine %s: %w", name, err))
			}
			for _, c := range claims {
				if !c.At.IsZero() && time.Since(c.At) > databaseSampleFor {
					continue
				}
				out.Add(c.Namespace, c.Claim, dbaas.VolumeUse{Used: c.Used, Free: c.Free})
			}
			return nil
		})
	}
	_ = g.Wait() // no member returns an error
	return out, errors.Join(errs...)
}
