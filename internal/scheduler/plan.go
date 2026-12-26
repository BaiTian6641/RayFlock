// SPDX-License-Identifier: Apache-2.0
package scheduler

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"time"

	"github.com/BaiTian6641/RayFlock/internal/cas"
	"github.com/BaiTian6641/RayFlock/internal/protocol"
	"github.com/BaiTian6641/RayFlock/internal/scheduler/admission"
)

func validateRequest(r *protocol.CreateJobRequest) error {
	if r.Mode == "" {
		r.Mode = protocol.JobModeStillSingle
	}
	if r.Engine == "" {
		r.Engine = protocol.EngineCycles
	}
	if r.FidelityTier == "" {
		r.FidelityTier = protocol.FidelityVisual
		if r.Engine == protocol.EngineEEVEE {
			r.FidelityTier = protocol.FidelityStrict
		}
	}
	if r.FinalizerProfile == "" {
		r.FinalizerProfile = protocol.FinalizerNative
	}
	switch r.Mode {
	case protocol.JobModeStillSingle, protocol.JobModeStillClusterCycles, protocol.JobModeAnimationPool:
	default:
		return protocol.ErrInvalidRequest
	}
	switch r.FidelityTier {
	case protocol.FidelityVisual, protocol.FidelityStrict, protocol.FidelityReference, protocol.FidelityPreview:
	default:
		return protocol.ErrInvalidRequest
	}
	switch r.FinalizerProfile {
	case protocol.FinalizerNative, protocol.FinalizerReplayVerified, protocol.FinalizerLinearMaster:
	default:
		return protocol.ErrInvalidRequest
	}
	major, minor, _, ok := admission.Version(r.BlenderVersion)
	if !ok || major < 4 || (major == 4 && minor < 2) ||
		(r.Engine != protocol.EngineCycles && r.Engine != protocol.EngineEEVEE) ||
		r.Priority < 0 || r.Priority > 100 || r.MinVRAMMB < 0 || !protocol.IsValidSHA256Hex(r.ManifestHash) {
		return protocol.ErrInvalidRequest
	}
	spec := &r.Spec
	if spec.FrameStep == 0 {
		spec.FrameStep = 1
	}
	if spec.Samples == 0 && r.Mode != protocol.JobModeStillClusterCycles {
		spec.Samples = 1
	}
	if spec.Samples <= 0 || spec.SliceSamples < 0 || spec.FrameStep < 1 ||
		spec.ResolutionX < 0 || spec.ResolutionY < 0 ||
		(r.Mode == protocol.JobModeAnimationPool && spec.FrameEnd < spec.FrameStart) {
		return protocol.ErrInvalidRequest
	}
	return nil
}

// Blender 5 renamed the two sampling sequences exposed by 4.4–4.5.
func samplingPattern(version, pattern string) string {
	major, _, _, _ := admission.Version(version)
	switch pattern {
	case "SOBOL_BURLEY", "TABULATED_SOBOL":
		if major == 4 {
			return "SOBOL_BURLEY"
		}
		return "TABULATED_SOBOL"
	case "BLUE_NOISE", "BLUE_NOISE_PURE":
		if major == 4 {
			return "BLUE_NOISE_PURE"
		}
		return "BLUE_NOISE"
	default:
		return ""
	}
}

