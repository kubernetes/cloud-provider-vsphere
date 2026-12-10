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
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	vmopv1 "github.com/vmware-tanzu/vm-operator/api/v1alpha2"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clientgotesting "k8s.io/client-go/testing"
	cloudprovider "k8s.io/cloud-provider"

	adapterv2 "k8s.io/cloud-provider-vsphere/pkg/cloudprovider/vsphereparavirtual/vmoperator/adapter/v1alpha2"
	fakev2 "k8s.io/cloud-provider-vsphere/pkg/cloudprovider/vsphereparavirtual/vmoperator/adapter/v1alpha2/fake"
	clientv2 "k8s.io/cloud-provider-vsphere/pkg/cloudprovider/vsphereparavirtual/vmoperator/provider/v1alpha2"
)

func initTestV2(vms []*vmopv1.VirtualMachine, ipFamily string) (*instancesV2, *dynamicfake.FakeDynamicClient, error) {
	scheme := runtime.NewScheme()
	_ = vmopv1.AddToScheme(scheme)
	fc := dynamicfake.NewSimpleDynamicClient(scheme)
	vmopAdapter := adapterv2.NewWithFakeClient(clientv2.NewWithDynamicClient(fc))
	if ipFamily == "" {
		ipFamily = ClusterIPFamilyIPv4
	}
	instV2 := &instancesV2{
		vmClient:        vmopAdapter,
		namespace:       testClusterNameSpace,
		clusterIPFamily: ipFamily,
	}

	for _, vm := range vms {
		if vm == nil {
			continue
		}
		obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(vm)
		if err != nil {
			return nil, nil, err
		}
		obj["apiVersion"] = clientv2.VirtualMachineGVR.Group + "/" + clientv2.VirtualMachineGVR.Version
		obj["kind"] = "VirtualMachine"
		_, err = fc.Resource(clientv2.VirtualMachineGVR).Namespace(vm.Namespace).Create(
			context.TODO(), &unstructured.Unstructured{Object: obj}, metav1.CreateOptions{})
		if err != nil {
			return nil, nil, err
		}
	}

	return instV2, fc, nil
}

func createTestVMWithTopology(name, namespace, biosUUID, zone, region string, powerState vmopv1.VirtualMachinePowerState) *vmopv1.VirtualMachine {
	vm := createTestVMWithVMIPAndHost(name, namespace, biosUUID)
	if vm.Labels == nil {
		vm.Labels = make(map[string]string)
	}
	if zone != "" {
		vm.Labels["topology.kubernetes.io/zone"] = zone
	}
	if region != "" {
		vm.Labels["topology.kubernetes.io/region"] = region
	}
	vm.Status.PowerState = powerState
	return vm
}

func TestNewInstancesV2(t *testing.T) {
	fakeAdapter, _ := fakev2.NewAdapter()
	instV2, err := NewInstancesV2(testClusterNameSpace, fakeAdapter, ClusterIPFamilyIPv4)
	require.NoError(t, err)
	require.NotNil(t, instV2)

	var _ cloudprovider.InstancesV2 = instV2
}

