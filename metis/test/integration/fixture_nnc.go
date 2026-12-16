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

// Subsystem: Kubernetes NodeNetworkConfig CRD operations and API server semantics.
//
// Scope & Architecture:
// This file owns the simulated Kubernetes API server environment for
// NodeNetworkConfig (NNC) custom resources. It manages client-go reaction rules,
// API server generation auto-increment semantics, and NNC spec/status queries.
// Any custom API server reactions or NNC object inspection helpers belong in
// this file.

package integration

import (
	"fmt"
	"strconv"
	"time"

	nncv1 "github.com/GoogleCloudPlatform/gke-networking-api/apis/nodenetworkconfig/v1"
	nncfake "github.com/GoogleCloudPlatform/gke-networking-api/client/nodenetworkconfig/clientset/versioned/fake"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgotesting "k8s.io/client-go/testing"
)

// customReactor stores a client-go reaction rule to prepend to the fake NNC
// clientset.
type customReactor struct {
	verb     string
	resource string
	reaction clientgotesting.ReactionFunc
}

// emulateAPIServerSemantics installs a lightweight reactor on the fake
// NodeNetworkConfig clientset to reproduce the apiserver behaviours the
// controllers depend on and the fake tracker does not implement:
//
//   - Bidirectional subresource isolation: /status writes preserve stored spec,
//     and non-status writes preserve stored status.
//   - Optimistic concurrency and existence checks: create returns AlreadyExists
//     if present; update/patch return NotFound if absent and Conflict (409) if
//     a non-empty incoming resourceVersion disagrees with the stored object.
//   - Metadata synthesis: resourceVersion bumps on every write, and generation
//     bumps only when a non-status write modifies spec.
//
// Writes go through the tracker rather than back through the clientset, because
// the clientset lock is held while a reactor runs.
func emulateAPIServerSemantics(c *nncfake.Clientset) {
	c.PrependReactor("*", "nodenetworkconfigs", func(action clientgotesting.Action) (bool, runtime.Object, error) {
		var (
			gvr    = action.GetResource()
			ns     = action.GetNamespace()
			verb   = action.GetVerb()
			subres = action.GetSubresource()
			before *nncv1.NodeNetworkConfig
			after  *nncv1.NodeNetworkConfig
		)

		switch verb {
		case "create", "update":
			objAct, ok := action.(interface{ GetObject() runtime.Object })
			if !ok {
				return false, nil, nil
			}
			obj, ok := objAct.GetObject().(*nncv1.NodeNetworkConfig)
			if !ok {
				return false, nil, nil
			}
			if existing, err := c.Tracker().Get(gvr, ns, obj.Name); err == nil {
				before, _ = existing.(*nncv1.NodeNetworkConfig)
			}
			if verb == "create" && before != nil {
				return true, nil, apierrors.NewAlreadyExists(gvr.GroupResource(), obj.Name)
			}
			if verb == "update" && before == nil {
				return true, nil, apierrors.NewNotFound(gvr.GroupResource(), obj.Name)
			}
			after = obj.DeepCopy()

		case "patch":
			patch, ok := action.(clientgotesting.PatchAction)
			if !ok {
				return false, nil, nil
			}
			existing, err := c.Tracker().Get(gvr, ns, patch.GetName())
			if err != nil {
				return true, nil, err
			}
			before, ok = existing.(*nncv1.NodeNetworkConfig)
			if !ok {
				return false, nil, nil
			}
			// Apply the patch on an isolated scratch tracker so c.Tracker()
			// emits a single watch event after RV/generation synthesis.
			scratch := nncfake.NewSimpleClientset(before.DeepCopy())
			handled, obj, err := clientgotesting.ObjectReaction(scratch.Tracker())(action)
			if !handled || err != nil {
				return handled, obj, err
			}
			patched, ok := obj.(*nncv1.NodeNetworkConfig)
			if !ok {
				return true, obj, nil
			}
			after = patched.DeepCopy()

		default:
			// Let client-go handle Get, List, Watch, Delete, etc.
			return false, nil, nil
		}

		if before != nil {
			if after.ResourceVersion != "" && after.ResourceVersion != before.ResourceVersion {
				return true, nil, apierrors.NewConflict(
					gvr.GroupResource(),
					before.Name,
					fmt.Errorf("resourceVersion %q does not match current %q", after.ResourceVersion, before.ResourceVersion),
				)
			}
			if subres == "status" {
				after.Spec = *before.Spec.DeepCopy()
			} else if subres == "" {
				after.Status = *before.Status.DeepCopy()
			}
		}

		// Metadata synthesis: resourceVersion changes on every write, and
		// generation increments only when a non-status write modifies spec.
		prevRV, prevGen := 0, int64(0)
		if before != nil {
			prevRV, _ = strconv.Atoi(before.ResourceVersion)
			prevGen = before.Generation
		}
		after.ResourceVersion = strconv.Itoa(prevRV + 1)

		if before == nil {
			after.Generation = 1
		} else if subres == "" && !apiequality.Semantic.DeepEqual(before.Spec, after.Spec) {
			after.Generation = prevGen + 1
		} else {
			after.Generation = prevGen
		}

		// Persist the synthesized object to the tracker.
		var err error
		if verb == "create" {
			err = c.Tracker().Create(gvr, after, ns)
		} else {
			err = c.Tracker().Update(gvr, after, ns)
		}
		if err != nil {
			return true, nil, err
		}
		return true, after, nil
	})
}

