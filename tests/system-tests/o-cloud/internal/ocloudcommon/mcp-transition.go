package ocloudcommon

import (
	"fmt"
	"maps"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	provisioning "github.com/openshift-kni/oran-o2ims/api/provisioning/v1alpha1"
	configv1 "github.com/openshift/api/config/v1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clusterversion"
	. "github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/o-cloud/internal/ocloudinittools"
	"k8s.io/apimachinery/pkg/util/intstr"
)

type poolRollout struct {
	masterStarted bool
	masterDone    bool
	parallel      bool
	paused        map[string]bool
	updated       map[string]bool
}

// CI owns the manifests, capacity reservation and update. This observer never patches the request.
func observePoolTransition(ctx SpecContext, spoke *clients.Settings, baseline *poolSnapshot) {
	mode := OCloudConfig.MCPTransition
	Expect(mode).To(BeElementOf("add-pool", "scale", "hardware", "parallel-upgrade"))
	Expect(OCloudConfig.MCPTimeout).To(BeNumerically(">", 0))

	if mode == "parallel-upgrade" {
		version, err := clusterversion.Pull(spoke)
		Expect(err).NotTo(HaveOccurred())
		Expect(OCloudConfig.MNOUpgradeTargetVersion).NotTo(BeEmpty(), "specify the target version")
		Expect(version.Object.Status.Desired.Version).NotTo(Equal(OCloudConfig.MNOUpgradeTargetVersion))
	}

	target := waitForPoolChange(ctx, spoke, baseline, mode)

	if mode == "parallel-upgrade" {
		version, err := clusterversion.Pull(spoke)
		Expect(err).NotTo(HaveOccurred())
		Expect(version.Object.Status.Desired.Version).To(Equal(OCloudConfig.MNOUpgradeTargetVersion))
		Expect(version.Object.Status.History).NotTo(BeEmpty())

		latest := version.Object.Status.History[0]
		Expect(latest.Version).To(Equal(OCloudConfig.MNOUpgradeTargetVersion))
		Expect(latest.State).To(Equal(configv1.CompletedUpdate))
	}

	if mode == "scale" {
		restored := waitForPoolChange(ctx, spoke, target, "restore")
		Expect(maps.Equal(baseline.groups, restored.groups)).To(BeTrue(), "original groups were not restored")
	}
}

func waitForPoolChange(ctx SpecContext, spoke *clients.Settings, baseline *poolSnapshot, mode string) *poolSnapshot {
	By(fmt.Sprintf("Observing %s after request generation %d", mode, baseline.request.Generation))

	rollout := poolRollout{paused: map[string]bool{}, updated: map[string]bool{}}

	var result *poolSnapshot

	Eventually(func() (bool, error) {
		sample, err := readPoolSnapshot(spoke)
		if err != nil {
			return false, err
		}

		done, err := rollout.observe(baseline, sample, mode)
		if err != nil {
			return false, StopTrying("invalid " + mode + " transition").Wrap(err)
		}

		if !done {
			return false, nil
		}

		// A fulfilled request with unconverged pools is a failure, not an invitation to poll past it.
		if err := sample.validate(); err != nil {
			return false, StopTrying("invalid pool state at fulfillment").Wrap(err)
		}

		result = sample

		return true, nil
	}).WithContext(ctx).WithTimeout(OCloudConfig.MCPTimeout).WithPolling(10 * time.Second).Should(BeTrue())

	AddReportEntry(mode, fmt.Sprintf("generation %d, %d hosts, parallel workers observed: %t",
		result.request.Generation, len(result.groups), rollout.parallel))

	return result
}

func (rollout *poolRollout) observe(before, current *poolSnapshot, mode string) (bool, error) {
	request := current.request
	if request.UID != before.request.UID || request.DeletionTimestamp != nil {
		return false, fmt.Errorf("request was replaced or deleted")
	}

	if request.Generation == before.request.Generation {
		return false, nil
	}

	if request.Generation != before.request.Generation+1 {
		return false, fmt.Errorf("unexpected request generation")
	}

	if mode == "hardware" || mode == "parallel-upgrade" {
		if !maps.Equal(before.groups, current.groups) {
			return false, fmt.Errorf("rollout changed the topology")
		}

		if err := rollout.record(current); err != nil {
			return false, err
		}
	} else if err := verifyPoolDelta(before.groups, current.groups, mode); err != nil {
		return false, err
	}

	if request.Status.ObservedGeneration != request.Generation {
		return false, nil
	}

	phase := request.Status.ProvisioningStatus.ProvisioningPhase
	if phase == provisioning.StateFailed {
		return false, fmt.Errorf("request failed")
	}

	if phase != provisioning.StateFulfilled {
		return false, nil
	}

	for host := range before.groups {
		if current.groups[host] != "" && (current.node(host) == nil || before.node(host).UID != current.node(host).UID) {
			return false, fmt.Errorf("retained host %s changed identity", host)
		}
	}

	if mode == "hardware" {
		if err := verifyProfileChange(before, current); err != nil {
			return false, err
		}
	}

	if mode == "parallel-upgrade" && before.request.Spec.TemplateVersion == request.Spec.TemplateVersion &&
		before.request.Spec.TemplateName == request.Spec.TemplateName {
		return false, fmt.Errorf("upgrade did not select a target template")
	}

	if mode == "hardware" || mode == "parallel-upgrade" {
		return true, rollout.complete(poolSizes(before.groups), mode)
	}

	return true, nil
}

