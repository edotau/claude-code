package proc

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestDeviceHostsFromFiles(t *testing.T) {
	dir := t.TempDir()
	kube, azure := filepath.Join(dir, "config"), filepath.Join(dir, "azureProfile.json")
	if got := loadDeviceHosts(kube, azure); len(got) != 0 {
		t.Fatalf("missing profiles: %v", got)
	}
	for path, data := range map[string]string{
		kube: "clusters:\n- name: new-cluster\n  cluster:\n    server: 'https://API.New.Example.test:6443' # port\n" +
			"- cluster: {server: 'https://api-int.private.example.test:6443'}\n" +
			"- cluster: {server: 'https://kube.other.test:443'}\n",
		azure: "\xef\xbb\xbf" + `{"subscriptions":[{"tenantDefaultDomain":"Tenant.Example.test",
			"loginUrl":"https://login.identity.test/tenant/oauth2","tenantId":"not-a-host",
			"user":{"name":"person@unrelated.test"}}],"tenants":[{"tenantDomain":"other.tenant.test",
			"loginHost":"sso.identity.test"}]}`,
	} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	orig := localDeviceHosts
	t.Cleanup(func() { localDeviceHosts = orig })
	localDeviceHosts = sync.OnceValue(func() map[string]bool { return loadDeviceHosts(kube, azure) })
	for host, want := range map[string]bool{
		"api.new.example.test:6443": true, "console-openshift-console.apps.new.example.test": true,
		"oauth-openshift.apps.new.example.test": true, "console-openshift-console.apps.private.example.test": true,
		"kube.other.test": true, "tenant.example.test": true, "login.identity.test": true,
		"other.tenant.test": true, "sso.identity.test": true, "unrelated.test": false,
		"console-openshift-console.apps.new.example.test.evil.test": false, "not-a-host": false,
		"console-openshift-console.apps.other.test": false, "new.example.test": false,
	} {
		if got := deviceHostURL("https://" + host + "/"); got != want {
			t.Errorf("host %q: got %v, want %v", host, got, want)
		}
	}
	for _, path := range []string{kube, azure} {
		if err := os.WriteFile(path, []byte("{broken"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if !deviceHostURL("https://api.new.example.test") {
		t.Error("cached hosts lost after profiles changed")
	}
	if got := loadDeviceHosts(kube, azure); len(got) != 0 {
		t.Errorf("malformed profiles: %v", got)
	}
}
