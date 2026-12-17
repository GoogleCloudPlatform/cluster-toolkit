// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package k8s

import (
	"cmp"
	"errors"
	"fmt"
	"hpc-toolkit/pkg/hardware"
	"hpc-toolkit/pkg/logging"
	"hpc-toolkit/pkg/orchestrator"
	"regexp"
	"slices"
	"strings"
)

// tpuSliceUnmatchedTypeRegex matches custom or future non-GCE TPU slice family names (such as tpu-custom-a,
// tpu-custom-b, ct0x-standard-4t) under ExplicitMode without matching unrelated substrings like "output-worker" or "ct-worker".
var tpuSliceUnmatchedTypeRegex = regexp.MustCompile(`^(?:tpu(?:[0-9]|-|$)|ct[0-9][a-z]+(?:-|$))`)

func isTPUSliceFamilyName(raw string) bool {
	norm := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(raw)), "_", "-")
	return norm != "" && tpuSliceUnmatchedTypeRegex.MatchString(norm)
}

func (c *Client) findSliceByName(name string) (SliceInfo, bool) {
	if c.Inventory == nil {
		return SliceInfo{}, false
	}
	for _, s := range c.Inventory.Slices {
		if s.Name == name {
			return s, true
		}
	}
	return SliceInfo{}, false
}

func (c *Client) findTargetSlices(nodeConstraint map[string]string) ([]SliceInfo, error) {
	names, err := parseAffinityValues(tpuSliceNameLabel, strings.TrimSpace(nodeConstraint[tpuSliceNameLabel]))
	if err != nil || len(names) == 0 {
		return nil, err
	}
	var found []SliceInfo
	for _, name := range names {
		if s, ok := c.findSliceByName(name); ok {
			found = append(found, s)
		}
	}
	return found, nil
}

func sliceCandidateMachineType(s SliceInfo, wantType string) string {
	if s.TPUType != "" && wantType != "" && !strings.EqualFold(wantType, s.TPUType) {
		return ""
	}
	if s.MachineType != "" {
		return s.MachineType
	}
	if s.ChipsPerNode > 0 {
		return defaultTPUHardwareResolver.InferTPUMachine(cmp.Or(s.TPUType, wantType), "", s.ChipsPerNode)
	}
	return ""
}

func (c *Client) resolveMachineFromNamedSlices(lower, wantType string, nodeConstraint map[string]string, isChipShorthand bool) string {
	slices, err := c.findTargetSlices(nodeConstraint)
	if err != nil || len(slices) == 0 {
		return ""
	}
	normalized := normalizeTPUShorthandForTopology(lower)
	for _, s := range slices {
		cand := sliceCandidateMachineType(s, wantType)
		if cand == "" {
			continue
		}
		if !isChipShorthand || IsCandidateCompatibleForComputeType(normalized, cand) {
			return cand
		}
	}
	return ""
}

func (c *Client) resolveShorthandFromNamedSlices(lower string, nodeConstraint map[string]string) string {
	fam, _, isChip, isFam := parseGCETPUChipShorthand(lower)
	if !isFam {
		return ""
	}
	return c.resolveMachineFromNamedSlices(lower, fam.canonical, nodeConstraint, isChip)
}

func (c *Client) resolveTargetSliceChips(nodeConstraint map[string]string) int {
	slices, err := c.findTargetSlices(nodeConstraint)
	if err != nil {
		return 0
	}
	for _, s := range slices {
		if s.ChipsPerNode > 0 {
			return s.ChipsPerNode
		}
	}
	return 0
}

func validateK8sTPUTopology(machineType, topology string) error {
	if !hardware.TopologyRegex.MatchString(topology) {
		return fmt.Errorf("provided topology has invalid format %q", topology)
	}
	mt := strings.ToLower(strings.TrimSpace(machineType))
	if topology == "1x1x1" && strings.HasPrefix(mt, "tpu7x") && defaultTPUHardwareResolver.ChipsPerNode(mt) == 1 {
		return nil
	}
	if defaultTPUHardwareResolver.IsTPUMachine(mt) {
		if err := hardware.ValidateHardwareRequest(mt, topology); err != nil {
			// Newer GCE TPU families not yet in config's static 2D/3D shape tables still pass TopologyRegex.
			if !strings.Contains(err.Error(), "topology family is unknown") {
				return err
			}
		}
	}
	return nil
}