// NNC fetches the current NodeNetworkConfig object for this node from the fake
// clientset.
func (n *nodeHandle) NNC() *nncv1.NodeNetworkConfig {
	n.fixture.t.Helper()
	nnc, err := n.fixture.nncClient.NetworkingV1().NodeNetworkConfigs().Get(n.fixture.ctx, n.name, metav1.GetOptions{})
	if err != nil {
		n.fixture.t.Fatalf("failed to get NodeNetworkConfig for %s: %v", n.name, err)
	}
	return nnc
}

// StatusCIDRs extracts the CIDRs from NodeNetworkConfig.status.podCIDRs for
// the default network.
func StatusCIDRs(nnc *nncv1.NodeNetworkConfig) []string {
	var cidrs []string
	for _, pc := range nnc.Status.PodCIDRs {
		if pc.Network == defaultNetwork {
			cidrs = append(cidrs, pc.CIDR)
		}
	}
	return cidrs
}

// StatusReady checks if the NodeNetworkConfig has Condition Ready=True.
func StatusReady(nnc *nncv1.NodeNetworkConfig) bool {
	return apimeta.IsStatusConditionTrue(nnc.Status.Conditions, string(nncv1.NodeNetworkConfigConditionReady))
}

// SpecPods returns the requested pod capacity for the default network in NNC
// spec.
func SpecPods(nnc *nncv1.NodeNetworkConfig) int32 {
	for _, a := range nnc.Spec.Allocations {
		if a.Network == defaultNetwork {
			return a.Pods
		}
	}
	return 0
}

// SettledSpecPods polls until spec.allocations stops changing, then returns
// the settled value.
func (n *nodeHandle) SettledSpecPods() int32 {
	n.fixture.t.Helper()
	var last int32 = -1
	n.fixture.Eventually(fmt.Sprintf("spec.allocations settles on %s", n.name), func(a *Assert) {
		current := SpecPods(n.NNC())
		if a.Check(current == last && current > 0, "spec.allocations still changing: %d", current) {
			return
		}
		last = current
	})
	n.fixture.Consistently(fmt.Sprintf("spec.allocations stays at settled value on %s", n.name), 200*time.Millisecond, func(a *Assert) {
		a.Equal("spec.allocations", SpecPods(n.NNC()), last)
	})
	return last
}

// ReleasableCIDRs extracts CIDRs from NodeNetworkConfig.spec.releasableCIDRs
// for the default network.
func ReleasableCIDRs(nnc *nncv1.NodeNetworkConfig) []string {
	var cidrs []string
	for _, r := range nnc.Spec.ReleasableCIDRs {
		if r.Network == defaultNetwork {
			cidrs = append(cidrs, r.CIDR)
		}
	}
	return cidrs
}
// AddReleasableCIDR appends a CIDR to NodeNetworkConfig.spec.releasableCIDRs
// for this node.
func (n *nodeHandle) AddReleasableCIDR(cidr string) {
	n.fixture.t.Helper()
	nnc := n.NNC().DeepCopy()
	nnc.Spec.ReleasableCIDRs = append(nnc.Spec.ReleasableCIDRs, nncv1.PodCIDR{
		Network: defaultNetwork,
		CIDR:    cidr,
	})
	if _, err := n.fixture.nncClient.NetworkingV1().NodeNetworkConfigs().Update(n.fixture.ctx, nnc, metav1.UpdateOptions{}); err != nil {
		n.fixture.t.Fatalf("failed to add releasable CIDR %s on %s: %v", cidr, n.name, err)
	}
}

// SetAllocationsPods updates NodeNetworkConfig.spec.allocations for the
// default network on this node.
func (n *nodeHandle) SetAllocationsPods(pods int32) {
	n.fixture.t.Helper()
	nnc := n.NNC().DeepCopy()
	found := false
	for i, a := range nnc.Spec.Allocations {
		if a.Network == defaultNetwork {
			nnc.Spec.Allocations[i].Pods = pods
			found = true
			break
		}
	}
	if !found {
		nnc.Spec.Allocations = append(nnc.Spec.Allocations, nncv1.Allocation{
			Network: defaultNetwork,
			Pods:    pods,
		})
	}
	if _, err := n.fixture.nncClient.NetworkingV1().NodeNetworkConfigs().Update(n.fixture.ctx, nnc, metav1.UpdateOptions{}); err != nil {
		n.fixture.t.Fatalf("failed to set allocations pods to %d on %s: %v", pods, n.name, err)
	}
}

// NodeEvents returns the messages of the Events recorded against this node
// with the given reason.
func (n *nodeHandle) NodeEvents(reason string) []string {
	n.fixture.t.Helper()
	list, err := n.fixture.kubeClient.CoreV1().Events("").List(n.fixture.ctx, metav1.ListOptions{})
	if err != nil {
		n.fixture.t.Fatalf("failed to list events: %v", err)
	}
	var messages []string
	for _, ev := range list.Items {
		if ev.Reason == reason && ev.InvolvedObject.Kind == "Node" && ev.InvolvedObject.Name == n.name {
			messages = append(messages, ev.Message)
		}
	}
	return messages
}
