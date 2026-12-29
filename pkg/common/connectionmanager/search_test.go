/*
Copyright 2019 The Kubernetes Authors.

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

package connectionmanager

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/vmware/govmomi/simulator"

	vcfg "k8s.io/cloud-provider-vsphere/pkg/common/config"
	"k8s.io/cloud-provider-vsphere/pkg/common/vclib"
)

func TestWhichVCandDCByNodeIdByUUID(t *testing.T) {
	config, cleanup := configFromEnvOrSim(true)
	defer cleanup()

	connMgr := NewConnectionManager(&config.Config, nil, nil)
	defer connMgr.Logout()

	// setup
	vm := config.Map.Any("VirtualMachine").(*simulator.VirtualMachine)
	name := vm.Name
	vm.Guest.HostName = strings.ToLower(name)
	UUID := vm.Config.Uuid

	// context
	ctx := context.Background()

	info, err := connMgr.WhichVCandDCByNodeID(ctx, UUID, FindVMByUUID)
	if err != nil {
		t.Fatalf("WhichVCandDCByNodeID err=%v", err)
	}
	if info == nil {
		t.Fatalf("WhichVCandDCByNodeID info=nil")
	}

	if !strings.EqualFold(name, info.NodeName) {
		t.Fatalf("VM name mismatch %s=%s", name, info.NodeName)
	}
	if !strings.EqualFold(UUID, info.UUID) {
		t.Fatalf("VM name mismatch %s=%s", name, info.NodeName)
	}
}

func TestWhichVCandDCByNodeIdByName(t *testing.T) {
	config, cleanup := configFromEnvOrSim(true)
	defer cleanup()

	connMgr := NewConnectionManager(&config.Config, nil, nil)
	defer connMgr.Logout()

	// setup
	vm := config.Map.Any("VirtualMachine").(*simulator.VirtualMachine)
	name := vm.Name
	vm.Guest.HostName = strings.ToLower(name)
	UUID := vm.Config.Uuid

	// context
	ctx := context.Background()

	info, err := connMgr.WhichVCandDCByNodeID(ctx, name, FindVMByName)
	if err != nil {
		t.Fatalf("WhichVCandDCByNodeID err=%v", err)
	}
	if info == nil {
		t.Fatalf("WhichVCandDCByNodeID info=nil")
	}

	if !strings.EqualFold(name, info.NodeName) {
		t.Fatalf("VM name mismatch %s=%s", name, info.NodeName)
	}
	if !strings.EqualFold(UUID, info.UUID) {
		t.Fatalf("VM name mismatch %s=%s", name, info.NodeName)
	}
}

type propertyFaultSimulator struct {
	vcConfig  *vcfg.VirtualCenterConfig
	vm        *simulator.VirtualMachine
	failCalls *atomic.Int32
	cleanup   func()
}

func startPropertyFaultSimulator(t *testing.T, failPropertyRead bool) *propertyFaultSimulator {
	t.Helper()

	model := simulator.VPX()
	if err := model.Create(); err != nil {
		t.Fatalf("create simulator model: %v", err)
	}
	model.Service.RegisterEndpoints = true
	model.Service.TLS = new(tls.Config)
	simSrv := model.Service.NewServer()

	vm := model.Map().Any("VirtualMachine").(*simulator.VirtualMachine)
	vm.Guest.HostName = strings.ToLower(vm.Name)
	vmRefValue := vm.Reference().Value

	var failCalls atomic.Int32
	proxySrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failPropertyRead && r.Method == http.MethodPost {
			body, err := io.ReadAll(r.Body)
			if err == nil {
				r.Body = io.NopCloser(bytes.NewReader(body))
				bodyStr := string(body)
				if strings.Contains(bodyStr, "RetrievePropertiesEx") &&
					strings.Contains(bodyStr, "<pathSet>guest</pathSet>") &&
					strings.Contains(bodyStr, vmRefValue) {
					failCalls.Add(1)
					w.Header().Set("Content-Type", "text/xml; charset=utf-8")
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?><soapenv:Envelope xmlns:soapenv="http://schemas.xmlsoap.org/soap/envelope/"><soapenv:Body><soapenv:Fault><faultcode>ServerFaultCode</faultcode><faultstring>injected property read failure</faultstring></soapenv:Fault></soapenv:Body></soapenv:Envelope>`)
					return
				}
			}
		}
		model.Service.ServeMux.ServeHTTP(w, r)
	}))

	proxyURL, err := url.Parse(proxySrv.URL)
	if err != nil {
		proxySrv.Close()
		simSrv.Close()
		model.Remove()
		t.Fatalf("parse proxy URL: %v", err)
	}

	password, _ := simSrv.URL.User.Password()
	vcCfg := &vcfg.VirtualCenterConfig{
		User:             simSrv.URL.User.Username(),
		Password:         password,
		TenantRef:        proxyURL.Hostname() + ":" + proxyURL.Port(),
		VCenterIP:        proxyURL.Hostname(),
		VCenterPort:      proxyURL.Port(),
		InsecureFlag:     true,
		Datacenters:      vclib.TestDefaultDatacenter,
		IPFamilyPriority: []string{vcfg.DefaultIPFamily},
	}

	cleanup := func() {
		proxySrv.Close()
		simSrv.Close()
		model.Remove()
	}

	return &propertyFaultSimulator{
		vcConfig:  vcCfg,
		vm:        vm,
		failCalls: &failCalls,
		cleanup:   cleanup,
	}
}

func TestWhichVCandDCByNodeIDPropertyReadError(t *testing.T) {
	t.Run("returns property read error instead of ErrNoVMFound", func(t *testing.T) {
		sim := startPropertyFaultSimulator(t, true)
		defer sim.cleanup()

		var cfg vcfg.Config
		cfg.Global.InsecureFlag = true
		cfg.VirtualCenter = map[string]*vcfg.VirtualCenterConfig{
			sim.vcConfig.TenantRef: sim.vcConfig,
		}

		connMgr := NewConnectionManager(&cfg, nil, nil)
		defer connMgr.Logout()

		info, err := connMgr.WhichVCandDCByNodeID(context.Background(), sim.vm.Config.Uuid, FindVMByUUID)
		if info != nil {
			t.Fatalf("expected nil VMDiscoveryInfo on property read failure, got %+v", info)
		}
		if err == nil {
			t.Fatal("expected error when vm.Properties fails, got nil")
		}
		if errors.Is(err, vclib.ErrNoVMFound) {
			t.Fatalf("expected property read error instead of ErrNoVMFound, got %v", err)
		}
		if sim.failCalls.Load() == 0 {
			t.Fatal("expected injected vm.Properties fault to be triggered at least once")
		}
	})

	t.Run("succeeds when another vCenter finds the VM cleanly", func(t *testing.T) {
		failingSim := startPropertyFaultSimulator(t, true)
		defer failingSim.cleanup()
		healthySim := startPropertyFaultSimulator(t, false)
		defer healthySim.cleanup()

		sharedUUID := failingSim.vm.Config.Uuid
		healthySim.vm.Config.Uuid = sharedUUID
		healthySim.vm.Summary.Config.Uuid = sharedUUID

		var cfg vcfg.Config
		cfg.Global.InsecureFlag = true
		cfg.VirtualCenter = map[string]*vcfg.VirtualCenterConfig{
			"vc-failing": failingSim.vcConfig,
			"vc-healthy": healthySim.vcConfig,
		}

		connMgr := NewConnectionManager(&cfg, nil, nil)
		defer connMgr.Logout()

		info, err := connMgr.WhichVCandDCByNodeID(context.Background(), sharedUUID, FindVMByUUID)
		if err != nil {
			t.Fatalf("expected healthy vCenter to succeed despite peer property read failure, got err=%v", err)
		}
		if info == nil {
			t.Fatal("expected non-nil VMDiscoveryInfo from healthy vCenter")
		}
		if !strings.EqualFold(sharedUUID, info.UUID) {
			t.Fatalf("UUID mismatch: got %q, want %q", info.UUID, sharedUUID)
		}
	})

	t.Run("returns ErrNoVMFound when UUID matches no VM", func(t *testing.T) {
		sim := startPropertyFaultSimulator(t, false)
		defer sim.cleanup()

		var cfg vcfg.Config
		cfg.Global.InsecureFlag = true
		cfg.VirtualCenter = map[string]*vcfg.VirtualCenterConfig{
			sim.vcConfig.TenantRef: sim.vcConfig,
		}

		connMgr := NewConnectionManager(&cfg, nil, nil)
		defer connMgr.Logout()

		info, err := connMgr.WhichVCandDCByNodeID(context.Background(), "00000000-0000-0000-0000-000000000000", FindVMByUUID)
		if info != nil {
			t.Fatalf("expected nil info, got %+v", info)
		}
		if !errors.Is(err, vclib.ErrNoVMFound) {
			t.Fatalf("expected ErrNoVMFound, got %v", err)
		}
	})
}