func TestInstanceDiscoveryRetries(t *testing.T) {
	vm := createTestVM("node-1", testClusterNameSpace, testVMUUID)
	node := &v1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: vm.Name},
		Spec:       v1.NodeSpec{ProviderID: testProviderID},
	}
	for _, tc := range []struct {
		name    string
		err     error
		retries bool
	}{
		{name: "throttled", err: apierrors.NewTooManyRequests("throttled", 0)},
		{name: "forbidden", err: apierrors.NewForbidden(clientv2.VirtualMachineGVR.GroupResource(), vm.Name, errors.New("denied"))},
		{name: "unauthorized", err: apierrors.NewUnauthorized("unauthorized")},
		{name: "canceled", err: context.Canceled},
		{name: "server requested delay", err: apierrors.NewServerTimeout(clientv2.VirtualMachineGVR.GroupResource(), "read", 1)},
		{name: "internal error", err: apierrors.NewInternalError(errors.New("temporary error")), retries: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, verb := range []string{"list", "get"} {
				t.Run(verb, func(t *testing.T) {
					instV2, fc, err := initTestV2([]*vmopv1.VirtualMachine{vm}, "")
					require.NoError(t, err)
					instV1, err := NewInstances(testClusterNameSpace, instV2.vmClient, ClusterIPFamilyIPv4)
					require.NoError(t, err)
					attempts := 0
					fc.ClearActions()
					fc.PrependReactor(verb, "virtualmachines", func(clientgotesting.Action) (bool, runtime.Object, error) {
						attempts++
						if tc.retries && attempts > 1 {
							return false, nil, nil
						}
						return true, nil, tc.err
					})

					var exists bool
					if verb == "list" {
						exists, err = instV1.InstanceExistsByProviderID(t.Context(), node.Spec.ProviderID)
					} else {
						exists, err = instV2.InstanceExists(t.Context(), node)
					}
					if tc.retries {
						assert.NoError(t, err)
						assert.True(t, exists)
						assert.Len(t, fc.Actions(), 2)
					} else {
						assert.ErrorIs(t, err, tc.err)
						assert.False(t, exists)
						assert.Len(t, fc.Actions(), 1)
					}
				})
			}
		})
	}
}

