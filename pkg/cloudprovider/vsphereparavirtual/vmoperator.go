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

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"

	vmop "k8s.io/cloud-provider-vsphere/pkg/cloudprovider/vsphereparavirtual/vmoperator"
	vmoptypes "k8s.io/cloud-provider-vsphere/pkg/cloudprovider/vsphereparavirtual/vmoperator/types"
)

// retryVMDiscovery retries selected transient API failures. Let the caller
// decide when to try again if the API server throttles us or requests a delay.
func retryVMDiscovery(ctx context.Context, lookup func(context.Context) error) error {
	var lastErr error
	err := wait.ExponentialBackoffWithContext(ctx, DiscoverNodeBackoff, func(ctx context.Context) (bool, error) {
		err := lookup(ctx)
		if err == nil {
			return true, nil
		}
		if apierrors.IsTooManyRequests(err) {
			return false, err
		}
		if seconds, _ := apierrors.SuggestsClientDelay(err); seconds > 0 {
			return false, err
		}
		if apierrors.IsInternalError(err) || apierrors.IsServiceUnavailable(err) ||
			apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) {
			lastErr = err
			return false, nil
		}
		return false, err
	})
	if err == wait.ErrWaitTimeout && lastErr != nil {
		return lastErr
	}
	return err
}

// discoverNodeByProviderID takes a ProviderID and returns a VirtualMachineInfo if one exists, or nil otherwise.
// VirtualMachine not found is not an error.
//
// NOTE: This performs a namespace-scoped List of all VMs followed by an
// in-memory BiosUUID scan because BiosUUID is a status field and the
// kube-apiserver does not support FieldSelector on status subresources.
// This is an inherent API limitation. Callers that have the node name should
// use discoverNodeByName instead to avoid this O(n) scan.
func discoverNodeByProviderID(ctx context.Context, providerID string, namespace string, vmClient vmop.Interface) (*vmoptypes.VirtualMachineInfo, error) {
	// Parse the UUID once; it is derived from the immutable providerID and
	// does not change between retry attempts.
	uuid := GetUUIDFromProviderID(providerID)

	var discoveredNode *vmoptypes.VirtualMachineInfo

	err := retryVMDiscovery(ctx, func(ctx context.Context) error {
		// GetByBiosUUID returns (nil, nil) for an empty UUID per its contract.
		vm, err := vmClient.VirtualMachines().GetByBiosUUID(ctx, namespace, uuid)
		if err != nil {
			return err
		}
		discoveredNode = vm
		return nil
	})

	return discoveredNode, err
}

// discoverNodeByName takes a node name and returns a VirtualMachineInfo if one exists, or nil otherwise.
// VirtualMachine not found is not an error.
func discoverNodeByName(ctx context.Context, name types.NodeName, namespace string, vmClient vmop.Interface) (*vmoptypes.VirtualMachineInfo, error) {
	var discoveredNode *vmoptypes.VirtualMachineInfo

	err := retryVMDiscovery(ctx, func(ctx context.Context) error {
		vm, err := vmClient.VirtualMachines().Get(ctx, namespace, string(name))
		if apierrors.IsNotFound(err) {
			return nil
		}
		if err != nil {
			return err
		}
		discoveredNode = vm
		return nil
	})

	return discoveredNode, err
}