func (s *Scheduler) preflight(ctx context.Context, j *protocol.Job) error {
	degrade := func(note string) {
		j.Mode = protocol.JobModeStillSingle
		j.DegradeNotes = append(j.DegradeNotes, note)
	}
	cluster := j.Mode == protocol.JobModeStillClusterCycles
	if j.Engine == protocol.EngineCycles && j.Spec.SamplingPattern != "" {
		if normalized := samplingPattern(j.BlenderVersion, j.Spec.SamplingPattern); normalized != "" {
			j.Spec.SamplingPattern = normalized
		} else if cluster {
			return fmt.Errorf("%w: unsupported sampling pattern", protocol.ErrInvalidRequest)
		}
	}
	if cluster {
		major, minor, _, _ := admission.Version(j.BlenderVersion)
		if j.Engine != protocol.EngineCycles {
			degrade("Sample ranges require Cycles")
		}
		if j.Spec.HasCryptomatte {
			degrade("Cryptomatte requires a single full-frame render")
		}
		if major == 4 && minor <= 3 {
			degrade("Blender 4.2/4.3 lacks compatible sample subsets")
		}
		if j.Spec.Samples < 2 {
			degrade("Too few samples to distribute")
		}
	}
	bind := (j.FidelityTier == protocol.FidelityStrict || j.FidelityTier == protocol.FidelityReference) && j.AffinityFingerprint == ""
	if !bind && j.Mode != protocol.JobModeStillClusterCycles {
		return nil
	}

	workers, err := s.store.ListWorkers(ctx, protocol.WorkerFilter{OnlyReady: true})
	if err != nil {
		return err
	}
	admission.Rank(workers, j.Engine)
	if bind {
		for _, w := range workers {
			candidate := *j
			candidate.AffinityFingerprint = w.VerifiedCaps.AffinityFingerprint
			if admission.Eligible(w, candidate, protocol.TaskRenderFrame, j.CreatedAt) {
				j.AffinityFingerprint = candidate.AffinityFingerprint
				break
			}
		}
		if j.AffinityFingerprint == "" {
			return fmt.Errorf("%w: no certified affinity group available", protocol.ErrConflict)
		}
	}
	if j.Mode != protocol.JobModeStillClusterCycles {
		return nil
	}

	// Predict wall time saved over the fastest eligible worker. With fewer
	// than two measurements an explicit preference can queue for a future pool.
	var sum, fastest float64
	count := 0
	for _, w := range workers {
		if !admission.Eligible(w, *j, protocol.TaskRenderSampleRange, j.CreatedAt) {
			continue
		}
		rate := w.ThroughputEMA[string(j.Engine)]
		if rate > 0 && !math.IsInf(rate, 0) {
			count++
			sum += rate
			fastest = max(fastest, rate)
		}
	}
	switch {
	case count >= 2 && fastest >= 0.85*sum:
		degrade("Predicted cluster time savings do not exceed 15%")
	case count < 2 && !j.Spec.PreferCluster:
		degrade("Insufficient qualified workers with measured throughput")
	default:
		if j.Spec.SamplingPattern == "" {
			j.Spec.SamplingPattern = samplingPattern(j.BlenderVersion, "TABULATED_SOBOL")
		}
		if j.Spec.SliceSamples == 0 {
			j.Spec.SliceSamples = min(32, 1+(j.TotalSamples-1)/max(2, count))
		}
	}
	return nil
}

type plan struct {
	job   protocol.Job
	tasks []protocol.Task
	pins  []string
}

func (s *Scheduler) plan(ctx context.Context, r protocol.CreateJobRequest, actor string) (plan, error) {
	if err := validateRequest(&r); err != nil {
		return plan{}, err
	}
	const signerTag = "_autoexec_signer_id"
	r.Spec.Tags = maps.Clone(r.Spec.Tags)
	delete(r.Spec.Tags, signerTag)
	if r.AllowAutoexec {
		if s.auth == nil || len(r.AutoexecGrantSig) == 0 || r.AutoexecSignerID == "" {
			return plan{}, protocol.ErrForbidden
		}
		if err := s.auth.VerifyAutoexecGrant(ctx, r.ManifestHash, r.AutoexecGrantSig, r.AutoexecSignerID); err != nil {
			return plan{}, fmt.Errorf("%w: autoexec grant: %w", protocol.ErrForbidden, err)
		}
		if r.Spec.Tags == nil {
			r.Spec.Tags = make(map[string]string)
		}
		r.Spec.Tags[signerTag] = r.AutoexecSignerID
	}
	if s.cas != nil {
		m, hashes, err := cas.ResolveManifest(ctx, s.cas, r.ManifestHash, r.Spec.Manifest)
		if err != nil {
			return plan{}, err
		}
		r.Spec.Manifest, r.Spec.CASHashes = m, hashes
	} else if r.Spec.Manifest != nil {
		if err := protocol.ValidateManifest(*r.Spec.Manifest); err != nil {
			return plan{}, err
		}
	}
	now := s.now()
	j := protocol.Job{
		JobID: rand.Text(), RenderSetID: r.RenderSetID, Name: r.Name, Mode: r.Mode, Engine: r.Engine,
		FidelityTier: r.FidelityTier, FinalizerProfile: r.FinalizerProfile, State: protocol.JobQueued, Priority: r.Priority,
		BlenderVersion: r.BlenderVersion, ManifestHash: r.ManifestHash, Spec: r.Spec, MinVRAMMB: r.MinVRAMMB,
		RequiresOSL: r.RequiresOSL, AffinityFingerprint: r.AffinityFingerprint, AllowAutoexec: r.AllowAutoexec,
		AutoexecGrantSig: r.AutoexecGrantSig, TotalFrames: 1, TotalSamples: r.Spec.Samples,
		CreatedBy: actor, CreatedAt: now, UpdatedAt: now, DegradeNotes: []string{},
	}
	if err := s.preflight(ctx, &j); err != nil {
		return plan{}, err
	}
	spec := j.Spec
	// Cap each materialized plan and avoid signed overflow on extreme frame ranges.
	const maxTasks = 1_000_000
	if j.Mode == protocol.JobModeAnimationPool {
		steps := (uint(spec.FrameEnd) - uint(spec.FrameStart)) / uint(spec.FrameStep)
		if steps >= maxTasks {
			return plan{}, protocol.ErrQuotaExceeded
		}
		j.TotalFrames = 1 + int(steps)
	}
	if j.Mode == protocol.JobModeStillClusterCycles && (spec.Samples-1)/spec.SliceSamples >= maxTasks {
		return plan{}, protocol.ErrQuotaExceeded
	}
	p := plan{job: j}
	if s.cas != nil {
		p.pins = spec.CASHashes
	} else {
		p.pins = []string{j.ManifestHash}
		seen := map[string]bool{j.ManifestHash: true}
		for _, hash := range spec.CASHashes {
			if !protocol.IsValidSHA256Hex(hash) {
				return plan{}, protocol.ErrInvalidRequest
			}
			if !seen[hash] {
				p.pins = append(p.pins, hash)
				seen[hash] = true
			}
		}
	}
	add := func(kind protocol.TaskKind, frame, start, count int) {
		t := newTask(j, kind, len(p.tasks), now)
		t.FrameNum, t.SampleStart, t.SampleCount = frame, start, count
		p.tasks = append(p.tasks, t)
	}
	if j.MinVRAMMB == 0 && s.scout(j) {
		add(protocol.TaskScoutFrame, spec.FrameStart, 0, 1)
	}
	if j.Mode == protocol.JobModeStillClusterCycles {
		for start := 0; start < spec.Samples; {
			n := min(spec.SliceSamples, spec.Samples-start)
			add(protocol.TaskRenderSampleRange, spec.FrameStart, start, n)
			start += n
		}
	} else {
		for i := 0; i < j.TotalFrames; i++ {
			add(protocol.TaskRenderFrame, spec.FrameStart+i*spec.FrameStep, 0, spec.Samples)
		}
	}
	return p, nil
}