func TestInstancesV2_InstanceExists(t *testing.T) {
	ctx := context.Background()

	t.Run("O(1) fast-path by node.Name", func(t *testing.T) {
		vm := createTestVM("node-1", testClusterNameSpace, testVMUUID)
		inst, _, err := initTestV2([]*vmopv1.VirtualMachine{vm}, "")
		require.NoError(t, err)

		node := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-1",
			},
		}

		exists, err := inst.InstanceExists(ctx, node)
		assert.NoError(t, err)
		assert.True(t, exists)
	})

	t.Run("matching provider ID uses only a name GET", func(t *testing.T) {
		vm := createTestVM("node-1", testClusterNameSpace, testVMUUID)
		inst, fc, err := initTestV2([]*vmopv1.VirtualMachine{vm}, "")
		require.NoError(t, err)
		fc.ClearActions()

		node := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-1",
			},
			Spec: v1.NodeSpec{
				ProviderID: providerPrefix + testVMUUID,
			},
		}

		exists, err := inst.InstanceExists(ctx, node)
		assert.NoError(t, err)
		assert.True(t, exists)
		assert.Equal(t, []clientgotesting.Action{
			clientgotesting.NewGetAction(clientv2.VirtualMachineGVR, testClusterNameSpace, node.Name),
		}, fc.Actions())
	})

	t.Run("Fallback by ProviderID when node.Name does not match VM name (hostname override)", func(t *testing.T) {
		vm := createTestVM("vm-actual", testClusterNameSpace, strings.ToUpper(testVMUUID))
		inst, _, err := initTestV2([]*vmopv1.VirtualMachine{vm}, "")
		require.NoError(t, err)

		node := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "custom-hostname-override",
			},
			Spec: v1.NodeSpec{
				ProviderID: providerPrefix + testVMUUID,
			},
		}

		exists, err := inst.InstanceExists(ctx, node)
		assert.NoError(t, err)
		assert.True(t, exists, "should find VM via ProviderID fallback scan")
	})

	t.Run("Fallback when node.Name resolves to a VM with mismatching UUID", func(t *testing.T) {
		// A replacement can reuse the node name while the provider ID still
		// identifies a different VM.
		vm1 := createTestVM("node-1", testClusterNameSpace, "uuid-wrong")
		vm2 := createTestVM("node-2", testClusterNameSpace, testVMUUID)
		inst, fc, err := initTestV2([]*vmopv1.VirtualMachine{vm1, vm2}, "")
		require.NoError(t, err)
		fc.ClearActions()

		node := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-1",
			},
			Spec: v1.NodeSpec{
				ProviderID: providerPrefix + testVMUUID,
			},
		}

		vm, err := inst.discoverVM(ctx, node)
		require.NoError(t, err)
		require.NotNil(t, vm)
		assert.Equal(t, vm2.Name, vm.Name)
		assert.Equal(t, []clientgotesting.Action{
			clientgotesting.NewGetAction(clientv2.VirtualMachineGVR, testClusterNameSpace, node.Name),
			clientgotesting.NewListAction(clientv2.VirtualMachineGVR, clientv2.VirtualMachineGVR.GroupVersion().WithKind("VirtualMachine"), testClusterNameSpace, metav1.ListOptions{}),
		}, fc.Actions())
	})

	t.Run("returns name GET error without listing VMs", func(t *testing.T) {
		getErr := errors.New("VM lookup by name failed")
		vm := createTestVM("vm-actual", testClusterNameSpace, testVMUUID)
		inst, fc, err := initTestV2([]*vmopv1.VirtualMachine{vm}, "")
		require.NoError(t, err)
		fc.PrependReactor("get", "virtualmachines", func(clientgotesting.Action) (bool, runtime.Object, error) {
			return true, nil, getErr
		})
		node := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
			Spec:       v1.NodeSpec{ProviderID: testProviderID},
		}

		exists, err := inst.InstanceExists(ctx, node)
		assert.ErrorIs(t, err, getErr)
		assert.False(t, exists)
		for _, action := range fc.Actions() {
			assert.NotEqual(t, "list", action.GetVerb())
		}
	})

	t.Run("missing BIOS UUID leaves VM identity unverified", func(t *testing.T) {
		vm := createTestVM("node-1", testClusterNameSpace, "")
		inst, _, err := initTestV2([]*vmopv1.VirtualMachine{vm}, "")
		require.NoError(t, err)
		node := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: vm.Name},
			Spec:       v1.NodeSpec{ProviderID: testProviderID},
		}

		exists, err := inst.InstanceExists(ctx, node)
		assert.ErrorContains(t, err, "has no BIOS UUID")
		assert.False(t, exists)
	})

	t.Run("provider ID without a UUID leaves VM identity unverified", func(t *testing.T) {
		inst, fc, err := initTestV2(nil, "")
		require.NoError(t, err)
		node := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "node-1"},
			Spec:       v1.NodeSpec{ProviderID: providerPrefix},
		}

		exists, err := inst.InstanceExists(ctx, node)
		assert.ErrorContains(t, err, "has no BIOS UUID")
		assert.False(t, exists)
		assert.Empty(t, fc.Actions())
	})

	t.Run("VM cleanly not found", func(t *testing.T) {
		inst, _, err := initTestV2(nil, "")
		require.NoError(t, err)

		node := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "non-existent-node",
			},
			Spec: v1.NodeSpec{
				ProviderID: providerPrefix + "non-existent-uuid",
			},
		}

		exists, err := inst.InstanceExists(ctx, node)
		assert.NoError(t, err)
		assert.False(t, exists, "should return (false, nil) when VM is confirmed not found")
	})

	t.Run("VM not found and providerID empty", func(t *testing.T) {
		inst, _, err := initTestV2(nil, "")
		require.NoError(t, err)

		node := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "non-existent-node",
			},
		}

		exists, err := inst.InstanceExists(ctx, node)
		assert.NoError(t, err)
		assert.False(t, exists)
	})

	t.Run("Critical Lifecycle Contract: transient error must return (false, err) and NOT (false, nil)", func(t *testing.T) {
		inst, fc, err := initTestV2(nil, "")
		require.NoError(t, err)

		// The lifecycle controller needs an error to distinguish an API failure
		// from a deleted VM.
		fc.PrependReactor("get", "virtualmachines", func(action clientgotesting.Action) (handled bool, ret runtime.Object, err error) {
			return true, nil, errors.New("simulated 500 internal server error")
		})

		node := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "active-node",
			},
		}

		exists, err := inst.InstanceExists(ctx, node)
		assert.Error(t, err, "must return error on transient API failure")
		assert.False(t, exists)
		assert.Contains(t, err.Error(), "simulated 500 internal server error")
	})

	t.Run("Nil node argument returns (false, nil)", func(t *testing.T) {
		inst, _, err := initTestV2(nil, "")
		require.NoError(t, err)

		exists, err := inst.InstanceExists(ctx, nil)
		assert.NoError(t, err)
		assert.False(t, exists)
	})
}

