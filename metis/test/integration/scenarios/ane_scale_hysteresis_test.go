/*
Copyright 2026 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package scenarios

import (
	"fmt"
	"testing"
	"time"

	computepreview "google.golang.org/api/compute/v1.preview"
	"k8s.io/cloud-provider-gcp/pkg/controller/dynamicpodip"
	"k8s.io/metis/pkg/daemon"
	"k8s.io/metis/pkg/store"
	"k8s.io/metis/test/integration"
)

// aneTracker counts GCE AliasNetworkEndpoint creates and deletes observed
// across polling ticks by tracking the set of unique ANE resource names.
// Because each newly created ANE receives a distinct resource name and any
// daemon-driven delete requires at least one full drain+expire cycle, polling
// at EventuallyTick (50ms) captures every delete->recreate churn event.
type aneTracker struct {
	active  map[string]struct{}
	creates int
	deletes int
}

func newANETracker() *aneTracker {
	return &aneTracker{
		active: map[string]struct{}{},
	}
}

func (tr *aneTracker) observe(anes []*computepreview.AliasNetworkEndpoint) {
	curr := map[string]struct{}{}
	for _, ep := range anes {
		curr[ep.Name] = struct{}{}
		if _, exists := tr.active[ep.Name]; !exists {
			tr.creates++
		}
	}
	for name := range tr.active {
		if _, exists := curr[name]; !exists {
			tr.deletes++
		}
	}
	tr.active = curr
}

func aneNames(anes []*computepreview.AliasNetworkEndpoint) []string {
	names := make([]string, 0, len(anes))
	for _, ep := range anes {
		names = append(names, ep.Name)
	}
	return names
}

func newANEHysteresisFixture(t *testing.T) *integration.Fixture {
	t.Helper()
	return integration.NewFixture(
		t,
		integration.WithBackend(dynamicpodip.BackendTypeANE),
		integration.WithDaemonConfig(func(cfg *daemon.Config) {
			cfg.MonitorInterval = 50 * time.Millisecond
			cfg.SustainedLowUtilizationDuration = 200 * time.Millisecond
			cfg.DrainingExpiration = 200 * time.Millisecond
			cfg.LowUtilizationThreshold = 0.50
			cfg.TargetUtilizationAfterScaleUp = 0.75
		}),
	)
}

// TestScaleHysteresis_ANE_NoSteadyStateChurn verifies scale-up <-> scale-down
// hysteresis on the ANE backend so that prefetching and low-utilization
// draining cannot enter an infinite create -> drain -> release -> recreate
// oscillation loop.
//
// Compressed daemon timers (SustainedLowUtilizationDuration=200ms,
// DrainingExpiration=200ms) collapse the production 13h drain+expire cycle into
// ~400ms so multiple full cycles run in seconds.
func TestScaleHysteresis_ANE_NoSteadyStateChurn(t *testing.T) {
	t.Run("SteadyLowPodCount_NoChurn", func(t *testing.T) {
		f := newANEHysteresisFixture(t)
		tracker := newANETracker()

		// Steady low pod count inside the initial /28: 5 active pods plus 3
		// reserved IPs yields usedIPs = 8.
		for i := 1; i <= 5; i++ {
			_, cidr := f.AllocatePod(fmt.Sprintf("pod-steady-%d", i))
			if cidr != integration.InitialPodCIDR {
				t.Fatalf("pod-steady-%d allocated from %s, want %s", i, cidr, integration.InitialPodCIDR)
			}
		}

		// Initial convergence: allow bootstrap status sync and any initial
		// prefetch scale-up to settle before measuring steady-state churn.
		f.Eventually("initial NNC status and capacity converge", func(a *integration.Assert) {
			nnc := f.NNC()
			anes := f.GCEANEs()
			cidrs := f.GCECIDRs()
			tracker.observe(anes)

			specPods := integration.SpecPods(nnc)
			a.True("NNC Ready condition", integration.StatusReady(nnc))
			a.True("NNC spec allocations populated", specPods > 0)
			a.Equal("store total matches spec pods", f.Usage().Total, int(specPods))
			a.EqualSets("NNC status CIDRs match GCE CIDRs", integration.StatusCIDRs(nnc), cidrs)
			a.Equal("NNC releasableCIDRs empty", len(integration.ReleasableCIDRs(nnc)), 0)
			for _, cidr := range cidrs {
				a.Equal("DB block state "+cidr, f.BlockState(cidr), store.StateReady)
			}
		})

		// Snapshot converged state and hold steady across 3+ full drain/expire
		// cycles (~1.5s vs ~400ms per cycle) to confirm zero ANE churn.
		snapCreates := tracker.creates
		snapDeletes := tracker.deletes
		snapGen := f.NNC().Generation
		snapANEs := aneNames(f.GCEANEs())

		f.Consistently("steady low pod count has zero ANE churn across 3+ drain/expire cycles", 1500*time.Millisecond, func(a *integration.Assert) {
			nnc := f.NNC()
			anes := f.GCEANEs()
			cidrs := f.GCECIDRs()
			tracker.observe(anes)

			a.Equal("new GCE ANE creates", tracker.creates-snapCreates, 0)
			a.Equal("new GCE ANE deletes", tracker.deletes-snapDeletes, 0)
			a.Equal("NNC generation", nnc.Generation, snapGen)
			a.EqualSets("GCE ANE set unchanged", aneNames(anes), snapANEs)
			a.Equal("NNC releasableCIDRs empty", len(integration.ReleasableCIDRs(nnc)), 0)
			for _, cidr := range cidrs {
				a.Equal("DB block state "+cidr, f.BlockState(cidr), store.StateReady)
			}
		})
	})

	t.Run("ScaleUpThenScaleDown_ConvergesWithoutOscillation", func(t *testing.T) {
		f := newANEHysteresisFixture(t)
		tracker := newANETracker()

		// Burst past the initial /28 (13 usable IPs) to 20 pods so the daemon
		// attaches /32 ANEs and prefetches headroom (ceil(23 / 0.75) = 31).
		const burstPods = 20
		const retainedPods = 4
		const minBurstCapacity = 31

		for i := 1; i <= burstPods; i++ {
			_, cidr := f.AllocatePod(fmt.Sprintf("pod-burst-%d", i))
			if i <= retainedPods && cidr != integration.InitialPodCIDR {
				t.Fatalf("pod-burst-%d allocated from %s, want %s", i, cidr, integration.InitialPodCIDR)
			}
		}

		// Wait for burst scale-up and prefetching to finish so idle /32 ANEs
		// exist alongside occupied /32 ANEs before scaling down.
		f.Eventually("burst ANE scale-up and prefetch converge", func(a *integration.Assert) {
			nnc := f.NNC()
			anes := f.GCEANEs()
			tracker.observe(anes)

			specPods := integration.SpecPods(nnc)
			a.True("NNC Ready condition", integration.StatusReady(nnc))
			a.True("GCE has attached ANEs", len(anes) > 0)
			a.True("NNC spec pods prefetched for burst", specPods >= minBurstCapacity)
			a.Equal("store total matches spec pods", f.Usage().Total, int(specPods))
			a.EqualSets("NNC status CIDRs match GCE CIDRs", integration.StatusCIDRs(nnc), f.GCECIDRs())
			a.Equal("NNC releasableCIDRs empty", len(integration.ReleasableCIDRs(nnc)), 0)
		})

		peakANEs := len(f.GCEANEs())
		deletesBeforeScaleDown := tracker.deletes

		// Scale down to 4 retained pods on the initial /28 (usedIPs = 7, which
		// stays strictly below 50% utilization and avoids the int(0.50*17)==8
		// rounding boundary covered by TestScaleDown_ANE_RoundingBoundary).
		for i := retainedPods + 1; i <= burstPods; i++ {
			f.DeletePod(fmt.Sprintf("pod-burst-%d", i))
		}

		// Wait for excess /32 ANEs to drain, expire, release from GCE, prune
		// from Spec.ReleasableCIDRs, and reach a quiet equilibrium lasting more
		// than one full drain+expire cycle with all remaining blocks Ready.
		const settleWindow = 600 * time.Millisecond
		lastChange := time.Now()
		lastCreates := tracker.creates
		lastDeletes := tracker.deletes
		lastGen := f.NNC().Generation

		f.Eventually("excess ANEs drain, release, and settle at equilibrium", func(a *integration.Assert) {
			nnc := f.NNC()
			anes := f.GCEANEs()
			cidrs := f.GCECIDRs()
			tracker.observe(anes)

			allReady := true
			for _, cidr := range cidrs {
				if !a.Equal("DB block state "+cidr, f.BlockState(cidr), store.StateReady) {
					allReady = false
				}
			}

			if !allReady || tracker.creates != lastCreates || tracker.deletes != lastDeletes || nnc.Generation != lastGen {
				lastCreates = tracker.creates
				lastDeletes = tracker.deletes
				lastGen = nnc.Generation
				lastChange = time.Now()
			}

			a.True("excess ANEs deleted from GCE", tracker.deletes > deletesBeforeScaleDown)
			a.True("active GCE ANEs reduced below peak", len(anes) < peakANEs)
			a.Equal("NNC releasableCIDRs pruned", len(integration.ReleasableCIDRs(nnc)), 0)
			a.True("NNC Ready condition", integration.StatusReady(nnc))
			a.EqualSets("NNC status CIDRs match GCE CIDRs", integration.StatusCIDRs(nnc), cidrs)
			a.Equal("store total matches spec pods", f.Usage().Total, int(integration.SpecPods(nnc)))
			a.Check(
				time.Since(lastChange) >= settleWindow,
				"equilibrium still changing (creates=%d deletes=%d gen=%d anes=%d)",
				tracker.creates, tracker.deletes, nnc.Generation, len(anes),
			)
		})

		// Hold steady across 2+ more full drain/expire cycles (~1s) and assert
		// zero additional ANE creates, zero additional deletes, and stable
		// NNC.Generation.
		snapCreates := tracker.creates
		snapDeletes := tracker.deletes
		snapGen := f.NNC().Generation
		snapANEs := aneNames(f.GCEANEs())

		f.Consistently("post-scale-down equilibrium holds without oscillation across 2+ drain/expire cycles", 1*time.Second, func(a *integration.Assert) {
			nnc := f.NNC()
			anes := f.GCEANEs()
			cidrs := f.GCECIDRs()
			tracker.observe(anes)

			a.Equal("additional GCE ANE creates", tracker.creates-snapCreates, 0)
			a.Equal("additional GCE ANE deletes", tracker.deletes-snapDeletes, 0)
			a.Equal("NNC generation", nnc.Generation, snapGen)
			a.EqualSets("GCE ANE set unchanged", aneNames(anes), snapANEs)
			a.Equal("NNC releasableCIDRs empty", len(integration.ReleasableCIDRs(nnc)), 0)
			for _, cidr := range cidrs {
				a.Equal("DB block state "+cidr, f.BlockState(cidr), store.StateReady)
			}
		})
	})
}