func (c *Client) resolveK8sTPUChipsPerNode(machineType string, matchedPool PoolCapacity, hasPool bool, sliceChips int) int {
	if hasPool && matchedPool.TPUsPerNode > 0 {
		return matchedPool.TPUsPerNode
	}
	if sliceChips > 0 {
		return sliceChips
	}
	if chips, hasExplicit := parseStrictChipSuffix(machineType); hasExplicit {
		return chips
	}
	if c.Inventory != nil && c.Inventory.TPU != nil && c.Inventory.TPU.ChipsPerNode > 0 {
		wantType := defaultTPUHardwareResolver.NormalizeTPUType(machineType)
		if c.Inventory.TPU.TPUType == "" || wantType == "" || strings.EqualFold(c.Inventory.TPU.TPUType, wantType) {
			return c.Inventory.TPU.ChipsPerNode
		}
	}
	return resolveFallbackTPUChips(machineType)
}

func calculateK8sTPUNodesPerSlice(job *orchestrator.JobDefinition, chipsPerNode int) error {
	if job.Topology == "" {
		return fmt.Errorf("could not resolve TPU topology for the provided machine type: %q", job.MachineType)
	}
	nodes, err := hardware.CalculateAcceleratorNodes(job.MachineType, job.Topology, chipsPerNode)
	if err != nil {
		return fmt.Errorf("failed to calculate nodes from topology: %w", err)
	}
	if nodes <= 0 {
		return fmt.Errorf("invalid nodes_per_slice (%d) for topology %s", nodes, job.Topology)
	}
	job.NodesPerSlice = nodes
	logging.Info("Dynamically determined nodes_per_slice for %s: %d", job.Topology, job.NodesPerSlice)
	return nil
}

func (c *Client) validateSliceHardwareMatch(job *orchestrator.JobDefinition, sliceName string, s SliceInfo) error {
	if err := c.validateSliceTypeAndChipsMatch(job, sliceName, s); err != nil {
		return err
	}
	if job.Topology != "" && s.Topology != "" && !strings.EqualFold(job.Topology, s.Topology) {
		return fmt.Errorf("requested topology %q does not match slice %q topology %q", job.Topology, sliceName, s.Topology)
	}
	if job.Topology != "" && s.Topology == "" && s.NodesPerSlice > 0 {
		chips := cmp.Or(s.ChipsPerNode, defaultTPUHardwareResolver.ChipsPerNode(job.MachineType))
		if chips > 0 {
			nodes, err := hardware.CalculateAcceleratorNodes(job.MachineType, job.Topology, chips)
			if err != nil {
				return fmt.Errorf("requested topology %q is invalid for slice %q: %w", job.Topology, sliceName, err)
			}
			if nodes != s.NodesPerSlice {
				return fmt.Errorf("requested topology %q (%d nodes) does not match slice %q (%d nodes)", job.Topology, nodes, sliceName, s.NodesPerSlice)
			}
		}
	}
	return nil
}

func (c *Client) validateSliceTypeAndChipsMatch(job *orchestrator.JobDefinition, sliceName string, s SliceInfo) error {
	resolver := defaultTPUHardwareResolver
	sameMachine := s.MachineType != "" && strings.EqualFold(strings.TrimSpace(job.MachineType), strings.TrimSpace(s.MachineType))
	if !sameMachine && s.TPUType != "" {
		jobTPUType := ""
		if pool, ok := c.findK8sPoolForRequest(job.ComputeType, job.MachineType); ok && pool.IsTPU && pool.TPUType != "" {
			jobTPUType = pool.TPUType
		} else {
			jobTPUType = resolver.NormalizeTPUType(cmp.Or(strings.TrimSpace(job.MachineType), strings.TrimSpace(job.ComputeType)))
		}
		if jobTPUType != "" && !strings.EqualFold(jobTPUType, s.TPUType) {
			return fmt.Errorf("requested TPU type %q does not match slice %q type %q", jobTPUType, sliceName, s.TPUType)
		}
	}
	if wantChips := resolver.ChipsPerNode(job.MachineType); wantChips > 0 && s.ChipsPerNode > 0 && wantChips != s.ChipsPerNode {
		return fmt.Errorf("requested TPU host shape %q (%d chips/node) does not match slice %q (%d chips/node)", job.MachineType, wantChips, sliceName, s.ChipsPerNode)
	}
	return nil
}