func TestInstancesV2_InstanceShutdown(t *testing.T) {
	ctx := context.Background()

	t.Run("PoweredOff VM returns true", func(t *testing.T) {
		vm := createTestVMWithTopology("node-1", testClusterNameSpace, testVMUUID, "", "", vmopv1.VirtualMachinePowerStateOff)
		inst, _, err := initTestV2([]*vmopv1.VirtualMachine{vm}, "")
		require.NoError(t, err)

		node := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-1",
			},
		}

		isShutdown, err := inst.InstanceShutdown(ctx, node)
		assert.NoError(t, err)
		assert.True(t, isShutdown)
	})

	t.Run("PoweredOn VM returns false", func(t *testing.T) {
		vm := createTestVMWithTopology("node-1", testClusterNameSpace, testVMUUID, "", "", vmopv1.VirtualMachinePowerStateOn)
		inst, _, err := initTestV2([]*vmopv1.VirtualMachine{vm}, "")
		require.NoError(t, err)

		node := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-1",
			},
		}

		isShutdown, err := inst.InstanceShutdown(ctx, node)
		assert.NoError(t, err)
		assert.False(t, isShutdown)
	})

	t.Run("VM not found returns cloudprovider.InstanceNotFound", func(t *testing.T) {
		inst, _, err := initTestV2(nil, "")
		require.NoError(t, err)

		node := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "missing-node",
			},
		}

		isShutdown, err := inst.InstanceShutdown(ctx, node)
		assert.Equal(t, cloudprovider.InstanceNotFound, err)
		assert.False(t, isShutdown)
	})

	t.Run("Transient API error returns error", func(t *testing.T) {
		inst, fc, err := initTestV2(nil, "")
		require.NoError(t, err)

		fc.PrependReactor("get", "virtualmachines", func(action clientgotesting.Action) (handled bool, ret runtime.Object, err error) {
			return true, nil, errors.New("timeout")
		})

		node := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-1",
			},
		}

		isShutdown, err := inst.InstanceShutdown(ctx, node)
		assert.Error(t, err)
		assert.False(t, isShutdown)
	})
}

