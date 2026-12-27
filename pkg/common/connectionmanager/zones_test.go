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
	"context"
	"crypto/tls"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/vmware/govmomi/simulator"
	"github.com/vmware/govmomi/vapi/rest"
	"github.com/vmware/govmomi/vapi/tags"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	vcfg "k8s.io/cloud-provider-vsphere/pkg/common/config"
	"k8s.io/cloud-provider-vsphere/pkg/common/credentialmanager"
	"k8s.io/cloud-provider-vsphere/pkg/common/vclib"
)

func TestWhichVCandDCByZoneSingleDC(t *testing.T) {
	config, cleanup := configFromEnvOrSim(false)
	defer cleanup()

	connMgr := NewConnectionManager(&config.Config, nil, nil)
	defer connMgr.Logout()

	// context
	ctx := context.Background()

	zoneInfo, err := connMgr.WhichVCandDCByZone(ctx, config.Labels.Zone, config.Labels.Region, "", "")
	if err != nil {
		t.Fatalf("WhichVCandDCByZone failed err=%v", err)
	}
	if zoneInfo == nil {
		t.Fatalf("WhichVCandDCByZone zoneInfo=nil")
	}

	if !strings.EqualFold("DC0", zoneInfo.DataCenter.Name()) {
		t.Errorf("Datacenter mismatch DC0 != %s", zoneInfo.DataCenter.Name())
	}
}

func TestWhichVCandDCByZoneMultiDC(t *testing.T) {
	config, cleanup := configFromEnvOrSim(true)
	defer cleanup()

	connMgr := NewConnectionManager(&config.Config, nil, nil)
	defer connMgr.Logout()

	// context
	ctx := context.Background()

	// Get the vSphere Instance
	vsi := connMgr.VsphereInstanceMap[config.Global.VCenterIP]

	err := connMgr.Connect(ctx, vsi)
	if err != nil {
		t.Errorf("Failed to Connect to vSphere: %s", err)
	}

	// Tag manager instance
	restClient := rest.NewClient(vsi.Conn.Client)
	user := url.UserPassword(vsi.Conn.Username, vsi.Conn.Password)
	if err := restClient.Login(ctx, user); err != nil {
		t.Fatalf("Rest login failed. err=%v", err)
	}

	m := tags.NewManager(restClient)

	/*
	 * START SETUP
	 */
	// Create a region category
	regionID, err := m.CreateCategory(ctx, &tags.Category{Name: config.Labels.Region})
	if err != nil {
		t.Fatal(err)
	}

	// Create a region tag
	regionID, err = m.CreateTag(ctx, &tags.Tag{CategoryID: regionID, Name: "k8s-region-US"})
	if err != nil {
		t.Fatal(err)
	}

	// Create a zone category
	zoneID, err := m.CreateCategory(ctx, &tags.Category{Name: config.Labels.Zone})
	if err != nil {
		t.Fatal(err)
	}

	// Create a zone tags
	zoneIDwest, err := m.CreateTag(ctx, &tags.Tag{CategoryID: zoneID, Name: "k8s-zone-US-west"})
	if err != nil {
		t.Fatal(err)
	}
	zoneIDeast, err := m.CreateTag(ctx, &tags.Tag{CategoryID: zoneID, Name: "k8s-zone-US-east"})
	if err != nil {
		t.Fatal(err)
	}

	// Setup a multi-DC environment with zones!
	// Setup DC0
	dc0, err := vclib.GetDatacenter(ctx, vsi.Conn, "DC0")
	if err != nil {
		t.Fatal(err)
	}

	// Attach tag to DC0
	if err = m.AttachTag(ctx, regionID, dc0); err != nil {
		t.Fatal(err)
	}
	if err = m.AttachTag(ctx, zoneIDwest, dc0); err != nil {
		t.Fatal(err)
	}

	// Setup DC1
	dc1, err := vclib.GetDatacenter(ctx, vsi.Conn, "DC1")
	if err != nil {
		t.Fatal(err)
	}

	// Attach tag to DC1
	if err = m.AttachTag(ctx, regionID, dc1); err != nil {
		t.Fatal(err)
	}
	if err = m.AttachTag(ctx, zoneIDeast, dc1); err != nil {
		t.Fatal(err)
	}
	/*
	 * END SETUP
	 */

	// Lookup DC by Zone
	lookupRegion := "k8s-region-US"
	lookupZone := "k8s-zone-US-east"

	zoneInfo, err := connMgr.WhichVCandDCByZone(ctx, config.Labels.Zone, config.Labels.Region, lookupZone, lookupRegion)
	if err != nil {
		t.Fatalf("WhichVCandDCByZone failed err=%v", err)
	}
	if zoneInfo == nil {
		t.Fatalf("WhichVCandDCByZone zoneInfo=nil")
	}

	if !strings.EqualFold("DC1", zoneInfo.DataCenter.Name()) {
		t.Errorf("Datacenter mismatch DC1 != %s", zoneInfo.DataCenter.Name())
	}
}