func deriveSliceTopologyFromNodes(job *orchestrator.JobDefinition, s SliceInfo) string {
	if s.NodesPerSlice <= 0 {
		return ""
	}
	resolver := defaultTPUHardwareResolver
	chips := cmp.Or(s.ChipsPerNode, resolver.ChipsPerNode(job.MachineType))
	if chips <= 0 {
		return ""
	}
	familyTarget := cmp.Or(strings.TrimSpace(s.TPUType), resolver.NormalizeTPUType(cmp.Or(job.MachineType, job.ComputeType)))
	if resolver.IsTPUMachine(job.MachineType) {
		familyTarget = job.MachineType
	}
	topo, ok := hardware.DefaultTopologyForChips(familyTarget, s.NodesPerSlice*chips)
	if !ok {
		return ""
	}
	return topo
}

// resolveAndValidateTPUSlices validates target TPU slice constraints and populates topology/nodes from
// matching slices. On SchemeTPUSlice, standalone batch/v1 Indexed Jobs require an explicit READY slice
// (they cannot dynamically provision new slices), whereas JobSet workloads without a slice constraint
// provision fresh slices dynamically via JobSet slice-prefix and pod-template labels.
func (c *Client) resolveAndValidateTPUSlices(job *orchestrator.JobDefinition) (bool, error) {
	if err := validateSliceNameConstraintNotEmpty(job.NodeConstraint); err != nil {
		return false, err
	}
	isSliceScheme := c.labelScheme() == SchemeTPUSlice
	hasSlices := c.Inventory != nil && len(c.Inventory.Slices) > 0
	if !isSliceScheme && !hasSlices {
		return false, nil
	}
	rawSlice := strings.TrimSpace(job.NodeConstraint[tpuSliceNameLabel])
	names, err := parseAffinityValues(tpuSliceNameLabel, rawSlice)
	if err != nil {
		return false, err
	}
	if err := c.validateTPUSliceTargetCount(job, rawSlice, names, isSliceScheme); err != nil {
		return false, err
	}
	if len(names) == 0 {
		return false, nil
	}
	resolved, err := c.resolveNamedTPUSlices(names, isSliceScheme)
	if err != nil || len(resolved) == 0 {
		return false, err
	}
	return c.applyResolvedTargetSlices(job, resolved, isSliceScheme && !c.JobSetEnabled())
}

func (c *Client) validateTPUSliceTargetCount(job *orchestrator.JobDefinition, rawSlice string, names []string, isSliceScheme bool) error {
	tier3 := !c.JobSetEnabled()
	if len(names) == 0 {
		if isSliceScheme && tier3 {
			return fmt.Errorf("standalone batch/v1 Indexed Job without JobSet cannot dynamically provision a new TPU slice; target an existing READY slice via --node-constraint %s=<ready-slice-name>", tpuSliceNameLabel)
		}
		return nil
	}
	if tier3 && len(names) > 1 {
		return fmt.Errorf("standalone batch/v1 Indexed Job without JobSet cannot target multiple TPU slices (%q); specify a single existing READY slice via --node-constraint %s=<ready-slice-name>", rawSlice, tpuSliceNameLabel)
	}
	if isSliceScheme && !tier3 {
		if need := max(1, job.NumSlices); len(names) < need {
			return fmt.Errorf("--num-slices=%d requires at least %d distinct READY slices in --node-constraint %s (got %d: %s); omit --node-constraint %s to provision fresh slices dynamically",
				need, need, tpuSliceNameLabel, len(names), strings.Join(names, ", "), tpuSliceNameLabel)
		}
	}
	return nil
}