func verifyPoolDelta(before, after map[string]string, mode string) error {
	smaller, larger := before, after
	if mode == "restore" {
		smaller, larger = after, before
	}

	for host, group := range smaller {
		if larger[host] != group {
			return fmt.Errorf("unexpected change to existing host %s", host)
		}
	}

	oldSizes, newSizes := poolSizes(smaller), poolSizes(larger)
	if oldSizes["master"] != newSizes["master"] {
		return fmt.Errorf("control-plane size changed")
	}

	changed := 0

	for group, count := range newSizes {
		if count == oldSizes[group] {
			continue
		}

		changed++

		if mode == "add-pool" && oldSizes[group] != 0 {
			return fmt.Errorf("existing group %s changed", group)
		}

		if mode != "add-pool" && (oldSizes[group] == 0 || count != oldSizes[group]+1) {
			return fmt.Errorf("expected one host in each of two existing pools")
		}
	}

	if (mode == "add-pool" && changed != 1) || (mode != "add-pool" && changed != 2) {
		return fmt.Errorf("unexpected number of changed pools: %d", changed)
	}

	return nil
}

func (rollout *poolRollout) record(sample *poolSnapshot) error {
	counts := poolSizes(sample.groups)
	unavailable := map[string]int{}

	for name, group := range sample.groups {
		node := sample.node(name)
		if node == nil || !poolNodeReady(node) {
			unavailable[group]++
		}
	}

	active := 0

	for name, count := range counts {
		pool := sample.pools[name]
		if pool == nil {
			return fmt.Errorf("pool %s disappeared", name)
		}

		disrupted := max(unavailable[name], int(pool.Status.UnavailableMachineCount))
		if err := checkUnavailable(name, disrupted, count, pool.Spec.MaxUnavailable); err != nil {
			return err
		}

		if name == "master" {
			if pool.Spec.Paused {
				return fmt.Errorf("control-plane pool was paused")
			}

			continue
		}

		if pool.Spec.Paused && !rollout.masterDone {
			rollout.paused[name] = true
		}

		if disrupted > 0 {
			if !rollout.masterDone || unavailable["master"] > 0 || sample.pools["master"] == nil ||
				sample.pools["master"].Status.UnavailableMachineCount > 0 {
				return fmt.Errorf("worker %s disrupted before master convergence", name)
			}

			rollout.updated[name] = true
			active++
		}
	}

	master := sample.pools["master"]
	if unavailable["master"] > 0 || master.Status.UnavailableMachineCount > 0 {
		rollout.masterStarted = true
	}

	rollout.masterDone = rollout.masterStarted && unavailable["master"] == 0 &&
		poolConverged(master, counts["master"]) == nil
	rollout.parallel = rollout.parallel || active >= 2

	return nil
}

func (rollout *poolRollout) complete(counts map[string]int, mode string) error {
	if !rollout.masterDone {
		return fmt.Errorf("no complete control-plane transition observed")
	}

	for name := range counts {
		if name == "master" {
			continue
		}

		if !rollout.updated[name] {
			return fmt.Errorf("no disruption observed in %s", name)
		}

		if mode == "parallel-upgrade" && !rollout.paused[name] {
			return fmt.Errorf("no pause observed in %s", name)
		}
	}

	if mode == "parallel-upgrade" && !rollout.parallel {
		return fmt.Errorf("no overlapping worker updates observed")
	}

	return nil
}

func checkUnavailable(name string, disrupted, count int, setting *intstr.IntOrString) error {
	limit := 1

	if setting != nil {
		value, err := intstr.GetScaledValueFromIntOrPercent(setting, count, false)
		if err != nil {
			return fmt.Errorf("invalid maxUnavailable for %s: %w", name, err)
		}

		limit = max(1, value)
	}

	if disrupted > limit {
		return fmt.Errorf("pool %s has %d unavailable, limit %d", name, disrupted, limit)
	}

	return nil
}

func verifyProfileChange(before, current *poolSnapshot) error {
	oldProfiles, err := requestedProfiles(before.request.Spec.TemplateParameters.Raw)
	if err != nil {
		return err
	}

	profiles, err := requestedProfiles(current.request.Spec.TemplateParameters.Raw)
	if err != nil {
		return err
	}

	for group := range poolSizes(before.groups) {
		if profiles[group] == "" || profiles[group] == oldProfiles[group] {
			return fmt.Errorf("no profile change requested for %s", group)
		}
	}

	return nil
}
