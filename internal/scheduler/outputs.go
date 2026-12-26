// SPDX-License-Identifier: Apache-2.0
package scheduler

import (
	"context"
	"crypto/rand"
	"fmt"

	"github.com/BaiTian6641/RayFlock/internal/protocol"
)

// CompleteTask commits the winning lease and its contribution together.
// Recovery can verify that pair, but cannot reconstruct a missing EXR row.
func (s *Scheduler) ledger(ctx context.Context, v *jobView) ([]protocol.SampleContribution, error) {
	j := v.job
	rows, err := s.store.ListSampleContributions(ctx, j.JobID, j.Spec.FrameStart)
	if err != nil {
		return nil, err
	}
	byTask := make(map[string]protocol.SampleContribution, len(rows))
	for _, c := range rows {
		if _, exists := byTask[c.TaskID]; exists {
			return nil, protocol.ErrConflict
		}
		byTask[c.TaskID] = c
	}
	winners := make([]protocol.SampleContribution, 0, len(rows))
	for _, t := range v.tasks {
		if t.Kind != protocol.TaskRenderSampleRange {
			continue
		}
		c, ok := byTask[t.TaskID]
		if !ok {
			if t.State == protocol.TaskCompleted {
				return nil, fmt.Errorf("%w: missing contribution for task %s", protocol.ErrConflict, t.TaskID)
			}
			continue
		}
		delete(byTask, t.TaskID)
		if c.LeaseGeneration != t.LeaseGeneration || c.WorkerID != t.AssignedWorkerID ||
			c.SampleStart != t.SampleStart || c.SampleCount != t.SampleCount || c.FrameNum != t.FrameNum {
			return nil, protocol.ErrStaleLease
		}
		if active(t) {
			continue // Standalone writes cannot advance progress or start a merge.
		}
		if t.State != protocol.TaskCompleted || t.OutputBlobSHA256 != c.EXRBlobSHA256 {
			return nil, protocol.ErrStaleLease
		}
		winners = append(winners, c)
	}
	if len(byTask) != 0 {
		return nil, protocol.ErrConflict
	}
	return winners, nil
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