func (c *Client) resolveNamedTPUSlices(names []string, isSliceScheme bool) ([]SliceInfo, error) {
	tier3 := !c.JobSetEnabled()
	var resolved []SliceInfo
	for _, name := range names {
		s, found := c.findSliceByName(name)
		if !found {
			if isSliceScheme && c.Inventory != nil && (!c.Inventory.ExplicitMode || !c.Inventory.SliceInventoryUnavailable) {
				return nil, missingTPUSliceError(name, tier3, c.Inventory.SliceInventoryUnavailable)
			}
			if isSliceScheme && tier3 {
				logging.Info("JobSet is unavailable; targeting explicitly named TPU slice %q via standalone batch/v1 Indexed Job.", name)
			}
			continue
		}
		if err := validateNamedTPUSliceReady(name, s, isSliceScheme, tier3); err != nil {
			return nil, err
		}
		resolved = append(resolved, s)
	}
	return resolved, nil
}

func validateNamedTPUSliceReady(name string, s SliceInfo, isSliceScheme, tier3 bool) error {
	if s.Terminating {
		if tier3 {
			return notReadyTPUSliceError(name, "Terminating", true)
		}
		return fmt.Errorf("TPU slice %q is terminating and cannot accept new workloads; omit --node-constraint %s to provision a fresh slice or target a READY slice",
			name, tpuSliceNameLabel)
	}
	if isSliceScheme && !s.isSchedulable() {
		state := s.State
		if s.Ready && s.NodesLabeledKnown && !s.NodesLabeled {
			state = cmp.Or(s.NodesLabeledReason, "SliceNodesLabeled=False")
		}
		return notReadyTPUSliceError(name, state, tier3)
	}
	return nil
}

func missingTPUSliceError(sliceName string, tier3, sliceAPIDenied bool) error {
	note := ""
	if sliceAPIDenied {
		note = " (Slice objects could not be listed; only node-derived slices were checked)"
	}
	if tier3 {
		return fmt.Errorf("standalone batch/v1 Indexed Job without JobSet cannot dynamically provision TPU slice %q (not found in cluster inventory)%s; target an existing READY slice via --node-constraint %s=<ready-slice-name>",
			sliceName, note, tpuSliceNameLabel)
	}
	return fmt.Errorf("TPU slice %q does not exist%s; target an existing READY slice via --node-constraint %s=<ready-slice-name>", sliceName, note, tpuSliceNameLabel)
}

func notReadyTPUSliceError(sliceName, state string, tier3 bool) error {
	s := cmp.Or(state, "unknown")
	if tier3 {
		return fmt.Errorf("standalone batch/v1 Indexed Job without JobSet requires a READY TPU slice, but slice %q is not READY (state=%q); wait for it to become READY or target a READY slice via --node-constraint %s=<ready-slice-name>",
			sliceName, s, tpuSliceNameLabel)
	}
	return fmt.Errorf("TPU slice %q is not READY (state=%q); wait for it to become READY or target a READY slice via --node-constraint %s=<ready-slice-name>",
		sliceName, s, tpuSliceNameLabel)
}

func (c *Client) applyResolvedTargetSlices(job *orchestrator.JobDefinition, slices []SliceInfo, logTier3Reuse bool) (bool, error) {
	first := slices[0]
	if err := c.populateSliceTopology(job, first.Name, first); err != nil {
		return false, err
	}
	for _, s := range slices[1:] {
		if err := c.validateSliceHardwareMatch(job, s.Name, s); err != nil {
			return false, err
		}
		if first.NodesPerSlice > 0 && s.NodesPerSlice > 0 && s.NodesPerSlice != first.NodesPerSlice {
			return false, fmt.Errorf("target TPU slice %q (%d nodes) does not match slice %q (%d nodes)", s.Name, s.NodesPerSlice, first.Name, first.NodesPerSlice)
		}
	}
	if logTier3Reuse {
		logging.Info("JobSet is unavailable; reusing existing READY TPU slice %q (type=%s, topology=%s) via standalone batch/v1 Indexed Job.", first.Name, first.TPUType, first.Topology)
	}
	if first.NodesPerSlice > 0 && job.Topology != "" {
		job.NodesPerSlice = first.NodesPerSlice
		return true, nil
	}
	return false, nil
}