func newTask(j protocol.Job, kind protocol.TaskKind, seq int, now time.Time) protocol.Task {
	return protocol.Task{TaskID: rand.Text(), JobID: j.JobID, Kind: kind, SeqIndex: seq,
		FrameNum: j.Spec.FrameStart, Seed: j.Spec.Seed, State: protocol.TaskQueued, MaxAttempts: 4, UpdatedAt: now}
}

func (s *Scheduler) persist(ctx context.Context, p plan) (protocol.Job, error) {
	if err := s.store.CreateJobWithTasksAndPins(ctx, p.job, p.tasks, p.pins); err != nil {
		return protocol.Job{}, err
	}
	s.signal()
	s.emit(p.job.JobID, "job_submitted", p.job.State)
	return p.job, nil
}

func (s *Scheduler) SubmitJob(ctx context.Context, r protocol.CreateJobRequest, actor string) (protocol.Job, error) {
	p, err := s.plan(ctx, r, actor)
	if err != nil {
		return protocol.Job{}, err
	}
	return s.persist(ctx, p)
}

func variant(base protocol.CreateJobRequest, v protocol.RenderSetVariant) protocol.CreateJobRequest {
	if v.Name != "" {
		base.Name = v.Name
	}
	spec := &base.Spec
	if v.SceneName != "" {
		spec.SceneName = v.SceneName
	}
	if v.CameraName != "" {
		spec.CameraName = v.CameraName
	}
	if v.ViewLayer != "" {
		spec.ViewLayer = v.ViewLayer
	}
	if v.FrameStart != 0 || v.FrameEnd != 0 {
		spec.FrameStart, spec.FrameEnd = v.FrameStart, v.FrameEnd
	}
	if v.FrameStep != 0 {
		spec.FrameStep = v.FrameStep
	}
	if v.Samples != 0 {
		spec.Samples = v.Samples
	}
	if v.ResolutionX != 0 {
		spec.ResolutionX = v.ResolutionX
	}
	if v.ResolutionY != 0 {
		spec.ResolutionY = v.ResolutionY
	}
	return base
}

// SubmitRenderSet treats each variant as one (scene, camera, layer) tuple.
// Validate the entire matrix before creating any rows. On storage failure the
// returned prefix identifies the children already committed by the Store.
func (s *Scheduler) SubmitRenderSet(ctx context.Context, r protocol.CreateRenderSetRequest, actor string) ([]protocol.Job, error) {
	if len(r.Variants) == 0 {
		return nil, protocol.ErrInvalidRequest
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	id := rand.Text()
	plans := make([]plan, len(r.Variants))
	for i, v := range r.Variants {
		child := variant(r.BaseJob, v)
		child.RenderSetID = id
		plans[i], err = s.plan(ctx, child, actor)
		if err != nil {
			return nil, fmt.Errorf("variant %d: %w", i, err)
		}
	}
	if err := s.store.CreateRenderSet(ctx, id, r.Name, raw, actor, s.now()); err != nil {
		return nil, err
	}
	jobs := make([]protocol.Job, 0, len(plans))
	for _, p := range plans {
		job, err := s.persist(ctx, p)
		if err != nil {
			return jobs, err
		}
		jobs = append(jobs, job)
	}
	return jobs, nil
}
