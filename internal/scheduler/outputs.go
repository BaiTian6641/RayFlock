// SPDX-License-Identifier: Apache-2.0
package scheduler

import (
	"context"
	"crypto/rand"
	"fmt"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

// ledger also repairs an interrupted split Store commit. A completed task
// contains the fenced owner, generation, immutable output digest and interval.
// Never infer a contribution from an active lease or from a worker checkpoint.
func (s *Scheduler) ledger(ctx context.Context, v *jobView) ([]protocol.SampleContribution, error) {
	j := v.job
	rows, err := s.store.ListSampleContributions(ctx, j.JobID, j.Spec.FrameStart)
	if err != nil {
		return nil, err
	}
	byStart := make(map[int]protocol.SampleContribution, len(rows))
	for _, c := range rows {
		byStart[c.SampleStart] = c
	}
	changed := false
	for _, t := range v.tasks {
		if t.Kind != protocol.TaskRenderSampleRange || t.State != protocol.TaskCompleted {
			continue
		}
		if c, ok := byStart[t.SampleStart]; ok {
			if c.TaskID != t.TaskID || c.LeaseGeneration != t.LeaseGeneration || c.SampleCount != t.SampleCount ||
				(t.OutputBlobSHA256 != "" && t.OutputBlobSHA256 != c.EXRBlobSHA256) {
				return nil, protocol.ErrStaleLease
			}
			continue
		}
		var c protocol.SampleContribution
		if v.reported != nil && v.reported.TaskID == t.TaskID {
			c = *v.reported
		} else {
			if t.AssignedWorkerID == "" || t.LeaseGeneration <= 0 {
				return nil, protocol.ErrStaleLease
			}
			c, err = s.contribution(t, protocol.TaskCompletion{OutputBlobSHA256: t.OutputBlobSHA256})
			if err != nil {
				return nil, err
			}
		}
		if _, err = s.store.RecordSampleContribution(ctx, c); err != nil {
			return nil, err
		}
		byStart[c.SampleStart] = c
		changed = true
	}
	if changed {
		// Only the authoritative list can be sent to the finalizer.
		return s.store.ListSampleContributions(ctx, j.JobID, j.Spec.FrameStart)
	}
	return rows, nil
}

func (s *Scheduler) recoverFinal(ctx context.Context, v *jobView) (string, error) {
	rows, err := s.store.ListArtifacts(ctx, v.job.JobID)
	if err != nil {
		return "", err
	}
	for _, a := range rows {
		if isOutput(a) {
			return a.ArtifactID, nil
		}
	}
	for _, t := range v.tasks {
		if t.State != protocol.TaskCompleted || (t.Kind != protocol.TaskFinalizeMerge && t.Kind != protocol.TaskRenderFrame) {
			continue
		}
		if !protocol.IsValidSHA256Hex(t.OutputBlobSHA256) {
			break
		}
		a := protocol.Artifact{ArtifactID: rand.Text(), JobID: v.job.JobID, Kind: protocol.ArtifactFinalOutput,
			BlobSHA256: t.OutputBlobSHA256, FrameNum: &t.FrameNum, Name: fmt.Sprintf("frame-%d", t.FrameNum), CreatedAt: s.now()}
		return a.ArtifactID, s.store.InsertArtifact(ctx, a)
	}
	return "", fmt.Errorf("%w: missing final output for %s", protocol.ErrConflict, v.job.JobID)
}
