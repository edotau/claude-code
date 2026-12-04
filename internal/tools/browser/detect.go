package browser

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// Info describes a detected browser installation and its local CDP status.
type Info struct {
	Name         string `json:"name"`
	Path         string `json:"path"`
	Default      bool   `json:"default,omitempty"`
	CDPPort      int    `json:"cdp_port,omitempty"`
	CDPAvailable bool   `json:"cdp_available,omitempty"`
	Platform     string `json:"platform"`
}

type browserCandidate struct {
	name     string
	cdpCap   bool
	binaries []string
}

// Detect locates installed Chrome, Chromium, Safari, and Firefox binaries and checks local CDP availability.
func Detect(ctx context.Context) []Info {
	plat := detectPlatform()
	port := CDPPortFromEnv()
	cdpUp := CDPAvailable(ctx, port)
	candidates := platformCandidates(plat)
	var out []Info
	for _, cand := range candidates {
		resolved, ok := resolveBinary(cand.binaries)
		if !ok {
			continue
		}
		info := Info{
			Name:     cand.name,
			Path:     resolved,
			Default:  len(out) == 0,
			Platform: plat,
		}
		if cand.cdpCap {
			info.CDPPort = port
			info.CDPAvailable = cdpUp
		}
		out = append(out, info)
	}
	return out
}

func detectPlatform() string {
	if runtime.GOOS == "linux" && isWSL() {
		return "wsl"
	}
	return runtime.GOOS
}

// isWSL checks /proc/version to determine whether the Linux kernel runs inside Windows Subsystem for Linux.
func isWSL() bool {
	data, err := os.ReadFile("/proc/version")
	if err != nil {
		return false
	}
	lower := strings.ToLower(string(data))
	return strings.Contains(lower, "microsoft") || strings.Contains(lower, "wsl")
}

func platformCandidates(plat string) []browserCandidate {
	switch plat {
	case "darwin":
		return darwinCandidates()
	case "wsl":
		return wslCandidates()
	default:
		return linuxCandidates()
	}
}

func darwinCandidates() []browserCandidate {
	return []browserCandidate{
		{
			name:   "chrome",
			cdpCap: true,
			binaries: []string{
				"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
				"google-chrome",
			},
		},
		{
			name:   "chromium",
			cdpCap: true,
			binaries: []string{
				"/Applications/Chromium.app/Contents/MacOS/Chromium",
				"chromium",
			},
		},
		{
			name:   "safari",
			cdpCap: false,
			binaries: []string{
				"/Applications/Safari.app/Contents/MacOS/Safari",
			},
		},
		{
			name:   "firefox",
			cdpCap: false,
			binaries: []string{
				"/Applications/Firefox.app/Contents/MacOS/Firefox",
				"firefox",
			},
		},
	}
}

func linuxCandidates() []browserCandidate {
	return []browserCandidate{
		{
			name:   "chrome",
			cdpCap: true,
			binaries: []string{
				"google-chrome",
				"google-chrome-stable",
				"/usr/bin/google-chrome",
				"/usr/bin/google-chrome-stable",
			},
		},
		{
			name:   "chromium",
			cdpCap: true,
			binaries: []string{
				"chromium",
				"chromium-browser",
				"/usr/bin/chromium",
				"/usr/bin/chromium-browser",
				"/snap/bin/chromium",
			},
		},
		{
			name:   "firefox",
			cdpCap: false,
			binaries: []string{
				"firefox",
				"/usr/bin/firefox",
				"/snap/bin/firefox",
			},
		},
	}
}

func wslCandidates() []browserCandidate {
	return []browserCandidate{
		{
			name:   "chrome",
			cdpCap: true,
			binaries: []string{
				"/mnt/c/Program Files/Google/Chrome/Application/chrome.exe",
				"/mnt/c/Program Files (x86)/Google/Chrome/Application/chrome.exe",
				"google-chrome",
				"google-chrome-stable",
			},
		},
		{
			name:   "chromium",
			cdpCap: true,
			binaries: []string{
				"chromium",
				"chromium-browser",
				"/usr/bin/chromium",
				"/usr/bin/chromium-browser",
			},
		},
		{
			name:   "firefox",
			cdpCap: false,
			binaries: []string{
				"/mnt/c/Program Files/Mozilla Firefox/firefox.exe",
				"firefox",
				"/usr/bin/firefox",
			},
		},
	}
}

func resolveBinary(paths []string) (string, bool) {
	for _, candidate := range paths {
		if filepath.IsAbs(candidate) {
			info, err := os.Stat(candidate)
			if err == nil && !info.IsDir() {
				return candidate, true
			}
			continue
		}
		if resolved, err := exec.LookPath(candidate); err == nil {
			return resolved, true
		}
	}
	return "", false
}
