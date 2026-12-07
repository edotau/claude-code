package auth

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// dbxDefaultSection is the vendor's name for keys every section inherits.
const dbxDefaultSection = "DEFAULT"

// dbxSettingsSection holds the vendor CLI's own settings, never a workspace profile.
const dbxSettingsSection = "__settings__"

// DBXSection is one profile section of ~/.databrickscfg; ClientSecret and Token are secret.
type DBXSection struct {
	Name         string
	Host         string
	ClientID     string
	ClientSecret string
	Token        string
	AuthType     string
}

// DBXConfig is a parsed ~/.databrickscfg; section names are whatever the file holds.
type DBXConfig struct {
	sections map[string]map[string]string
	order    []string
}

// DatabricksConfigPath honours DATABRICKS_CONFIG_FILE, else ~/.databrickscfg.
func DatabricksConfigPath() (string, error) {
	if path := os.Getenv("DATABRICKS_CONFIG_FILE"); path != "" {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("auth: locate ~/.databrickscfg: %w", err)
	}
	return filepath.Join(home, ".databrickscfg"), nil
}

// LoadDatabricksConfig reads the file at path; a missing file is an empty config, not an error.
func LoadDatabricksConfig(path string) (DBXConfig, error) {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return DBXConfig{}, nil
	}
	if err != nil {
		return DBXConfig{}, fmt.Errorf("auth: open databricks config: %w", err)
	}
	defer func() { _ = file.Close() }()
	return ParseDatabricksConfig(file)
}

// ParseDatabricksConfig reads INI text; errors cite line numbers only, never line content.
func ParseDatabricksConfig(r io.Reader) (DBXConfig, error) {
	cfg := DBXConfig{sections: map[string]map[string]string{}}
	section := ""
	scanner := bufio.NewScanner(r)
	for n := 1; scanner.Scan(); n++ {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || line[0] == '#' || line[0] == ';' {
			continue
		}
		if line[0] == '[' {
			if !strings.HasSuffix(line, "]") {
				return DBXConfig{}, fmt.Errorf("auth: databricks config line %d: unclosed section header", n)
			}
			section = strings.TrimSpace(line[1 : len(line)-1])
			cfg = cfg.withSection(section)
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok || section == "" {
			return DBXConfig{}, fmt.Errorf("auth: databricks config line %d: want key = value inside a section", n)
		}
		cfg.sections[section][strings.ToLower(strings.TrimSpace(key))] = strings.TrimSpace(value)
	}
	if err := scanner.Err(); err != nil {
		return DBXConfig{}, fmt.Errorf("auth: read databricks config: %w", err)
	}
	return cfg, nil
}

// withSection registers a section once; a repeated header continues the earlier section.
func (c DBXConfig) withSection(name string) DBXConfig {
	if _, seen := c.sections[name]; !seen {
		c.sections[name] = map[string]string{}
		c.order = append(c.order, name)
	}
	return c
}

// Names lists the profile sections in file order, without the inherited DEFAULT and the CLI settings sections.
func (c DBXConfig) Names() []string {
	names := make([]string, 0, len(c.order))
	for _, name := range c.order {
		if name != dbxDefaultSection && name != dbxSettingsSection {
			names = append(names, name)
		}
	}
	return names
}

// ClientsOnHost lists the profile sections on host that name a client id, in file order: its service principals.
func (c DBXConfig) ClientsOnHost(host string) []DBXSection {
	var out []DBXSection
	for _, name := range c.Names() {
		if section, ok := c.Section(name); ok && section.ClientID != "" && normalizeHost(section.Host) == host {
			out = append(out, section)
		}
	}
	return out
}

// Section returns one profile section with DEFAULT keys filled in where it has none.
func (c DBXConfig) Section(name string) (DBXSection, bool) {
	keys, ok := c.sections[name]
	if !ok || name == dbxSettingsSection {
		return DBXSection{}, false
	}
	get := func(key string) string {
		if value := keys[key]; value != "" {
			return value
		}
		return c.sections[dbxDefaultSection][key]
	}
	return DBXSection{
		Name: name, Host: get("host"), ClientID: get("client_id"), ClientSecret: get("client_secret"),
		Token: get("token"), AuthType: get("auth_type"),
	}, true
}