func TestInstancesV2_InstanceMetadata(t *testing.T) {
	ctx := context.Background()

	t.Run("Standard IPv4 node with zone and region", func(t *testing.T) {
		vm := createTestVMWithTopology("node-1", testClusterNameSpace, testVMUUID, "zone-a", "region-west", vmopv1.VirtualMachinePowerStateOn)
		inst, _, err := initTestV2([]*vmopv1.VirtualMachine{vm}, ClusterIPFamilyIPv4)
		require.NoError(t, err)

		node := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-1",
			},
		}

		metadata, err := inst.InstanceMetadata(ctx, node)
		require.NoError(t, err)
		require.NotNil(t, metadata)

		assert.Equal(t, providerPrefix+testVMUUID, metadata.ProviderID)
		assert.Equal(t, "zone-a", metadata.Zone)
		assert.Equal(t, "region-west", metadata.Region)
		assert.NotEmpty(t, metadata.NodeAddresses)
		assert.Equal(t, v1.NodeInternalIP, metadata.NodeAddresses[0].Type)
		assert.Equal(t, "1.2.3.4", metadata.NodeAddresses[0].Address)
	})

	t.Run("Node with empty BiosUUID returns errBiosUUIDEmpty", func(t *testing.T) {
		vm := createTestVM("node-1", testClusterNameSpace, "")
		inst, _, err := initTestV2([]*vmopv1.VirtualMachine{vm}, ClusterIPFamilyIPv4)
		require.NoError(t, err)

		node := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-1",
			},
		}

		metadata, err := inst.InstanceMetadata(ctx, node)
		assert.Equal(t, errBiosUUIDEmpty, err)
		assert.Nil(t, metadata)
	})

	t.Run("Node not found returns cloudprovider.InstanceNotFound", func(t *testing.T) {
		inst, _, err := initTestV2(nil, ClusterIPFamilyIPv4)
		require.NoError(t, err)

		node := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "not-found-node",
			},
		}

		metadata, err := inst.InstanceMetadata(ctx, node)
		assert.Equal(t, cloudprovider.InstanceNotFound, err)
		assert.Nil(t, metadata)
	})

	t.Run("IPv6 single-stack cluster", func(t *testing.T) {
		vm := createTestVMWithIPv6("node-v6", testClusterNameSpace, testVMUUID)
		inst, _, err := initTestV2([]*vmopv1.VirtualMachine{vm}, ClusterIPFamilyIPv6)
		require.NoError(t, err)

		node := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-v6",
			},
		}

		metadata, err := inst.InstanceMetadata(ctx, node)
		require.NoError(t, err)
		require.NotNil(t, metadata)

		require.NotEmpty(t, metadata.NodeAddresses)
		assert.Equal(t, v1.NodeInternalIP, metadata.NodeAddresses[0].Type)
		assert.Equal(t, "2001:db8::1", metadata.NodeAddresses[0].Address)
	})

	t.Run("Dual-stack IPv4-primary (ipv4ipv6)", func(t *testing.T) {
		vm := createTestVMWithDualStack("node-ds", testClusterNameSpace, testVMUUID)
		inst, _, err := initTestV2([]*vmopv1.VirtualMachine{vm}, ClusterIPFamilyIPv4IPv6)
		require.NoError(t, err)

		node := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-ds",
			},
		}

		metadata, err := inst.InstanceMetadata(ctx, node)
		require.NoError(t, err)
		require.NotNil(t, metadata)

		require.True(t, len(metadata.NodeAddresses) >= 2)
		assert.Equal(t, v1.NodeInternalIP, metadata.NodeAddresses[0].Type)
		assert.Equal(t, "1.2.3.4", metadata.NodeAddresses[0].Address)
		assert.Equal(t, v1.NodeInternalIP, metadata.NodeAddresses[1].Type)
		assert.Equal(t, "2001:db8::1", metadata.NodeAddresses[1].Address)
	})

	t.Run("Dual-stack IPv6-primary (ipv6ipv4)", func(t *testing.T) {
		vm := createTestVMWithDualStack("node-ds-v6", testClusterNameSpace, testVMUUID)
		inst, _, err := initTestV2([]*vmopv1.VirtualMachine{vm}, ClusterIPFamilyIPv6IPv4)
		require.NoError(t, err)

		node := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-ds-v6",
			},
		}

		metadata, err := inst.InstanceMetadata(ctx, node)
		require.NoError(t, err)
		require.NotNil(t, metadata)

		require.True(t, len(metadata.NodeAddresses) >= 2)
		assert.Equal(t, v1.NodeInternalIP, metadata.NodeAddresses[0].Type)
		assert.Equal(t, "2001:db8::1", metadata.NodeAddresses[0].Address)
		assert.Equal(t, v1.NodeInternalIP, metadata.NodeAddresses[1].Type)
		assert.Equal(t, "1.2.3.4", metadata.NodeAddresses[1].Address)
	})

	t.Run("Link-local addresses are filtered out", func(t *testing.T) {
		vm := createTestVMWithLinkLocalAddresses("node-linklocal", testClusterNameSpace, testVMUUID)
		inst, _, err := initTestV2([]*vmopv1.VirtualMachine{vm}, ClusterIPFamilyIPv4IPv6)
		require.NoError(t, err)

		node := &v1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: "node-linklocal",
			},
		}

		metadata, err := inst.InstanceMetadata(ctx, node)
		require.NoError(t, err)
		require.NotNil(t, metadata)

		for _, addr := range metadata.NodeAddresses {
			assert.NotEqual(t, "fe80::1", addr.Address, "fe80 link-local IPv6 should be filtered")
			assert.NotEqual(t, "169.254.1.1", addr.Address, "169.254 link-local IPv4 should be filtered")
		}
	})
}