func (c *Client) populateSliceTopology(job *orchestrator.JobDefinition, sliceName string, s SliceInfo) error {
	if job.Topology == "" {
		if shorthandTopo, err := resolveShorthandTopologyIfPresent(job.ComputeType, job.MachineType); err != nil {
			return err
		} else if shorthandTopo != "" {
			job.Topology = shorthandTopo
		}
	}
	if job.Topology != "" {
		if err := validateK8sTPUTopology(job.MachineType, job.Topology); err != nil {
			return err
		}
	}
	if err := c.validateSliceHardwareMatch(job, sliceName, s); err != nil {
		return err
	}
	if job.Topology == "" {
		if s.Topology != "" {
			job.Topology = s.Topology
			logging.Info("Auto-discovered topology %q from TPU slice %q.", job.Topology, sliceName)
		} else if derived := deriveSliceTopologyFromNodes(job, s); derived != "" {
			job.Topology = derived
			logging.Info("Derived topology %q from TPU slice %q (%d nodes).", job.Topology, sliceName, s.NodesPerSlice)
		}
		if job.Topology != "" {
			return validateK8sTPUTopology(job.MachineType, job.Topology)
		}
	}
	return nil
}

func resolveShorthandTopologyIfPresent(computeType, machineType string) (string, error) {
	fam, chips, isChip, _ := parseGCETPUChipShorthand(computeType)
	if !isChip {
		return "", nil
	}
	return hardware.ResolveTopologyForChips(fam.canonical+"-"+chips, machineType)
}

func normalizeTPUShorthandForTopology(computeType string) string {
	if fam, chips, isChip, _ := parseGCETPUChipShorthand(computeType); isChip {
		return fam.canonical + "-" + chips
	}
	return strings.ToLower(strings.TrimSpace(computeType))
}

func (c *Client) resolveK8sTPUTopology(job *orchestrator.JobDefinition) (string, error) {
	topo, err := resolveShorthandTopologyIfPresent(job.ComputeType, job.MachineType)
	if err != nil {
		return "", err
	}
	if topo != "" {
		logging.Info("Auto-resolved topology %s for shorthand %s", topo, job.ComputeType)
		return topo, nil
	}
	if c.Inventory != nil && c.Inventory.ExplicitMode {
		return "", fmt.Errorf("--topology is required for TPU workloads because listing cluster nodes was denied (403 Forbidden; explicit mode)")
	}
	if c.labelScheme() == SchemeTPUSlice && c.JobSetEnabled() && !hasSliceNameConstraint(job.NodeConstraint) {
		return "", c.missingTPUSliceTopologyError(job)
	}
	if c.labelScheme() != SchemeTPUSlice && c.Inventory != nil && c.Inventory.TPU != nil && c.Inventory.TPU.Topology != "" {
		logging.Info("Auto-discovered topology %q from Kubernetes inventory.", c.Inventory.TPU.Topology)
		return c.Inventory.TPU.Topology, nil
	}
	return "", fmt.Errorf("--topology is required for TPU machine type %s", job.MachineType)
}