func TestLookupZoneByMoref(t *testing.T) {
	config, cleanup := configFromEnvOrSim(false)
	defer cleanup()

	connMgr := NewConnectionManager(&config.Config, nil, nil)
	defer connMgr.Logout()

	// context
	ctx := context.Background()

	// Get the vSphere Instance
	vsi := connMgr.VsphereInstanceMap[config.Global.VCenterIP]

	err := connMgr.Connect(ctx, vsi)
	if err != nil {
		t.Errorf("Failed to Connect to vSphere: %s", err)
	}

	// Tag manager instance
	restClient := rest.NewClient(vsi.Conn.Client)
	user := url.UserPassword(vsi.Conn.Username, vsi.Conn.Password)
	if err := restClient.Login(ctx, user); err != nil {
		t.Fatalf("Rest login failed. err=%v", err)
	}

	m := tags.NewManager(restClient)

	/*
	 * START SETUP
	 */
	// Get a simulator Host
	myHost := config.Map.Any("HostSystem").(*simulator.HostSystem)

	// Create a region category
	regionID, err := m.CreateCategory(ctx, &tags.Category{Name: config.Labels.Region})
	if err != nil {
		t.Fatal(err)
	}

	// Create a region tag
	regionID, err = m.CreateTag(ctx, &tags.Tag{CategoryID: regionID, Name: "k8s-region-US"})
	if err != nil {
		t.Fatal(err)
	}

	// Create a zone category
	zoneID, err := m.CreateCategory(ctx, &tags.Category{Name: config.Labels.Zone})
	if err != nil {
		t.Fatal(err)
	}

	// Create a zone tags
	zoneIDwest, err := m.CreateTag(ctx, &tags.Tag{CategoryID: zoneID, Name: "k8s-zone-US-west"})
	if err != nil {
		t.Fatal(err)
	}
	zoneIDeast, err := m.CreateTag(ctx, &tags.Tag{CategoryID: zoneID, Name: "k8s-zone-US-east"})
	if err != nil {
		t.Fatal(err)
	}

	// Setup a single-DC environment with zones!
	// Setup DC0
	dc0, err := vclib.GetDatacenter(ctx, vsi.Conn, "DC0")
	if err != nil {
		t.Fatal(err)
	}

	// Attach tag to DC0
	if err = m.AttachTag(ctx, regionID, dc0); err != nil {
		t.Fatal(err)
	}
	if err = m.AttachTag(ctx, zoneIDwest, dc0); err != nil {
		t.Fatal(err)
	}

	// Attach tag to HostSystem
	if err = m.AttachTag(ctx, regionID, myHost); err != nil {
		t.Fatal(err)
	}
	if err = m.AttachTag(ctx, zoneIDeast, myHost); err != nil {
		t.Fatal(err)
	}
	/*
	 * END SETUP
	 */

	// Get Host zone found directly on the Host object. Overrides Datacenter. Ancessor enabled but won't use.
	kv, err := connMgr.LookupZoneByMoref(ctx, config.Global.VCenterIP, myHost.Reference(), config.Labels.Zone, config.Labels.Region)
	if err != nil {
		t.Fatalf("[HOST] LookupZoneByMoref failed err=%v", err)
	}

	region := kv[RegionLabel]
	zone := kv[ZoneLabel]
	if !strings.EqualFold("k8s-region-US", region) {
		t.Errorf("Region value mismatch k8s-region-US != %s", region)
	}
	if !strings.EqualFold("k8s-zone-US-east", zone) {
		t.Errorf("Region value mismatch k8s-zone-US-east != %s", zone)
	}
}

