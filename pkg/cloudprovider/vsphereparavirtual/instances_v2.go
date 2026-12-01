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

package vsphereparavirtual

import (
	"context"
	"fmt"
	"strings"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	cloudprovider "k8s.io/cloud-provider"
	"k8s.io/klog/v2"

	vmop "k8s.io/cloud-provider-vsphere/pkg/cloudprovider/vsphereparavirtual/vmoperator"
	vmoptypes "k8s.io/cloud-provider-vsphere/pkg/cloudprovider/vsphereparavirtual/vmoperator/types"
)

type instancesV2 struct {
	vmClient        vmop.Interface
	namespace       string
	clusterIPFamily string
}

var _ cloudprovider.InstancesV2 = &instancesV2{}

// NewInstancesV2 takes the canonical family from ParseClusterIPFamily so the
// shared address builder applies the same filtering and ordering as V1.
func NewInstancesV2(clusterNS string, vmClient vmop.Interface, clusterIPFamily string) (cloudprovider.InstancesV2, error) {
	return &instancesV2{
		vmClient:        vmClient,
		namespace:       clusterNS,
		clusterIPFamily: clusterIPFamily,
	}, nil
}

// discoverVM looks up the VM by node name. A replacement VM can reuse that
// name, so discovery verifies the BIOS UUID against the node's provider ID
// when present. If the name lookup fails to identify the VM, discovery falls
// back to the provider ID when available.
func (i *instancesV2) discoverVM(ctx context.Context, node *v1.Node) (*vmoptypes.VirtualMachineInfo, error) {
	if node == nil {
		return nil, nil
	}

	providerID := node.Spec.ProviderID
	expectedUUID := GetUUIDFromProviderID(providerID)
	if providerID != "" && expectedUUID == "" {
		return nil, fmt.Errorf("provider ID %q for node %q has no BIOS UUID", providerID, node.Name)
	}

	var nameLookupErr error
	if node.Name != "" {
		vm, err := discoverNodeByName(ctx, types.NodeName(node.Name), i.namespace, i.vmClient)
		if err != nil {
			nameLookupErr = fmt.Errorf("lookup VM by node name %q: %w", node.Name, err)
		} else if vm != nil {
			if providerID == "" || strings.EqualFold(vm.BiosUUID, expectedUUID) {
				return vm, nil
			}
			if vm.BiosUUID == "" {
				nameLookupErr = fmt.Errorf("VM %q for node %q has no BIOS UUID to verify provider ID %q", vm.Name, node.Name, providerID)
			}
		}
	}

	if providerID == "" {
		return nil, nameLookupErr
	}

	vm, err := discoverNodeByProviderID(ctx, providerID, i.namespace, i.vmClient)
	if err != nil {
		return nil, fmt.Errorf("lookup VM by provider ID %q for node %q: %w", providerID, node.Name, err)
	}
	if vm != nil {
		return vm, nil
	}
	// VM Operator can publish a VM before its BIOS UUID is ready. A UUID miss
	// leaves the VM's identity uncertain after a failed GET or an empty VM UUID.
	return nil, nameLookupErr
}

// InstanceExists returns an error when discovery cannot establish whether the
// VM exists, because the lifecycle controller can delete a non-ready Node on
// a false result with no error.
func (i *instancesV2) InstanceExists(ctx context.Context, node *v1.Node) (bool, error) {
	if node == nil {
		return false, nil
	}
	klog.V(4).Infof("instancesV2.InstanceExists() called for node %s", node.Name)

	vm, err := i.discoverVM(ctx, node)
	if err != nil {
		klog.Errorf("instancesV2.InstanceExists() error discovering VM for node %s: %v", node.Name, err)
		return false, err
	}
	return vm != nil, nil
}

// InstanceShutdown reports powered-off VMs separately from deleted VMs so the
// lifecycle controller can taint the Node and retain it while the VM is off.
func (i *instancesV2) InstanceShutdown(ctx context.Context, node *v1.Node) (bool, error) {
	if node == nil {
		return false, cloudprovider.InstanceNotFound
	}
	klog.V(4).Infof("instancesV2.InstanceShutdown() called for node %s", node.Name)

	vm, err := i.discoverVM(ctx, node)
	if err != nil {
		klog.Errorf("instancesV2.InstanceShutdown() error discovering VM for node %s: %v", node.Name, err)
		return false, err
	}
	if vm == nil {
		klog.V(4).Infof("instancesV2.InstanceShutdown() InstanceNotFound for node %s", node.Name)
		return false, cloudprovider.InstanceNotFound
	}
	return vm.PowerState == powerStateOff, nil
}

// InstanceMetadata lets Kubernetes register the Node using provider ID,
// addresses and topology from the same VM. The node controller also uses
// this metadata to refresh addresses during periodic status updates.
func (i *instancesV2) InstanceMetadata(ctx context.Context, node *v1.Node) (*cloudprovider.InstanceMetadata, error) {
	if node == nil {
		return nil, cloudprovider.InstanceNotFound
	}
	klog.V(4).Infof("instancesV2.InstanceMetadata() called for node %s", node.Name)

	vm, err := i.discoverVM(ctx, node)
	if err != nil {
		klog.Errorf("instancesV2.InstanceMetadata() error discovering VM for node %s: %v", node.Name, err)
		return nil, err
	}
	if vm == nil {
		klog.V(4).Infof("instancesV2.InstanceMetadata() InstanceNotFound for node %s", node.Name)
		return nil, cloudprovider.InstanceNotFound
	}

	// Kubernetes needs a provider ID before it can remove the initialization taint.
	if vm.BiosUUID == "" {
		return nil, errBiosUUIDEmpty
	}

	addresses := createNodeAddresses(vm, i.clusterIPFamily)

	var zone, region string
	if vm.Labels != nil {
		if val, ok := vm.Labels["topology.kubernetes.io/zone"]; ok {
			zone = val
		}
		if val, ok := vm.Labels["topology.kubernetes.io/region"]; ok {
			region = val
		}
	}

	metadata := &cloudprovider.InstanceMetadata{
		ProviderID:    providerPrefix + vm.BiosUUID,
		NodeAddresses: addresses,
		Zone:          zone,
		Region:        region,
	}

	return metadata, nil
}