func TestInstancesV2_FeatureFlagAndPrecedence(t *testing.T) {
	tests := []struct {
		name        string
		config      string
		args        []string
		wantEnabled bool
		wantError   bool
	}{
		{name: "disabled by default", config: "{}"},
		{name: "feature config disables", config: "features:\n  enableParavirtualInstancesV2: false\n"},
		{name: "feature config enables", config: "features:\n  enableParavirtualInstancesV2: true\n", wantEnabled: true},
		{name: "CLI disables despite config", config: "features:\n  enableParavirtualInstancesV2: true\n", args: []string{"--enable-paravirtual-instances-v2=false"}},
		{name: "CLI enables despite config", config: "features:\n  enableParavirtualInstancesV2: false\n", args: []string{"--enable-paravirtual-instances-v2=true"}, wantEnabled: true},
		{name: "CLI overrides feature config", config: "features:\n  enableParavirtualInstancesV2: true\n", args: []string{"--enable-paravirtual-instances-v2=false"}},
		{name: "CLI enables without config setting", config: "{}", args: []string{"--enable-paravirtual-instances-v2=true"}, wantEnabled: true},
		{name: "invalid feature value", config: "features:\n  enableParavirtualInstancesV2: invalid\n", wantError: true},
		{name: "invalid features section type", config: "features: [custom-deployment-feature]", wantError: true},
		{name: "malformed config", config: "features: [", wantError: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			oldGoFlags, oldPflags := flag.CommandLine, pflag.CommandLine
			oldEnabled := enableParavirtualInstancesV2
			t.Cleanup(func() {
				flag.CommandLine, pflag.CommandLine = oldGoFlags, oldPflags
				enableParavirtualInstancesV2 = oldEnabled
			})
			enableParavirtualInstancesV2 = false
			flag.CommandLine = flag.NewFlagSet(t.Name(), flag.ContinueOnError)
			// Isolate each case's explicit flag state while parsing into the
			// same value the production provider reads.
			f := oldGoFlags.Lookup("enable-paravirtual-instances-v2")
			require.NotNil(t, f)
			flag.CommandLine.Var(f.Value, f.Name, f.Usage)
			pflag.CommandLine = pflag.NewFlagSet(t.Name(), pflag.ContinueOnError)
			pflag.CommandLine.AddGoFlagSet(flag.CommandLine)
			require.NoError(t, pflag.CommandLine.Parse(tt.args))

			configPath := filepath.Join(t.TempDir(), "cloud-config.yaml")
			require.NoError(t, os.WriteFile(configPath, []byte(tt.config), 0600))
			provider, err := cloudprovider.InitCloudProvider(RegisteredProviderName, configPath)
			if tt.wantError {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			cp, ok := provider.(*VSphereParavirtual)
			require.True(t, ok)
			assert.Equal(t, tt.wantEnabled, cp.isInstancesV2Enabled())

			fakeAdapter, _ := fakev2.NewAdapter()
			instV1, err := NewInstances(testClusterNameSpace, fakeAdapter, ClusterIPFamilyIPv4)
			require.NoError(t, err)
			instV2, err := NewInstancesV2(testClusterNameSpace, fakeAdapter, ClusterIPFamilyIPv4)
			require.NoError(t, err)
			zones, err := NewZones(testClusterNameSpace, fakeAdapter)
			require.NoError(t, err)
			cp.instances, cp.instancesV2, cp.zones = instV1, instV2, zones

			v2, ok := cp.InstancesV2()
			assert.Equal(t, tt.wantEnabled, ok)
			if tt.wantEnabled {
				assert.Same(t, instV2, v2)
			} else {
				assert.Nil(t, v2)
			}
			v1, ok := cp.Instances()
			assert.True(t, ok)
			assert.Same(t, instV1, v1)
			zone, zoneOK := cp.Zones()
			assert.True(t, zoneOK)
			assert.Same(t, zones, zone)
		})
	}
}