func (c *Client) missingTPUSliceTopologyError(job *orchestrator.JobDefinition) error {
	tpuType, clusterChips, hintChips, shapes, hasClusterInfo := c.resolveMissingTPUSliceContext(job)
	exampleSlice := c.readySliceConstraintHint(tpuType, hintChips, job.NumSlices)

	var b strings.Builder
	b.WriteString("--topology is required to provision a new slice.")
	if hasClusterInfo {
		if clusterChips > 0 {
			fmt.Fprintf(&b, " Cluster has %s nodes with %d chips each", tpuType, clusterChips)
		} else {
			fmt.Fprintf(&b, " Cluster has %s nodes", tpuType)
		}
		if len(shapes) > 0 {
			fmt.Fprintf(&b, "; shapes present: %s", strings.Join(shapes, ", "))
		}
		b.WriteByte('.')
	}
	reuseTarget := "an existing slice"
	if job.NumSlices > 1 {
		reuseTarget = "existing slices"
	}
	fmt.Fprintf(&b, " To reuse %s, pass --node-constraint %s=%s.", reuseTarget, tpuSliceNameLabel, exampleSlice)
	return errors.New(b.String())
}

func (c *Client) resolveMissingTPUSliceContext(job *orchestrator.JobDefinition) (tpuType string, clusterChips, hintChips int, shapes []string, hasClusterInfo bool) {
	rawReq := cmp.Or(strings.TrimSpace(job.MachineType), strings.TrimSpace(job.ComputeType))
	tpuType = defaultTPUHardwareResolver.NormalizeTPUType(rawReq)
	reqChips := defaultTPUHardwareResolver.ChipsPerNode(job.MachineType)
	var poolMachine string
	if pool, ok := c.findK8sPoolForRequest(job.ComputeType, job.MachineType); ok && pool.IsTPU {
		hasClusterInfo = true
		tpuType = cmp.Or(strings.TrimSpace(pool.TPUType), tpuType)
		poolMachine = strings.TrimSpace(pool.MachineType)
		clusterChips = cmp.Or(pool.TPUsPerNode, defaultTPUHardwareResolver.ChipsPerNode(poolMachine))
		shapes = pool.Topologies
	}
	wantChips := cmp.Or(clusterChips, reqChips)
	if c.matchesPrimaryInventoryTPU(tpuType, cmp.Or(poolMachine, job.MachineType, job.ComputeType)) &&
		(wantChips == 0 || c.Inventory.TPU.ChipsPerNode == 0 || wantChips == c.Inventory.TPU.ChipsPerNode) {
		hasClusterInfo = true
		inv := c.Inventory.TPU
		tpuType = cmp.Or(strings.TrimSpace(inv.TPUType), tpuType)
		if clusterChips == 0 && inv.ChipsPerNode > 0 {
			clusterChips = inv.ChipsPerNode
		}
		if len(shapes) == 0 && (poolMachine == "" || inv.MachineType == "" || strings.EqualFold(poolMachine, inv.MachineType)) {
			shapes = inv.Topologies
		}
	}
	return cmp.Or(tpuType, "TPU"), clusterChips, cmp.Or(clusterChips, reqChips), shapes, hasClusterInfo
}

func (c *Client) readySliceConstraintHint(tpuType string, chipsPerNode, numSlices int) string {
	needed := max(numSlices, 1)
	matched := c.readySliceHintNames(tpuType, chipsPerNode, needed)
	if len(matched) == needed {
		return strings.Join(matched, "|")
	}
	if needed == 1 {
		return "<slice-name>"
	}
	if needed > 2 {
		return fmt.Sprintf("<slice-1>|...|<slice-%d>", needed)
	}
	return "<slice-1>|<slice-2>"
}

func (c *Client) readySliceHintNames(tpuType string, chipsPerNode, limit int) []string {
	if c.Inventory == nil || limit <= 0 {
		return nil
	}
	if limit == 1 {
		for _, s := range c.Inventory.Slices {
			if sliceMatchesHintCandidate(s, tpuType, chipsPerNode) {
				return []string{s.Name}
			}
		}
		return nil
	}
	groups := make(map[string][]string)
	for _, s := range c.Inventory.Slices {
		if !sliceMatchesHintCandidate(s, tpuType, chipsPerNode) || (s.Topology == "" && s.NodesPerSlice == 0) {
			continue
		}
		key := fmt.Sprintf("%s|%d", strings.ToLower(s.Topology), s.NodesPerSlice)
		groups[key] = append(groups[key], s.Name)
		if len(groups[key]) == limit {
			return groups[key]
		}
	}
	return nil
}