func newTestCredentialManager(t *testing.T, server, user, password string) *credentialmanager.CredentialManager {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	secret := &v1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "vsphere-creds", Namespace: "kube-system", ResourceVersion: "1"},
		Data: map[string][]byte{
			server + ".username": []byte(user),
			server + ".password": []byte(password),
		},
	}
	if err := indexer.Add(secret); err != nil {
		t.Fatal(err)
	}
	return credentialmanager.NewCredentialManager("vsphere-creds", "kube-system", "", corelisters.NewSecretLister(indexer))
}

func TestRefreshCredentials(t *testing.T) {
	const server = "10.0.0.1"
	connMgr := &ConnectionManager{
		credentialManagers: map[string]*credentialmanager.CredentialManager{
			"vc-secret": newTestCredentialManager(t, server, "user", "new"),
		},
	}
	tests := []struct {
		name         string
		secretRef    string
		rejected     string
		want         bool
		wantPassword string
	}{
		{name: "secret holds other credentials", secretRef: "vc-secret", rejected: "old", want: true, wantPassword: "new"},
		{name: "secret holds the rejected credentials", secretRef: "vc-secret", rejected: "new", want: false, wantPassword: "new"},
		{name: "no credential manager", secretRef: "missing", rejected: "old", want: false, wantPassword: "old"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			vsi := &VSphereInstance{
				Conn: &vclib.VSphereConnection{Username: "user", Password: tc.rejected},
				Cfg:  &vcfg.VirtualCenterConfig{VCenterIP: server, SecretRef: tc.secretRef},
			}
			if got := connMgr.refreshCredentials(vsi, "user", tc.rejected); got != tc.want {
				t.Errorf("refreshCredentials() = %v, want %v", got, tc.want)
			}
			if vsi.Conn.Password != tc.wantPassword {
				t.Errorf("connection password = %q, want %q", vsi.Conn.Password, tc.wantPassword)
			}
		})
	}
}

func TestLookupZoneByMorefRetriesRejectedLogin(t *testing.T) {
	tests := []struct {
		name          string
		secretIsStale bool
	}{
		{name: "secret holds the new password"},
		{name: "secret still holds the rejected password", secretIsStale: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			config, cleanup := configFromSimWithLogin(new(tls.Config), true, false, url.UserPassword("vc-user", "new-password"))
			defer cleanup()
			connMgr := NewConnectionManager(&config.Config, nil, nil)
			defer connMgr.Logout()
			ctx := context.Background()
			vsi := connMgr.VsphereInstanceMap[config.Global.VCenterIP]
			if err := connMgr.Connect(ctx, vsi); err != nil {
				t.Fatalf("Failed to Connect to vSphere: %s", err)
			}

			// The SOAP session stays valid, but the REST login now sends a password vCenter rejects.
			user, password := vsi.Conn.Username, vsi.Conn.Password
			stale := "stale-" + password
			vsi.Conn.UpdateCredentials(user, stale, "", "")
			secretPassword := password
			if tc.secretIsStale {
				secretPassword = stale
			}
			connMgr.credentialManagers[vsi.Cfg.SecretRef] = newTestCredentialManager(t, vsi.Cfg.VCenterIP, user, secretPassword)

			host := config.Map.Any("HostSystem").(*simulator.HostSystem)
			_, err := connMgr.LookupZoneByMoref(ctx, config.Global.VCenterIP, host.Reference(), "", "")
			if tc.secretIsStale {
				if !rest.IsStatusError(err, http.StatusUnauthorized) {
					t.Fatalf("LookupZoneByMoref() = %v, want 401 Unauthorized", err)
				}
				if vsi.Conn.Password != stale {
					t.Errorf("connection password = %q, want it unchanged", vsi.Conn.Password)
				}
				return
			}
			if err != nil {
				t.Fatalf("LookupZoneByMoref() = %v, want the login retried with the password from the secret", err)
			}
			if vsi.Conn.Password != password {
				t.Errorf("connection password = %q, want the one from the secret", vsi.Conn.Password)
			}
		})
	}
}
