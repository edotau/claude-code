package proc

import (
	"bytes"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"go.yaml.in/yaml/v4"
)

// DeviceHosts lists extra device-identity hosts (Databricks profiles); the caller sets it, as proc stays low-level.
var DeviceHosts func() []string

// deviceSuffixes are domains whose pages need this box's browser: SSO ties to its device identity.
var deviceSuffixes = []string{
	"cloud.databricks.com", "azuredatabricks.net", "gcp.databricks.com",
	"login.microsoftonline.com", "login.windows.net", "login.microsoft.com",
}

// deviceHostURL reports a URL whose host is a device-identity site; match is on a dot boundary, never a substring.
func deviceHostURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return false
	}
	h := strings.ToLower(u.Hostname())
	if deviceLogin(h, strings.ToLower(u.Path)) || strings.HasPrefix(h, "oauth-openshift.") {
		return true
	}
	for _, s := range deviceSuffixes {
		if h == s || strings.HasSuffix(h, "."+s) {
			return true
		}
	}
	return localDeviceHosts()[h] || profileHost(h)
}

func profileHost(h string) bool {
	if DeviceHosts == nil {
		return false
	}
	for _, x := range DeviceHosts() {
		if strings.ToLower(x) == h {
			return true
		}
	}
	return false
}

func deviceLogin(host, path string) bool {
	return (host == "aka.ms" || host == "microsoft.com") && strings.HasPrefix(path, "/devicelogin")
}

// Snapshot optional routing hints once; opening a URL must not invoke kubectl or az.
var localDeviceHosts = sync.OnceValue(func() map[string]bool {
	home, _ := os.UserHomeDir()
	kube := os.Getenv("KUBECONFIG")
	if kube == "" && home != "" {
		kube = filepath.Join(home, ".kube", "config")
	}
	azureDir := os.Getenv("AZURE_CONFIG_DIR")
	if azureDir == "" && home != "" {
		azureDir = filepath.Join(home, ".azure")
	}
	azure := ""
	if azureDir != "" {
		azure = filepath.Join(azureDir, "azureProfile.json")
	}
	return loadDeviceHosts(kube, azure)
})

// Unreadable or malformed optional profiles contribute no hints, without blocking the other source or the opener.
// kubePath may be a path list (os.PathListSeparator), as in KUBECONFIG; every readable file is merged.
func loadDeviceHosts(kubePath, azurePath string) map[string]bool {
	hosts := make(map[string]bool)
	var kube struct {
		Clusters []struct {
			Cluster struct {
				Server string `yaml:"server"`
			} `yaml:"cluster"`
		} `yaml:"clusters"`
	}
	for _, kp := range filepath.SplitList(kubePath) {
		kube.Clusters = nil
		data, err := os.ReadFile(kp)
		if err != nil || yaml.Unmarshal(data, &kube) != nil {
			continue
		}
		for _, c := range kube.Clusters {
			h := deviceConfigHost(c.Cluster.Server)
			if h == "" {
				continue
			}
			hosts[h] = true
			base, ok := strings.CutPrefix(h, "api.")
			if !ok {
				base, ok = strings.CutPrefix(h, "api-int.")
			}
			// OpenShift's default routes share the API's cluster domain, not the parent's entire DNS zone.
			if ok && base != "" {
				hosts["console-openshift-console.apps."+base] = true
				hosts["oauth-openshift.apps."+base] = true
			}
		}
	}
	if data, err := os.ReadFile(azurePath); azurePath != "" && err == nil {
		var profile any
		// Azure CLI profiles may be written as UTF-8 with a BOM.
		if json.Unmarshal(bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf}), &profile) == nil {
			azureDeviceHosts(profile, hosts)
		}
	}
	return hosts
}

func azureDeviceHosts(value any, hosts map[string]bool) {
	switch v := value.(type) {
	case []any:
		for _, item := range v {
			azureDeviceHosts(item, hosts)
		}
	case map[string]any:
		for key, item := range v {
			switch key {
			case "tenantDefaultDomain", "tenantDomain", "loginHost", "loginUrl", "authority", "activeDirectoryEndpointUrl":
				raw, ok := item.(string)
				if !ok {
					continue
				}
				if h := deviceConfigHost(raw); h != "" {
					hosts[h] = true
				}
			default:
				azureDeviceHosts(item, hosts)
			}
		}
	}
}

func deviceConfigHost(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	return strings.ToLower(u.Hostname())
}