func sliceMatchesHintCandidate(s SliceInfo, tpuType string, chipsPerNode int) bool {
	if !s.isSchedulable() || s.Name == "" {
		return false
	}
	if chipsPerNode > 0 && s.ChipsPerNode > 0 && s.ChipsPerNode != chipsPerNode {
		return false
	}
	return tpuType == "" || tpuType == "TPU" || s.TPUType == "" || strings.EqualFold(s.TPUType, tpuType)
}

func parseAffinityValues(k string, v string) ([]string, error) {
	if v == "" {
		return nil, nil
	}

	if k == GKETPUTopologyLabel && strings.Contains(v, "|") {
		return nil, fmt.Errorf("multiple topologies in node constraints are not supported for key %s: got %q. GKE Warden validation rejects templates targeting multiple topologies", k, v)
	}

	var values []string
	for _, val := range strings.Split(v, "|") {
		trimmed := strings.TrimSpace(val)
		if trimmed == "" {
			return nil, fmt.Errorf("invalid node constraint for key %s: empty element in %q", k, v)
		}
		if !slices.Contains(values, trimmed) {
			values = append(values, trimmed)
		}
	}

	return values, nil
}

const maxTPUSlicePrefixLen = 35

func hasSliceNameConstraint(nodeConstraint map[string]string) bool {
	return strings.TrimSpace(nodeConstraint[tpuSliceNameLabel]) != ""
}

func hasSliceNameConstraintKey(nodeConstraint map[string]string) bool {
	_, ok := nodeConstraint[tpuSliceNameLabel]
	return ok
}

func validateSliceNameConstraintNotEmpty(nodeConstraint map[string]string) error {
	if rawVal, hasKey := nodeConstraint[tpuSliceNameLabel]; hasKey && strings.TrimSpace(rawVal) == "" {
		return fmt.Errorf("invalid node constraint for key %s: value must not be empty", tpuSliceNameLabel)
	}
	return nil
}

// isDynamicTPUSliceWorkload reports whether job is a dynamically provisioned TPU JobSet on a
// SchemeTPUSlice cluster (non-Pathways, JobSet enabled, and no static slice-name constraint).
func (c *Client) isDynamicTPUSliceWorkload(job orchestrator.JobDefinition, isTPU bool) bool {
	return c.labelScheme() == SchemeTPUSlice &&
		isTPU &&
		!job.IsPathwaysJob &&
		!hasSliceNameConstraint(job.NodeConstraint) &&
		c.JobSetEnabled()
}

// validateDynamicTPUSliceWorkloadName enforces slice-provisioner's 35-character slice-prefix cap
// for dynamically provisioned TPU JobSets before image building or manifest rendering.
func (c *Client) validateDynamicTPUSliceWorkloadName(job orchestrator.JobDefinition, isTPU bool) error {
	if !c.isDynamicTPUSliceWorkload(job, isTPU) {
		return nil
	}
	prefix := strings.TrimSpace(job.WorkloadName)
	if len(prefix) > maxTPUSlicePrefixLen {
		return fmt.Errorf("workload name %q (%d chars) exceeds the %d-character limit for %s on tpu-slice JobSets; shorten --name",
			prefix, len(prefix), maxTPUSlicePrefixLen, tpuSlicePrefixLabel)
	}
	return nil
}

func (c *Client) matchesPrimaryInventoryTPU(jobType, machineType string) bool {
	if c.Inventory == nil || c.Inventory.TPU == nil {
		return false
	}
	reqMachine := strings.TrimSpace(machineType)
	if jobType == "" && reqMachine == "" {
		return true
	}
	invType := strings.TrimSpace(c.Inventory.TPU.TPUType)
	if invType != "" && strings.EqualFold(jobType, invType) {
		return true
	}
	invMachine := strings.TrimSpace(c.Inventory.TPU.MachineType)
	return invMachine != "" && strings.EqualFold(cmp.Or(reqMachine, strings.TrimSpace(jobType)), invMachine)
}
