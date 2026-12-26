// SPDX-License-Identifier: Apache-2.0
package manager

import (
	"context"
	"slices"
	"sync"

	"github.com/BaiTian6641/RayFlock/internal/contracts"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

// mergeAwareStore wraps contracts.Store so that TaskFinalizeMerge tasks belonging
// to jobs in JobMerging state can be claimed atomically even when the underlying
// Store.ClaimNextTask query only scans QUEUED/RUNNING jobs.
type mergeAwareStore struct {
	contracts.Store
	claimMu sync.Mutex
}

func (m *mergeAwareStore) ClaimNextTask(ctx context.Context, req protocol.TaskClaimRequest) (*protocol.Task, error) {
	t, err := m.Store.ClaimNextTask(ctx, req)
	if err != nil || t != nil {
		return t, err
	}
	if !slices.Contains(req.AllowedTaskKinds, protocol.TaskFinalizeMerge) {
		return nil, nil
	}

	m.claimMu.Lock()
	defer m.claimMu.Unlock()

	mergingJobs, err := m.Store.ListJobs(ctx, protocol.JobFilter{
		States: []protocol.JobState{protocol.JobMerging},
	})
	if err != nil || len(mergingJobs) == 0 {
		return nil, err
	}

	mergeReq := req
	mergeReq.AllowedTaskKinds = []protocol.TaskKind{protocol.TaskFinalizeMerge}

	for _, j := range mergingJobs {
		if err := m.Store.UpdateJobState(ctx, j.JobID, protocol.JobRunning, protocol.JobStatePatch{}); err != nil {
			continue
		}
		claimed, claimErr := m.Store.ClaimNextTask(ctx, mergeReq)
		_ = m.Store.UpdateJobState(ctx, j.JobID, protocol.JobMerging, protocol.JobStatePatch{})
		if claimErr != nil {
			return nil, claimErr
		}
		if claimed != nil {
			return claimed, nil
		}
	}
	return nil, nil
}
